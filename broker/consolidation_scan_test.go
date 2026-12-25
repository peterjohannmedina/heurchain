package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// These tests need a real Redis. miniredis answers SCAN with the whole
// keyspace in one page and pages SSCAN by position in a list that shrinks as
// records move, so it can neither show a scan that runs out of time nor page
// correctly while records are archived. Set HEURCHAIN_TEST_REDIS_SERVER to a
// redis-server binary, or have one on PATH.

type testRedis struct {
	t    *testing.T
	bin  string
	dir  string
	addr string
	cmd  *exec.Cmd
	rdb  *redis.Client
}

func startTestRedis(t *testing.T) *testRedis {
	t.Helper()
	bin := os.Getenv("HEURCHAIN_TEST_REDIS_SERVER")
	if bin == "" {
		var err error
		if bin, err = exec.LookPath("redis-server"); err != nil {
			t.Skip("no redis-server: set HEURCHAIN_TEST_REDIS_SERVER")
		}
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	r := &testRedis{t: t, bin: bin, dir: t.TempDir(), addr: addr}
	r.start()
	t.Cleanup(func() {
		r.rdb.Close()
		_ = r.cmd.Process.Kill()
		_ = r.cmd.Wait()
	})
	return r
}

func (r *testRedis) start() {
	r.t.Helper()
	_, port, _ := net.SplitHostPort(r.addr)
	r.cmd = exec.Command(r.bin, "--bind", "127.0.0.1", "--port", port, "--dir", r.dir,
		"--save", "", "--appendonly", "no", "--dbfilename", "test.rdb")
	if err := r.cmd.Start(); err != nil {
		r.t.Fatal(err)
	}
	if r.rdb == nil {
		r.rdb = redis.NewClient(&redis.Options{Addr: r.addr, DisableIndentity: true, ContextTimeoutEnabled: true})
	}
	for i := 0; i < 200; i++ {
		if r.rdb.Ping(context.Background()).Err() == nil {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	r.t.Fatal("redis-server did not start")
}

// restart saves the data and brings up a new Redis process with it, which
// hashes every set with a new seed.
func (r *testRedis) restart() {
	r.t.Helper()
	if err := r.rdb.Save(context.Background()).Err(); err != nil {
		r.t.Fatal(err)
	}
	_ = r.cmd.Process.Kill()
	_ = r.cmd.Wait()
	r.start()
}

// seedTenant writes n active records that the test policy archives.
func (r *testRedis) seedTenant(tenant string, n int) []string {
	r.t.Helper()
	ctx := context.Background()
	created := time.Now().UTC().Add(-90 * 24 * time.Hour).Format(time.RFC3339)
	ids := make([]string, n)
	pipe := r.rdb.Pipeline()
	for i := range ids {
		ids[i] = fmt.Sprintf("%s-doc-%05d", tenant, i)
		pipe.HSet(ctx, vecKey(tenant, ids[i]), "created_at", created, "access_count", "1", "namespace", "notes",
			"text", "synthetic body", "embedding", "[1,0]", "metadata", "{}", "index_revision", "r1")
		pipe.SAdd(ctx, vecSetKey(tenant), ids[i])
	}
	if _, err := pipe.Exec(ctx); err != nil {
		r.t.Fatal(err)
	}
	return ids
}

// seedUnrelated fills the keyspace with keys of other tenants.
func (r *testRedis) seedUnrelated(n int) {
	r.t.Helper()
	ctx := context.Background()
	for start := 0; start < n; start += 10000 {
		pipe := r.rdb.Pipeline()
		for i := start; i < min(start+10000, n); i++ {
			pipe.Set(ctx, fmt.Sprintf("tenant:filler-%d:bm25:df:term-%d", i%50, i), "1", 0)
		}
		if _, err := pipe.Exec(ctx); err != nil {
			r.t.Fatal(err)
		}
	}
}

func (r *testRedis) active(tenant string) int {
	r.t.Helper()
	n, err := r.rdb.SCard(context.Background(), vecSetKey(tenant)).Result()
	if err != nil {
		r.t.Fatal(err)
	}
	return int(n)
}

func (r *testRedis) vaulted(tenant string, ids []string) int {
	r.t.Helper()
	n := 0
	for _, id := range ids {
		v, err := r.rdb.Exists(context.Background(), memoryVaultKey(tenant, id)).Result()
		if err != nil {
			r.t.Fatal(err)
		}
		n += int(v)
	}
	return n
}

// readRecorder notes which records a sweep reads, and can cut the sweep short
// after a number of pages.
type readRecorder struct {
	mu       sync.Mutex
	tenant   string
	reads    map[string]int
	pages    int
	stopAt   int
	stop     func()
	failMove map[string]error
	failGet  map[string]error
}

func (h *readRecorder) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *readRecorder) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		args := cmd.Args()
		if cmd.Name() == "get" {
			if err := h.failGet[fmt.Sprint(args[1])]; err != nil {
				cmd.SetErr(err)
				return err
			}
		}
		if cmd.Name() == "evalsha" && args[1] == bm25MoveScript.Hash() {
			for id, err := range h.failMove {
				if args[3] == vecKey(h.tenant, id) {
					cmd.SetErr(err)
					return err
				}
			}
		}
		return next(ctx, cmd)
	}
}

func (h *readRecorder) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		err := next(ctx, cmds)
		prefix := vecKey(h.tenant, "")
		h.mu.Lock()
		defer h.mu.Unlock()
		read := false
		for _, cmd := range cmds {
			if name := cmd.Name(); name != "hgetall" && name != "hmget" {
				continue
			}
			if id, ok := strings.CutPrefix(fmt.Sprint(cmd.Args()[1]), prefix); ok {
				h.reads[id]++
				read = true
			}
		}
		if read {
			if h.pages++; h.stop != nil && h.pages == h.stopAt {
				h.stop()
			}
		}
		return err
	}
}

func recordReads(rdb *redis.Client, tenant string) *readRecorder {
	h := &readRecorder{tenant: tenant, reads: map[string]int{}}
	rdb.AddHook(h)
	return h
}

func (h *readRecorder) reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reads, h.pages = map[string]int{}, 0
}

// sweepPages runs one threshold sweep that is cancelled once it has read n
// pages, and returns the records it read.
func (h *readRecorder) sweepPages(rdb *redis.Client, n int) (map[string]int, int, error) {
	h.reset()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.stopAt, h.stop = n, cancel
	defer func() { h.stop = nil }()
	moved, err := consolidateTenant(ctx, rdb, h.tenant)
	return h.reads, moved, err
}

func dryRun(c *ConsolidationConfig) { c.PromotionThreshold, c.PromoteLive = -2, false }
func live(c *ConsolidationConfig)   { c.PromotionThreshold, c.PromoteLive = -2, true }

// A small tenant in a large database is swept within its budget. The budget
// used to be spent walking every other tenant's keys, and the sweep then ended
// without an error.
func TestSweepReachesSparseTenantWithinBudget(t *testing.T) {
	r := startTestRedis(t)
	useConsolidation(t, live)
	ids := r.seedTenant("sparse", 40)
	r.seedUnrelated(200000)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	moved, err := consolidateTenant(ctx, r.rdb, "sparse")
	left := r.active("sparse")
	if left > 0 && err == nil {
		t.Errorf("sweep left %d of %d records and reported no error", left, len(ids))
	}
	if err != nil || moved != len(ids) || left != 0 || r.vaulted("sparse", ids) != len(ids) {
		t.Fatalf("moved %d of %d, %d still active, err %v", moved, len(ids), left, err)
	}
}

// A sweep that runs out of time says so, and the next one continues instead of
// scoring the same first records again. Each sweep gets a new client, as a
// restarted broker does.
func TestInterruptedSweepsReachEveryRecord(t *testing.T) {
	r := startTestRedis(t)
	useConsolidation(t, dryRun)
	ids := r.seedTenant("big", 2000)

	total := map[string]int{}
	sweeps := 0
	for ; sweeps < 40; sweeps++ {
		rdb := redis.NewClient(&redis.Options{Addr: r.addr, DisableIndentity: true, ContextTimeoutEnabled: true})
		reads, moved, err := recordReads(rdb, "big").sweepPages(rdb, 3)
		rdb.Close()
		if moved != 0 {
			t.Fatalf("dry run moved %d records", moved)
		}
		for id, n := range reads {
			total[id] += n
		}
		if err == nil {
			if len(total) != len(ids) {
				t.Fatalf("sweep %d reported completion with %d of %d records read", sweeps, len(total), len(ids))
			}
			break
		}
	}
	if len(total) != len(ids) {
		t.Fatalf("%d sweeps read %d of %d records", sweeps, len(total), len(ids))
	}
	// Two pages of progress per sweep. Only the page being read when a sweep
	// is cut short is read again.
	if sweeps > 12 {
		t.Errorf("needed %d sweeps for 20 pages", sweeps)
	}
	for id, n := range total {
		if n > 2 {
			t.Fatalf("%s was read %d times in one pass", id, n)
		}
	}
	// The finished pass left nothing behind, so the next one starts over.
	h := recordReads(r.rdb, "big")
	if _, err := consolidateTenant(context.Background(), r.rdb, "big"); err != nil || len(h.reads) != len(ids) {
		t.Fatalf("next pass read %d of %d records: %v", len(h.reads), len(ids), err)
	}
}

// Archiving while the sweep pages shrinks the set under the cursor. Repeated
// interruption must neither lose a record nor archive one twice.
func TestInterruptedLiveSweepsArchiveEachRecordOnce(t *testing.T) {
	r := startTestRedis(t)
	useConsolidation(t, live)
	ids := r.seedTenant("big", 1500)
	bystanders := r.seedTenant("other", 300)

	h := recordReads(r.rdb, "big")
	moved, done := 0, false
	for i := 0; i < 60 && !done; i++ {
		_, n, err := h.sweepPages(r.rdb, 2)
		moved += n
		done = err == nil
		if done != (r.active("big") == 0) {
			t.Fatalf("sweep %d: completion %v with %d records active", i, done, r.active("big"))
		}
	}
	if !done || moved != len(ids) || r.vaulted("big", ids) != len(ids) {
		t.Fatalf("done=%v moved=%d vaulted=%d, want %d", done, moved, r.vaulted("big", ids), len(ids))
	}
	if n := r.active("other"); n != len(bystanders) || r.vaulted("other", bystanders) != 0 {
		t.Fatalf("another tenant's records moved: %d of %d active", n, len(bystanders))
	}
	// A repeat of a finished sweep changes nothing.
	if n, err := consolidateTenant(context.Background(), r.rdb, "big"); n != 0 || err != nil {
		t.Fatalf("repeat sweep = %d, %v", n, err)
	}
}

// A new Redis process hashes the set differently, so a cursor saved before the
// restart would skip records. The pass has to start over.
func TestRedisRestartStartsPassOver(t *testing.T) {
	r := startTestRedis(t)
	useConsolidation(t, dryRun)
	ids := r.seedTenant("big", 2000)
	h := recordReads(r.rdb, "big")
	if reads, _, err := h.sweepPages(r.rdb, 10); err == nil || len(reads) == len(ids) {
		t.Fatalf("sweep was not cut short: %d reads, %v", len(reads), err)
	}
	r.restart()
	h.reset()
	if _, err := consolidateTenant(context.Background(), r.rdb, "big"); err != nil || len(h.reads) != len(ids) {
		t.Fatalf("after a Redis restart the sweep read %d of %d records: %v", len(h.reads), len(ids), err)
	}
}

// The client reconnects by itself, so a restart in the middle of one sweep is
// otherwise invisible to it.
func TestRedisRestartDuringSweepIsNotCompletion(t *testing.T) {
	r := startTestRedis(t)
	useConsolidation(t, dryRun)
	ids := r.seedTenant("big", 2000)
	h := recordReads(r.rdb, "big")
	h.stopAt, h.stop = 10, r.restart
	_, err := consolidateTenant(context.Background(), r.rdb, "big")
	h.stop = nil
	if err == nil {
		t.Fatalf("sweep reported completion across a Redis restart with %d of %d records read", len(h.reads), len(ids))
	}
	h.reset()
	if _, err := consolidateTenant(context.Background(), r.rdb, "big"); err != nil || len(h.reads) != len(ids) {
		t.Fatalf("next sweep read %d of %d records: %v", len(h.reads), len(ids), err)
	}
}

// Without INFO a restart in the middle of a sweep cannot be seen, so a sweep of
// more than one page never reports completion, whether or not one happened.
func TestSweepWithoutInfoIsNotCompletion(t *testing.T) {
	ctx := context.Background()
	r := startTestRedis(t)
	f := newRecallFixture(t)
	auth, _ := f.s.rdb.Get(ctx, authCacheKey("test-key")).Result()
	r.rdb.Set(ctx, authCacheKey("test-key"), auth, time.Hour)
	useConsolidation(t, live)
	ids := r.seedTenant("t1", 2000)
	// Warm records stay active, so the set keeps its pages.
	pipe := r.rdb.Pipeline()
	for _, id := range ids {
		pipe.HSet(ctx, vecKey("t1", id), "access_count", "1000000000")
	}
	if _, err := pipe.Exec(ctx); err != nil {
		t.Fatal(err)
	}
	allow := func(rules ...any) {
		args := append([]any{"ACL", "SETUSER", "broker", "reset", "on", ">x", "~*", "&*", "+@all"}, rules...)
		if err := r.rdb.Do(ctx, args...).Err(); err != nil {
			t.Fatal(err)
		}
	}
	allow("-info")
	f.s.rdb = redis.NewClient(&redis.Options{Addr: r.addr, Username: "broker", Password: "x", DisableIndentity: true, ContextTimeoutEnabled: true})
	t.Cleanup(func() { f.s.rdb.Close() })
	h := recordReads(f.s.rdb, "t1")
	unconfirmed := func(when string) {
		t.Helper()
		code, body := flushTenant(f.s, ctx)
		if msg, _ := body["error"].(string); code != http.StatusServiceUnavailable || body["flushed"] != false ||
			body["incomplete"] != true || !strings.Contains(msg, "completion cannot be confirmed") {
			t.Fatalf("%s: flush answered %d %v with %d of %d records read", when, code, body, len(h.reads), len(ids))
		}
	}

	h.stopAt, h.stop = 10, func() { r.restart(); allow("-info") }
	unconfirmed("restart")
	if len(h.reads) == len(ids) {
		t.Fatal("the restart hid no record")
	}
	h.stop = nil
	h.reset()
	unconfirmed("no restart")
	if len(h.reads) != len(ids) {
		t.Fatalf("read %d of %d records", len(h.reads), len(ids))
	}

	// One reply that held the whole set needs no proof.
	small := r.seedTenant("small", 50)
	if n, err := consolidateTenant(ctx, f.s.rdb, "small"); n != len(small) || err != nil {
		t.Fatalf("single page sweep = %d, %v", n, err)
	}
	allow()
	if code, body := flushTenant(f.s, ctx); code != http.StatusOK || body["flushed"] != true {
		t.Fatalf("with INFO allowed the flush answered %d %v", code, body)
	}
}

// Records scored in a dry run were never archived, so arming the sweep must not
// continue from where the dry run stopped.
func TestPolicyChangeStartsPassOver(t *testing.T) {
	r := startTestRedis(t)
	useConsolidation(t, dryRun)
	ids := r.seedTenant("big", 1000)
	if _, _, err := recordReads(r.rdb, "big").sweepPages(r.rdb, 5); err == nil {
		t.Fatal("dry run was not cut short")
	}
	live(consolidationCfg)
	moved, err := consolidateTenant(context.Background(), r.rdb, "big")
	if err != nil || moved != len(ids) || r.active("big") != 0 {
		t.Fatalf("armed sweep moved %d of %d, %d active: %v", moved, len(ids), r.active("big"), err)
	}
}

// One record that cannot be archived neither blocks the others nor lets the
// pass report completion, including when it was met before an interruption.
func TestFailedMoveIsNotCompletion(t *testing.T) {
	r := startTestRedis(t)
	useConsolidation(t, live)
	ids := r.seedTenant("big", 1000)
	h := recordReads(r.rdb, "big")
	page, _, err := r.rdb.SScan(context.Background(), vecSetKey("big"), 0, "", 100).Result()
	if err != nil || len(page) == 0 {
		t.Fatal(err)
	}
	poison := page[0]
	h.failMove = map[string]error{poison: errors.New("synthetic move failure")}
	if _, _, err := h.sweepPages(r.rdb, 3); err == nil {
		t.Fatal("sweep was not cut short")
	}
	if _, err := consolidateTenant(context.Background(), r.rdb, "big"); err == nil {
		t.Error("pass reported completion although a selected record was not archived")
	}
	if n := r.active("big"); n != 1 || r.vaulted("big", ids) != len(ids)-1 {
		t.Fatalf("%d records active, want only the failing one", n)
	}
	h.failMove = nil
	if n, err := consolidateTenant(context.Background(), r.rdb, "big"); n != 1 || err != nil {
		t.Fatalf("retry = %d, %v; want the failed record archived", n, err)
	}
}

// A key of the wrong type is not a record. It is skipped, not retried forever.
func TestWrongTypeKeyDoesNotBlockSweep(t *testing.T) {
	r := startTestRedis(t)
	useConsolidation(t, live)
	ids := r.seedTenant("big", 500)
	ctx := context.Background()
	r.rdb.Set(ctx, vecKey("big", "bad"), "not a hash", 0)
	r.rdb.SAdd(ctx, vecSetKey("big"), "bad")
	if n, err := consolidateTenant(ctx, r.rdb, "big"); n != len(ids) || err != nil {
		t.Fatalf("sweep = %d, %v; want %d", n, err, len(ids))
	}
}

// Active means a member of the tenant's vec set, as it does for retrieval and
// for the ranked selector. The keyspace scan also archived hashes that had lost
// their membership; the sweep no longer finds those.
func TestSweepLeavesHashOutsideVecSet(t *testing.T) {
	r := startTestRedis(t)
	useConsolidation(t, live)
	ids := r.seedTenant("big", 3)
	ctx := context.Background()
	r.rdb.SRem(ctx, vecSetKey("big"), ids[0])
	if n, err := consolidateTenant(ctx, r.rdb, "big"); n != 2 || err != nil {
		t.Fatalf("sweep = %d, %v; want 2", n, err)
	}
	if r.rdb.Exists(ctx, vecKey("big", ids[0])).Val() != 1 || r.vaulted("big", ids[:1]) != 0 {
		t.Fatal("the hash outside the set was changed")
	}
}

// Tenants whose IDs are prefixes of one another, or hold SCAN pattern
// neighbours, keep separate records and separate progress.
func TestSweepsStayInsideTheirTenant(t *testing.T) {
	r := startTestRedis(t)
	useConsolidation(t, live)
	a, b := r.seedTenant("acme", 600), r.seedTenant("acme-2", 600)
	h := recordReads(r.rdb, "acme")
	if _, _, err := h.sweepPages(r.rdb, 3); err == nil {
		t.Fatal("sweep was not cut short")
	}
	if n := r.active("acme-2"); n != len(b) {
		t.Fatalf("sweep of acme moved %d records of acme-2", len(b)-n)
	}
	// acme's unfinished pass does not make acme-2 start part way through.
	if n, err := consolidateTenant(context.Background(), r.rdb, "acme-2"); n != len(b) || err != nil {
		t.Fatalf("acme-2 sweep = %d, %v; want %d", n, err, len(b))
	}
	left := r.active("acme")
	if left == 0 || left == len(a) {
		t.Fatalf("acme has %d active records after an unfinished sweep", left)
	}
	if n, err := consolidateTenant(context.Background(), r.rdb, "acme"); n != left || err != nil {
		t.Fatalf("acme continuation = %d, %v; want %d", n, err, left)
	}
}

// Each worker start used to begin with the same tenant, so a broker that kept
// restarting never reached the last ones.
func TestRestartedWorkerContinuesWithNextTenant(t *testing.T) {
	r := startTestRedis(t)
	useConsolidation(t, live)
	db := newTestDB(t)
	tenants := []string{"ta", "tb", "tc", "td"}
	seeded := map[string][]string{}
	for _, id := range tenants {
		if _, err := db.Exec(`INSERT INTO tenants (id, name, email) VALUES (?, ?, ?)`, id, id, id+"@example.test"); err != nil {
			t.Fatal(err)
		}
		seeded[id] = r.seedTenant(id, 300)
	}
	touched := map[string]bool{}
	for i := 0; i < 5; i++ { // t1 from newTestDB is the fifth tenant
		ctx, cancel := context.WithCancel(context.Background())
		rdb := redis.NewClient(&redis.Options{Addr: r.addr, DisableIndentity: true, ContextTimeoutEnabled: true})
		// Stop the process at the first page read for any tenant.
		for _, id := range tenants {
			h := recordReads(rdb, id)
			h.stopAt, h.stop = 1, func() { touched[id] = true; cancel() }
		}
		runConsolidation(ctx, rdb, db)
		cancel()
		rdb.Close()
	}
	for _, id := range tenants {
		if !touched[id] {
			t.Errorf("five interrupted rounds never reached tenant %s", id)
		}
	}
	// An uninterrupted round still covers everyone, wherever it begins.
	runConsolidation(context.Background(), r.rdb, db)
	for _, id := range tenants {
		if n := r.active(id); n != 0 || r.vaulted(id, seeded[id]) != 300 {
			t.Errorf("tenant %s has %d active records after a full round", id, n)
		}
	}
}

func flushTenant(s *Server, ctx context.Context) (int, map[string]any) {
	req := httptest.NewRequest(http.MethodPost, "/vault/flush-working-memory", strings.NewReader(`{"tenant_id":"t1"}`))
	req.Header.Set(s.config.Auth.APIKeyHeader, "test-key")
	req.Header.Set(s.config.Auth.TenantHeader, "t1")
	w := httptest.NewRecorder()
	s.handleVaultFlush(w, req.WithContext(ctx))
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return w.Code, body
}

// The flush endpoint states that work remains, and a retry finishes it.
func TestFlushReportsIncompleteAndRetryFinishes(t *testing.T) {
	r := startTestRedis(t)
	f := newRecallFixture(t)
	auth, err := f.s.rdb.Get(context.Background(), authCacheKey("test-key")).Result()
	if err != nil {
		t.Fatal(err)
	}
	r.rdb.Set(context.Background(), authCacheKey("test-key"), auth, time.Hour)
	f.s.rdb = r.rdb
	useConsolidation(t, live)
	ids := r.seedTenant("t1", 1200)

	h := recordReads(r.rdb, "t1")
	ctx, cancel := context.WithCancel(context.Background())
	h.stopAt, h.stop = 4, cancel
	code, body := flushTenant(f.s, ctx)
	h.stop = nil
	left := r.active("t1")
	if left == 0 || left == len(ids) {
		t.Fatalf("flush was not cut short part way: %d active", left)
	}
	if code != http.StatusServiceUnavailable || body["flushed"] != false || body["incomplete"] != true ||
		body["promoted"] != float64(len(ids)-left) || body["pass_started_at"] == nil {
		t.Fatalf("unfinished flush answered %d %v with %d records active", code, body, left)
	}
	began := body["pass_started_at"]
	code, body = flushTenant(f.s, context.Background())
	// The reply dates the pass, which began with the first request.
	if body["pass_started_at"] != began {
		t.Errorf("retry reports a pass begun at %v, want %v", body["pass_started_at"], began)
	}
	if code != http.StatusOK || body["flushed"] != true || body["promoted"] != float64(left) || r.active("t1") != 0 {
		t.Fatalf("retry answered %d %v with %d records active, want %d promoted", code, body, r.active("t1"), left)
	}
}

// Records the worker scored earlier may have gone cold since. A flush has to
// score them itself before it can say the working set was flushed.
func TestFlushDoesNotRelyOnOldScores(t *testing.T) {
	// The age of a flush left behind, or 0 for a pass left by the worker.
	for name, age := range map[string]time.Duration{
		"worker pass": 0, "old flush": 2 * flushMaxPassAge, "flush dated in the future": -flushMaxPassAge / 2,
	} {
		t.Run(name, func(t *testing.T) { testFlushAfterOldScores(t, age) })
	}
}

func testFlushAfterOldScores(t *testing.T, flushAge time.Duration) {
	r := startTestRedis(t)
	f := newRecallFixture(t)
	auth, _ := f.s.rdb.Get(context.Background(), authCacheKey("test-key")).Result()
	r.rdb.Set(context.Background(), authCacheKey("test-key"), auth, time.Hour)
	f.s.rdb = r.rdb
	useConsolidation(t, live)
	ids := r.seedTenant("t1", 800)
	setAccess := func(count string) {
		pipe := r.rdb.Pipeline()
		for _, id := range ids {
			pipe.HSet(context.Background(), vecKey("t1", id), "access_count", count)
		}
		if _, err := pipe.Exec(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	setAccess("1000000000")
	if reads, moved, err := recordReads(r.rdb, "t1").sweepPages(r.rdb, 4); err == nil || moved != 0 || len(reads) == 0 {
		t.Fatalf("worker sweep: read %d, moved %d, %v", len(reads), moved, err)
	}
	if flushAge != 0 {
		// Turn the worker's progress into that of a flush of this age.
		raw, err := r.rdb.Get(context.Background(), sweepProgressKey("t1", sweepWorker)).Bytes()
		if err != nil {
			t.Fatal(err)
		}
		var pass sweepProgress
		if err := json.Unmarshal(raw, &pass); err != nil {
			t.Fatal(err)
		}
		pass.Started = pass.Started.Add(-flushAge)
		saveSweep(context.Background(), r.rdb, "t1", sweepFlush, pass)
	}
	setAccess("1")
	code, body := flushTenant(f.s, context.Background())
	if code != http.StatusOK || body["promoted"] != float64(len(ids)) || r.active("t1") != 0 {
		t.Fatalf("flush answered %d %v with %d records still active", code, body, r.active("t1"))
	}
}

// The endpoint stops itself before the server's write timeout would drop the
// connection without any answer.
func TestFlushAnswersBeforeServerTimeout(t *testing.T) {
	r := startTestRedis(t)
	f := newRecallFixture(t)
	auth, _ := f.s.rdb.Get(context.Background(), authCacheKey("test-key")).Result()
	r.rdb.Set(context.Background(), authCacheKey("test-key"), auth, time.Hour)
	f.s.rdb = r.rdb
	f.s.config.Server.Timeout = 2
	useConsolidation(t, dryRun)
	r.seedTenant("t1", 6000)
	start := time.Now()
	code, body := flushTenant(f.s, context.Background())
	if took := time.Since(start); took >= 2*time.Second || code != http.StatusServiceUnavailable || body["incomplete"] != true {
		t.Fatalf("answered %d %v after %v, want an incomplete reply within 2s", code, body, took)
	}
	for i := 0; i < 10 && code != http.StatusOK; i++ {
		code, body = flushTenant(f.s, context.Background())
	}
	if code != http.StatusOK || body["flushed"] != true {
		t.Fatalf("retries never finished: %d %v", code, body)
	}
}

// A store, import or forget for the same tenant can hold its write lock for
// longer than a sweep may run. The flush has to answer while the connection is
// still open, so this goes through a server with the configured write timeout.
func TestFlushAnswersWhileTenantLockIsHeld(t *testing.T) {
	r := startTestRedis(t)
	f := newRecallFixture(t)
	auth, _ := f.s.rdb.Get(context.Background(), authCacheKey("test-key")).Result()
	r.rdb.Set(context.Background(), authCacheKey("test-key"), auth, time.Hour)
	f.s.rdb = r.rdb
	f.s.config.Server.Timeout = 3
	useConsolidation(t, live)
	ids := r.seedTenant("t1", 50)

	srv := httptest.NewUnstartedServer(brokerRoutes(f.s))
	srv.Config.WriteTimeout = time.Duration(f.s.config.Server.Timeout) * time.Second
	srv.Start()
	defer srv.Close()
	flush := func() (int, map[string]any, error) {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/vault/flush-working-memory", strings.NewReader(`{"tenant_id":"t1"}`))
		req.Header.Set(f.s.config.Auth.APIKeyHeader, "test-key")
		req.Header.Set(f.s.config.Auth.TenantHeader, "t1")
		resp, err := srv.Client().Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		var body map[string]any
		return resp.StatusCode, body, json.NewDecoder(resp.Body).Decode(&body)
	}

	release := sync.OnceFunc(lockMemoryTenant("t1"))
	defer release()
	time.AfterFunc(5*time.Second, release) // a sweep that ignores its deadline still ends
	code, body, err := flush()
	if err != nil || code != http.StatusServiceUnavailable || body["incomplete"] != true || body["promoted"] != 0.0 {
		t.Errorf("flush with the lock held answered %d %v, %v; want an incomplete reply", code, body, err)
	}
	release()
	code, body, err = flush()
	if err != nil || code != http.StatusOK || r.active("t1") != 0 || r.vaulted("t1", ids) != len(ids) {
		t.Fatalf("retry answered %d %v, %v with %d records active", code, body, err, r.active("t1"))
	}
}

// Both selectors give up on the lock when their time is over. Nothing was
// tried, so nothing counts as a failed promotion.
func TestSweepStopsWaitingForTenantLock(t *testing.T) {
	ranked := func(c *ConsolidationConfig) { c.PromoteLive, c.DemoteFraction, c.DemoteFloor = true, 0.5, 1000 }
	for _, tc := range []struct {
		name       string
		policy     func(*ConsolidationConfig)
		moves      int
		incomplete bool // the ranked selector reports a cut short sweep through ctx alone
	}{{"threshold", live, 50, true}, {"ranked", ranked, 25, false}} {
		t.Run(tc.name, func(t *testing.T) {
			r := startTestRedis(t)
			useConsolidation(t, tc.policy)
			ids := r.seedTenant("t1", 50)
			release := sync.OnceFunc(lockMemoryTenant("t1"))
			defer release()
			time.AfterFunc(5*time.Second, release)
			failures := consolidationMetrics.promotionFailures.Load()

			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			start := time.Now()
			res, err := consolidateOne(ctx, r.rdb, "t1", sweepWorker)
			if took := time.Since(start); took > 3*time.Second {
				t.Errorf("sweep with a 500ms limit returned after %v", took)
			}
			if res.promoted != 0 || errors.Is(err, errSweepIncomplete) != tc.incomplete || r.active("t1") != len(ids) {
				t.Errorf("sweep = %d, %v with %d of %d records active", res.promoted, err, r.active("t1"), len(ids))
			}
			if n := consolidationMetrics.promotionFailures.Load() - failures; n != 0 {
				t.Errorf("%d failed promotions counted, none was tried", n)
			}
			release()
			res, err = consolidateOne(context.Background(), r.rdb, "t1", sweepWorker)
			if res.promoted != tc.moves || err != nil || r.vaulted("t1", ids) != tc.moves {
				t.Fatalf("next sweep = %d, %v; want %d", res.promoted, err, tc.moves)
			}
		})
	}
}

// A sweep that ends before it knows where to continue is unfinished like any
// other: counted once, and continued by the next one. Its reply gives no start
// date, because the pass it could not read may have begun long ago.
func TestSweepThatCannotReadProgressIsCounted(t *testing.T) {
	r := startTestRedis(t)
	f := newRecallFixture(t)
	auth, _ := f.s.rdb.Get(context.Background(), authCacheKey("test-key")).Result()
	r.rdb.Set(context.Background(), authCacheKey("test-key"), auth, time.Hour)
	f.s.rdb = r.rdb
	useConsolidation(t, live)
	ids := r.seedTenant("t1", 1200)
	count := consolidationMetrics.sweepIncomplete.Load()
	counted := func(when string) {
		t.Helper()
		if n := consolidationMetrics.sweepIncomplete.Load() - count; n != 1 {
			t.Errorf("%s: sweep_incomplete rose by %d, want 1", when, n)
		}
		count = consolidationMetrics.sweepIncomplete.Load()
	}

	h := recordReads(r.rdb, "t1")
	ctx, cancel := context.WithCancel(context.Background())
	h.stopAt, h.stop = 4, cancel
	_, body := flushTenant(f.s, ctx)
	h.stop = nil
	began, left := body["pass_started_at"], r.active("t1")
	if began == nil || left == 0 || left == len(ids) {
		t.Fatalf("flush was not cut short part way: %v, %d active", body, left)
	}
	counted("cut short part way")

	h.failGet = map[string]error{sweepProgressKey("t1", sweepFlush): errors.New("synthetic read failure")}
	code, body := flushTenant(f.s, context.Background())
	if at, ok := body["pass_started_at"]; code != http.StatusServiceUnavailable || body["incomplete"] != true || (ok && at != began) {
		t.Errorf("flush answered %d %v; the pass began at %v", code, body, began)
	}
	counted("progress unreadable")
	h.failGet = nil

	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if n, err := consolidateTenant(ended, r.rdb, "t1"); n != 0 || !errors.Is(err, errSweepIncomplete) {
		t.Errorf("sweep without time = %d, %v", n, err)
	}
	counted("no time left")

	code, body = flushTenant(f.s, context.Background())
	if code != http.StatusOK || body["promoted"] != float64(left) || body["pass_started_at"] != began || r.active("t1") != 0 {
		t.Fatalf("retry answered %d %v with %d records active", code, body, r.active("t1"))
	}
	if n := consolidationMetrics.sweepIncomplete.Load() - count; n != 0 {
		t.Errorf("a finished sweep was counted as incomplete")
	}
}

// scriptedSet serves SSCAN over a fixed page list and INFO with a chosen run
// ID, so continuation is covered where no redis-server is installed.
type scriptedSet struct {
	key   string
	pages [][]string
	runID string
	scans []uint64
	fail  map[uint64]error
	// failRead fails the reads of the page at this cursor the way go-redis
	// does without a connection: Exec returns the error, the commands do not.
	failRead map[uint64]error
	failDel  error
	onMove   func() // runs before each archive move reaches Redis
}

func (h *scriptedSet) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *scriptedSet) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if len(h.scans) > 0 && cmds[0].Name() == "hmget" {
			if err := h.failRead[h.scans[len(h.scans)-1]]; err != nil {
				return err
			}
		}
		return next(ctx, cmds)
	}
}
func (h *scriptedSet) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if h.onMove != nil && cmd.Name() == "evalsha" && cmd.Args()[1] == bm25MoveScript.Hash() {
			h.onMove()
			if err := ctx.Err(); err != nil {
				cmd.SetErr(err)
				return err
			}
		}
		switch c := cmd.(type) {
		case *redis.StringCmd:
			if cmd.Name() == "info" && h.runID == "" {
				cmd.SetErr(errors.New("NOPERM synthetic ACL"))
				return cmd.Err()
			}
			if cmd.Name() == "info" {
				c.SetVal("# Server\r\nredis_version:7.4.2\r\nrun_id:" + h.runID + "\r\n")
				return nil
			}
		case *redis.IntCmd:
			if cmd.Name() == "del" && h.failDel != nil {
				cmd.SetErr(h.failDel)
				return h.failDel
			}
		case *redis.ScanCmd:
			if cmd.Name() == "sscan" && cmd.Args()[1] == h.key {
				cursor := cmd.Args()[2].(uint64)
				h.scans = append(h.scans, cursor)
				if err := h.fail[cursor]; err != nil {
					cmd.SetErr(err)
					return err
				}
				next := cursor + 1
				if int(next) >= len(h.pages) {
					next = 0
				}
				c.SetVal(h.pages[cursor], next)
				return nil
			}
		}
		return next(ctx, cmd)
	}
}

func TestSweepContinuationWithoutRealRedis(t *testing.T) {
	setup := func(t *testing.T) (*redis.Client, *scriptedSet) {
		f := newRecallFixture(t)
		useConsolidation(t, live)
		for _, id := range []string{"a", "b", "c", "d"} {
			seedColdRecord(t, f.s.rdb, id)
		}
		// "a" and "b" are returned twice, as SSCAN may do.
		h := &scriptedSet{key: vecSetKey("t1"), runID: "one", fail: map[uint64]error{}, failRead: map[uint64]error{},
			pages: [][]string{{"a", "a"}, {"b"}, {"c", "a", "b"}, {"d"}}}
		f.s.rdb.AddHook(h)
		return f.s.rdb, h
	}
	ctx := context.Background()
	lost := errors.New("synthetic connection loss")

	t.Run("duplicates", func(t *testing.T) {
		rdb, h := setup(t)
		if n, err := consolidateTenant(ctx, rdb, "t1"); n != 4 || err != nil || !slices.Equal(h.scans, []uint64{0, 1, 2, 3}) {
			t.Fatalf("sweep = %d, %v over cursors %v", n, err, h.scans)
		}
	})
	t.Run("resumes at the failed page", func(t *testing.T) {
		rdb, h := setup(t)
		h.fail[2] = lost
		if n, err := consolidateTenant(ctx, rdb, "t1"); n != 2 || !errors.Is(err, lost) {
			t.Fatalf("cut short sweep = %d, %v", n, err)
		}
		delete(h.fail, 2)
		h.scans = nil
		if n, err := consolidateTenant(ctx, rdb, "t1"); n != 2 || err != nil || !slices.Equal(h.scans, []uint64{2, 3}) {
			t.Fatalf("continued sweep = %d, %v over cursors %v", n, err, h.scans)
		}
		h.scans = nil
		if n, err := consolidateTenant(ctx, rdb, "t1"); n != 0 || err != nil || !slices.Equal(h.scans, []uint64{0, 1, 2, 3}) {
			t.Fatalf("next pass = %d, %v over cursors %v", n, err, h.scans)
		}
	})
	t.Run("page read without a connection", func(t *testing.T) {
		rdb, h := setup(t)
		h.failRead[1] = lost
		if n, err := consolidateTenant(ctx, rdb, "t1"); n != 1 || !errors.Is(err, lost) {
			t.Fatalf("sweep = %d, %v; want the unread page reported", n, err)
		}
		delete(h.failRead, 1)
		h.scans = nil
		if n, err := consolidateTenant(ctx, rdb, "t1"); n != 3 || err != nil || !slices.Equal(h.scans, []uint64{1, 2, 3}) {
			t.Fatalf("continued sweep = %d, %v over cursors %v", n, err, h.scans)
		}
	})
	t.Run("progress that cannot be cleared", func(t *testing.T) {
		// The next pass would continue from the leftover cursor and could
		// report completion after reading only the last page.
		rdb, h := setup(t)
		h.failDel = lost
		if n, err := consolidateTenant(ctx, rdb, "t1"); n != 4 || !errors.Is(err, lost) {
			t.Fatalf("sweep = %d, %v; want completion withheld", n, err)
		}
	})
	t.Run("time runs out during a move", func(t *testing.T) {
		// The record was not archived, and it is not a failed one either. Its
		// page is done again and the pass can still complete.
		rdb, h := setup(t)
		short, cancel := context.WithCancel(ctx)
		defer cancel()
		moves := 0
		h.onMove = func() {
			if moves++; moves == 3 { // "a", its duplicate, then "b" on page 1
				cancel()
			}
		}
		if n, err := consolidateTenant(short, rdb, "t1"); n != 1 || !errors.Is(err, context.Canceled) {
			t.Fatalf("cut short sweep = %d, %v", n, err)
		}
		h.scans = nil
		if n, err := consolidateTenant(ctx, rdb, "t1"); n != 3 || err != nil || !slices.Equal(h.scans, []uint64{1, 2, 3}) {
			t.Fatalf("continued sweep = %d, %v over cursors %v", n, err, h.scans)
		}
	})
	t.Run("wrong type last on its page", func(t *testing.T) {
		rdb, h := setup(t)
		rdb.Set(ctx, vecKey("t1", "bad"), "not a hash", 0)
		h.pages[1] = []string{"b", "bad"}
		if n, err := consolidateTenant(ctx, rdb, "t1"); n != 4 || err != nil {
			t.Fatalf("sweep = %d, %v; want every record archived", n, err)
		}
	})
	t.Run("unusable progress", func(t *testing.T) {
		rdb, _ := setup(t)
		key := sweepProgressKey("t1", sweepWorker)
		rdb.Set(ctx, key, "not json", 0)
		if n, err := consolidateTenant(ctx, rdb, "t1"); n != 4 || err != nil {
			t.Fatalf("sweep over corrupt progress = %d, %v", n, err)
		}
		rdb.HSet(ctx, key, "field", "value")
		if n, err := consolidateTenant(ctx, rdb, "t1"); n != 0 || err != nil {
			t.Fatalf("sweep over progress of the wrong type = %d, %v", n, err)
		}
	})
	t.Run("INFO denied", func(t *testing.T) {
		rdb, h := setup(t)
		h.runID, h.fail[2] = "", lost
		if n, err := consolidateTenant(ctx, rdb, "t1"); n != 2 || !errors.Is(err, lost) || !strings.Contains(err.Error(), "progress not kept") {
			t.Fatalf("cut short sweep = %d, %v", n, err)
		}
		delete(h.fail, 2)
		h.scans = nil
		if n, err := consolidateTenant(ctx, rdb, "t1"); n != 2 || !errors.Is(err, errSweepIncomplete) || !slices.Equal(h.scans, []uint64{0, 1, 2, 3}) {
			t.Fatalf("next sweep = %d, %v over cursors %v; want completion withheld", n, err, h.scans)
		}
		h.pages = [][]string{{"a", "b", "c", "d"}}
		if _, err := consolidateTenant(ctx, rdb, "t1"); err != nil {
			t.Fatalf("single page sweep: %v", err)
		}
	})
	t.Run("new Redis process", func(t *testing.T) {
		rdb, h := setup(t)
		h.fail[2] = lost
		_, _ = consolidateTenant(ctx, rdb, "t1")
		delete(h.fail, 2)
		h.scans, h.runID = nil, "two"
		if _, err := consolidateTenant(ctx, rdb, "t1"); err != nil || !slices.Equal(h.scans, []uint64{0, 1, 2, 3}) {
			t.Fatalf("sweep after restart: %v over cursors %v", err, h.scans)
		}
	})
}

// The flush contract and the tenant order, covered without a redis-server.
func TestFlushContractWithoutRealRedis(t *testing.T) {
	f := newRecallFixture(t)
	useConsolidation(t, live)
	for _, id := range []string{"a", "b", "c"} {
		seedColdRecord(t, f.s.rdb, id)
	}
	h := &scriptedSet{key: vecSetKey("t1"), runID: "one", pages: [][]string{{"a"}, {"b"}, {"c"}},
		fail: map[uint64]error{1: errors.New("synthetic connection loss")}}
	f.s.rdb.AddHook(h)
	code, body := flushTenant(f.s, context.Background())
	if code != http.StatusServiceUnavailable || body["flushed"] != false || body["incomplete"] != true ||
		body["promoted"] != 1.0 || body["pass_started_at"] == nil || body["error"] == nil {
		t.Fatalf("unfinished flush answered %d %v", code, body)
	}
	h.fail, h.scans = nil, nil
	code, body = flushTenant(f.s, context.Background())
	if code != http.StatusOK || body["flushed"] != true || body["promoted"] != 2.0 || !slices.Equal(h.scans, []uint64{1, 2}) {
		t.Fatalf("retry answered %d %v over cursors %v", code, body, h.scans)
	}
}

func TestTenantsAfterLast(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	for last, want := range map[string]string{"": "a b d", "a": "b d a", "b": "d a b", "c": "d a b", "d": "a b d", "z": "a b d"} {
		f.s.rdb.Del(ctx, consolidationLastTenantKey)
		if last != "" {
			f.s.rdb.Set(ctx, consolidationLastTenantKey, last, 0)
		}
		if got := strings.Join(tenantsAfterLast(ctx, f.s.rdb, []string{"d", "a", "b"}), " "); got != want {
			t.Errorf("after %q: %s, want %s", last, got, want)
		}
	}
}

// A worker that is shutting down must not walk the tenant pointer past tenants
// it never tried.
func TestCancelledRoundKeepsTenantPointer(t *testing.T) {
	f := newRecallFixture(t)
	useConsolidation(t, live)
	for _, id := range []string{"t2", "t3"} {
		if _, err := f.s.db.Exec(`INSERT INTO tenants (id, name, email) VALUES (?, ?, ?)`, id, id, id+"@example.test"); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := recordReads(f.s.rdb, "t1")
	h.stopAt, h.stop = 1, cancel
	seedColdRecord(t, f.s.rdb, "a")
	runConsolidation(ctx, f.s.rdb, f.s.db)
	if got := f.s.rdb.Get(context.Background(), consolidationLastTenantKey).Val(); got != "t1" {
		t.Fatalf("tenant pointer = %q, want t1", got)
	}
}
