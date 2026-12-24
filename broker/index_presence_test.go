package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

const presencePath = "/admin/index/presence"
const emptyPoints = `{"result":[],"status":"ok","time":0.001}`
const presenceUUID = "aaaaaaaa-1234-4abc-8def-0123456789ab"

type presenceFixture struct {
	s      *Server
	mr     *miniredis.Miniredis
	mux    http.Handler
	probes [][]string
	reply  func() *http.Response
}

func presenceReply(body string) *http.Response {
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(body)), ContentLength: -1}
}

func newPresenceFixture(t *testing.T) *presenceFixture {
	t.Helper()
	t.Setenv("ADMIN_USER", "operator")
	t.Setenv("ADMIN_PASS", "fixture")
	mr := miniredis.RunT(t)
	s := &Server{config: &Config{}, rdb: redis.NewClient(&redis.Options{Addr: mr.Addr()}), db: newTestDB(t)}
	t.Cleanup(func() { _ = s.rdb.Close() })
	s.config.Auth.TenantHeader = tenantHeaderName
	s.config.Auth.APIKeyHeader = apiKeyHeaderName
	f := &presenceFixture{s: s, mr: mr, mux: brokerRoutes(s), reply: func() *http.Response { return presenceReply(emptyPoints) }}
	old := defaultQdrantClient
	t.Cleanup(func() { defaultQdrantClient = old })
	defaultQdrantClient = &QdrantClient{baseURL: "https://fixture.invalid", apiKey: "fixture", httpClient: &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != "POST" || r.URL.String() != "https://fixture.invalid/collections/t1/points" ||
			r.Header.Get("api-key") != "fixture" || r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected backend request %s %s", r.Method, r.URL)
			return nil, errors.New("unexpected backend request")
		}
		var body map[string]json.RawMessage
		var ids []string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body) != 3 ||
			string(body["with_payload"]) != `["source_id"]` || string(body["with_vector"]) != "false" ||
			json.Unmarshal(body["ids"], &ids) != nil || len(ids) == 0 || len(ids) > maxPresenceMembers {
			t.Errorf("unexpected retrieval body %v", body)
			return nil, errors.New("unexpected retrieval body")
		}
		slices.Sort(ids)
		f.probes = append(f.probes, ids)
		return f.reply(), nil
	})}}
	return f
}

func (f *presenceFixture) seed(t *testing.T, tenant, id string) {
	t.Helper()
	ctx := context.Background()
	if err := f.s.rdb.SAdd(ctx, vecSetKey(tenant), id).Err(); err != nil {
		t.Fatal(err)
	}
	if err := f.s.rdb.HSet(ctx, vecKey(tenant, id), "embedding", "[1,0]", "text", "synthetic", "indexed_revision", "old").Err(); err != nil {
		t.Fatal(err)
	}
}

func (f *presenceFixture) request() *http.Request {
	req := httptest.NewRequest("GET", presencePath, nil)
	req.SetBasicAuth("operator", "fixture")
	req.Header.Set(f.s.config.Auth.TenantHeader, "t1")
	return req
}

func (f *presenceFixture) check(t *testing.T, r *http.Request, code int, status string) map[string]any {
	t.Helper()
	w := httptest.NewRecorder()
	f.mux.ServeHTTP(w, r)
	var result map[string]any
	if w.Code != code || w.Header().Get("Cache-Control") != "no-store" || w.Body.Len() > 512 ||
		json.Unmarshal(w.Body.Bytes(), &result) != nil || result["advisory"] != true || result["status"] != status {
		t.Fatalf("got %d %s, want %d %s", w.Code, w.Body.String(), code, status)
	}
	if code != 200 && (len(result) != 3 || result["error"] == nil || strings.Contains(w.Body.String(), "synthetic")) {
		t.Fatalf("partial or sensitive failure response %s", w.Body.String())
	}
	return result
}

func TestIndexPresenceReadOnly(t *testing.T) {
	f := newPresenceFixture(t)
	ctx, rdb := context.Background(), f.s.rdb
	for _, id := range []string{"note", "absent", "archived", "forgotten"} {
		f.seed(t, "t1", id)
	}
	f.seed(t, "t2", "foreign")
	f.seed(t, "t2", "note")
	if err := rdb.Set(ctx, memoryTombstoneKey("t2", "note"), "other", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := rdb.Set(ctx, memoryTombstoneKey("t1", "forgotten"), "hidden", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := rdb.HSet(ctx, memoryVaultKey("t1", "archived"), "text", "hidden").Err(); err != nil {
		t.Fatal(err)
	}
	if err := rdb.ZAdd(ctx, semanticPendingKey, redis.Z{Member: semanticMember("t1", "absent"), Score: 1},
		redis.Z{Member: semanticMember("t2", "foreign"), Score: 9e12}).Err(); err != nil {
		t.Fatal(err)
	}
	wire, absent := "note", "absent"
	ensureUUID(&wire)
	ensureUUID(&absent)
	want := []string{wire, absent}
	slices.Sort(want)
	f.reply = func() *http.Response {
		return presenceReply(fmt.Sprintf(`{"status":"ok","result":[{"id":%q,"payload":{"source_id":"note"}}]}`, wire))
	}
	if _, err := f.s.db.Exec("PRAGMA query_only=ON"); err != nil {
		t.Fatal(err)
	}
	before := f.mr.Dump()
	rec := new(commandRecorder)
	rdb.AddHook(rec)
	for i, maintenance := range []bool{false, true} {
		f.s.config.MaintenanceMode = maintenance
		got := f.check(t, f.request(), 200, "observed")
		if len(got) != 6 || got["tenant_id"] != "t1" || got["checked"] != float64(2) || got["present"] != float64(1) || got["missing"] != float64(1) {
			t.Fatalf("unexpected observation %v", got)
		}
		if len(f.probes) != i+1 || !slices.Equal(f.probes[i], want) {
			t.Fatalf("wrong probe scope %v", f.probes)
		}
	}
	if f.mr.Dump() != before {
		t.Fatal("diagnostic changed Redis data")
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	var commands []string
	for _, cmd := range rec.cmds {
		commands = append(commands, cmd.Name())
		for _, arg := range cmd.Args() {
			if s, ok := arg.(string); ok && (strings.HasPrefix(s, "tenant:t2:") || s == semanticPendingKey) {
				t.Fatalf("unrelated key %q", s)
			}
		}
	}
	// Both scripts execute under Redis read-only enforcement. The only
	// command between MULTI and EXEC is SCARD, even in maintenance mode.
	const one = "eval_ro watch eval_ro multi scard exec unwatch"
	if strings.Join(commands, " ") != one+" "+one {
		t.Fatalf("unexpected Redis commands %v", commands)
	}
}

func TestIndexPresenceSaturation(t *testing.T) {
	f := newPresenceFixture(t)
	f.seed(t, "t1", "one")
	f.seed(t, "t2", "other")
	if _, err := f.s.db.Exec(`INSERT INTO tenants (id,name,email) VALUES ('t2','Other','test@example.test')`); err != nil {
		t.Fatal(err)
	}

	// Leave one connection for an ordinary request while every diagnostic
	// slot is holding a WATCH across an in-flight retrieval.
	pool := redis.NewClient(&redis.Options{Addr: f.mr.Addr(), PoolSize: maxConcurrentPresence + 1, PoolTimeout: time.Second})
	defer pool.Close()
	mux := brokerRoutes(&Server{config: f.s.config, db: f.s.db, rdb: pool})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()
	entered := make(chan struct{}, maxConcurrentPresence)
	release := make(chan struct{})
	done := make(chan int, maxConcurrentPresence)
	original := defaultQdrantClient.httpClient.Transport
	defaultQdrantClient.httpClient.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		_ = r.Body.Close()
		entered <- struct{}{}
		select {
		case <-release:
			return presenceReply(emptyPoints), nil
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	})
	for range maxConcurrentPresence {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, f.request().WithContext(ctx))
			done <- w.Code
		}()
	}
	for range maxConcurrentPresence {
		select {
		case <-entered:
		case code := <-done:
			t.Fatalf("probe exited early with %d", code)
		case <-ctx.Done():
			t.Fatal("probes did not reach the backend")
		}
	}
	if stats := pool.PoolStats(); stats.TotalConns-stats.IdleConns != maxConcurrentPresence {
		t.Fatalf("unexpected number of pinned connections: %+v", stats)
	}

	// Another tenant on another Server must fail before its first Redis call.
	rec := new(commandRecorder)
	f.s.rdb.AddHook(rec)
	req := f.request().WithContext(ctx)
	req.Header.Set(tenantHeaderName, "t2")
	got := f.check(t, req, 503, "unknown")
	if got["error"] != "diagnostic_busy" || len(rec.cmds) != 0 {
		t.Fatalf("saturation reached Redis or returned the wrong error: %v", got)
	}
	read := httptest.NewRequest(http.MethodGet, "/admin/index/outbox", nil).WithContext(ctx)
	read.Header = f.request().Header
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, read)
	if w.Code != http.StatusOK {
		t.Fatalf("unrelated read failed during saturation: %d", w.Code)
	}

	close(release)
	wg.Wait()
	defaultQdrantClient.httpClient.Transport = original
	for range maxConcurrentPresence {
		if code := <-done; code != http.StatusOK {
			t.Fatalf("admitted diagnostic returned %d", code)
		}
	}
	if stats := pool.PoolStats(); stats.TotalConns != stats.IdleConns || len(presenceSlots) != 0 {
		t.Fatalf("diagnostic leaked a connection or slot: %+v", stats)
	}
	f.check(t, f.request(), 200, "observed")
}

func TestIndexPresenceRequestScope(t *testing.T) {
	f := newPresenceFixture(t)
	f.seed(t, "t1", "note")
	if _, err := f.s.db.Exec(`INSERT INTO tenants (id,name,email,status) VALUES ('t2','Other','test@example.test','suspended')`); err != nil {
		t.Fatal(err)
	}
	rec := new(commandRecorder)
	f.s.rdb.AddHook(rec)
	for _, tc := range []struct {
		name   string
		code   int
		change func(*http.Request)
	}{
		{"no auth", 401, func(r *http.Request) { r.Header.Del("Authorization") }},
		{"wrong auth", 401, func(r *http.Request) { r.SetBasicAuth("operator", "wrong") }},
		{"duplicate auth", 401, func(r *http.Request) { r.Header.Add("Authorization", "Bearer bad") }},
		{"mixed auth", 401, func(r *http.Request) { r.Header.Set(apiKeyHeaderName, "fixture") }},
		{"tenant key only", 401, func(r *http.Request) { r.Header.Del("Authorization"); r.Header.Set(apiKeyHeaderName, "fixture") }},
		{"no tenant", 400, func(r *http.Request) { r.Header.Del(tenantHeaderName) }},
		{"duplicate tenant", 400, func(r *http.Request) { r.Header.Add(tenantHeaderName, "t2") }},
		{"inactive", 404, func(r *http.Request) { r.Header.Set(tenantHeaderName, "t2") }},
		{"unknown", 404, func(r *http.Request) { r.Header.Set(tenantHeaderName, "absent") }},
		{"path", 400, func(r *http.Request) { r.Header.Set(tenantHeaderName, "t1/../t2") }},
		{"dot", 400, func(r *http.Request) { r.Header.Set(tenantHeaderName, ".") }},
		{"parent", 400, func(r *http.Request) { r.Header.Set(tenantHeaderName, "..") }},
		{"long", 400, func(r *http.Request) { r.Header.Set(tenantHeaderName, strings.Repeat("x", 129)) }},
		{"query", 400, func(r *http.Request) { r.URL.RawQuery = "tenant_id=t2" }},
		{"apply", 400, func(r *http.Request) { r.URL.RawQuery = "apply=true" }},
		{"post", 405, func(r *http.Request) { r.Method = http.MethodPost }},
		{"undeclared body", 400, func(r *http.Request) { r.Body = io.NopCloser(strings.NewReader("apply")) }},
		{"body", 400, func(r *http.Request) {
			r.Body = io.NopCloser(strings.NewReader(`{"apply":true}`))
			r.ContentLength = 14
		}},
		{"chunked", 400, func(r *http.Request) { r.TransferEncoding = []string{"chunked"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := f.request()
			tc.change(req)
			f.check(t, req, tc.code, "unknown")
		})
	}
	f.s.config.Auth.TenantHeader = "X-Custom-Tenant"
	f.s.config.Auth.APIKeyHeader = "X-Custom-Key"
	mixed := f.request()
	mixed.Header.Set("X-Custom-Key", "fixture")
	f.check(t, mixed, 401, "unknown")
	req := f.request()
	req.Header.Set(tenantHeaderName, "t2")
	f.check(t, req, 400, "unknown")
	if len(rec.cmds) != 0 || len(f.probes) != 0 {
		t.Fatal("refused request reached a data store")
	}
	f.check(t, f.request(), 200, "observed")
}

func TestIndexPresenceAliases(t *testing.T) {
	named := "my-note"
	literal := named
	ensureUUID(&literal)
	for _, tc := range []struct{ name, a, b string }{
		{"case", presenceUUID, strings.ToUpper(presenceUUID)},
		{"compact", presenceUUID, strings.ReplaceAll(presenceUUID, "-", "")},
		{"literal", named, literal},
		{"residue", named, literal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPresenceFixture(t)
			f.seed(t, "t1", tc.a)
			f.seed(t, "t1", tc.b)
			if tc.name == "residue" {
				f.mr.HSet(memoryVaultKey("t1", tc.b), "text", "hidden")
			}
			f.check(t, f.request(), 409, "ambiguous")
			if len(f.probes) != 0 {
				t.Fatal("probed a shared wire ID")
			}
		})
	}
	f := newPresenceFixture(t)
	f.seed(t, "t1", presenceUUID)
	f.seed(t, "t2", strings.ToUpper(presenceUUID))
	f.check(t, f.request(), 200, "observed")
	// An old collision solely among excluded records cannot classify
	// an unrelated active record or expose the hidden owners.
	f.seed(t, "t1", named)
	f.seed(t, "t1", literal)
	f.mr.HSet(memoryVaultKey("t1", named), "text", "hidden")
	if err := f.mr.Set(memoryTombstoneKey("t1", literal), "hidden"); err != nil {
		t.Fatal(err)
	}
	got := f.check(t, f.request(), 200, "observed")
	if got["checked"] != float64(1) || len(f.probes) != 2 || !slices.Equal(f.probes[1], []string{presenceUUID}) {
		t.Fatalf("excluded aliases affected diagnostic %v", got)
	}
}

func TestIndexPresenceBudget(t *testing.T) {
	f := newPresenceFixture(t)
	for i := 0; i < maxPresenceMembers-1; i++ {
		f.seed(t, "t1", fmt.Sprintf("id-%d", i))
	}
	f.seed(t, "t1", strings.Repeat("x", maxIdentifierLength))
	got := f.check(t, f.request(), 200, "observed")
	if got["missing"] != float64(maxPresenceMembers) || len(f.probes) != 1 || len(f.probes[0]) != maxPresenceMembers {
		t.Fatalf("boundary %v", got)
	}
	// Even an archived member counts toward the raw snapshot budget.
	f.seed(t, "t1", "extra")
	f.mr.HSet(memoryVaultKey("t1", "extra"), "text", "hidden")
	rec := new(commandRecorder)
	f.s.rdb.AddHook(rec)
	got = f.check(t, f.request(), 409, "unknown")
	if got["error"] != "over_budget" || len(f.probes) != 1 || len(rec.cmds) != 1 || rec.cmds[0].Name() != "eval_ro" {
		t.Fatalf("over-budget work %v", got)
	}
	reply, err := rec.cmds[0].(*redis.Cmd).StringSlice()
	if err != nil || !slices.Equal(reply, []string{"65"}) {
		t.Fatalf("expected only cardinality, got %v %v", reply, err)
	}
}

func TestIndexPresenceIncomplete(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
	}{
		{"empty", 409}, {"all excluded", 409}, {"dangling", 409}, {"empty embedding", 409},
		{"invalid", 409}, {"oversize", 409}, {"wrong set type", 503}, {"wrong hash type", 503}, {"db unavailable", 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPresenceFixture(t)
			if tc.name != "empty" {
				f.seed(t, "t1", "good")
			}
			switch tc.name {
			case "all excluded":
				f.mr.HSet(memoryVaultKey("t1", "good"), "text", "hidden")
			case "dangling":
				if _, err := f.mr.SAdd(vecSetKey("t1"), "missing"); err != nil {
					t.Fatal(err)
				}
			case "empty embedding":
				f.seed(t, "t1", "broken")
				f.mr.HSet(vecKey("t1", "broken"), "embedding", "")
			case "invalid":
				f.seed(t, "t1", "bad:key")
			case "oversize":
				f.seed(t, "t1", strings.Repeat("x", 129))
			case "wrong set type":
				f.mr.Del(vecSetKey("t1"))
				if err := f.mr.Set(vecSetKey("t1"), "wrong"); err != nil {
					t.Fatal(err)
				}
			case "wrong hash type":
				f.mr.Del(vecKey("t1", "good"))
				if err := f.mr.Set(vecKey("t1", "good"), "wrong"); err != nil {
					t.Fatal(err)
				}
			case "db unavailable":
				if err := f.s.db.Close(); err != nil {
					t.Fatal(err)
				}
			}
			f.check(t, f.request(), tc.code, "unknown")
			if len(f.probes) != 0 {
				t.Fatal("probed an incomplete snapshot")
			}
		})
	}
}

type presenceHook struct {
	commandRecorder
	after func(redis.Cmder)
}

func (hook *presenceHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if err := next(ctx, cmd); err != nil {
			return err
		}
		hook.after(cmd)
		return nil
	}
}

func TestIndexPresenceIncompleteReplies(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		reply        []any
	}{
		{"bad size", presenceMembers, []any{"bad", "one"}},
		{"truncated set", presenceMembers, []any{"2", "one"}},
		{"duplicate member", presenceMembers, []any{"2", "one", "one"}},
		{"truncated states", presenceEligibility, []any{int64(1)}},
		{"unknown state", presenceEligibility, []any{int64(1), int64(3)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPresenceFixture(t)
			f.seed(t, "t1", "one")
			f.seed(t, "t1", "two")
			f.s.rdb.AddHook(&presenceHook{after: func(cmd redis.Cmder) {
				if cmd.Name() == "eval_ro" && cmd.Args()[1] == tc.script {
					cmd.(*redis.Cmd).SetVal(tc.reply)
				}
			}})
			f.check(t, f.request(), 409, "unknown")
			if len(f.probes) != 0 {
				t.Fatal("partial snapshot reached Qdrant")
			}
		})
	}
}

func TestIndexPresenceSameSizeSwapBeforeWatch(t *testing.T) {
	f := newPresenceFixture(t)
	f.seed(t, "t1", "first")
	// Change membership in the gap between bounded enumeration and WATCH.
	f.s.rdb.AddHook(&presenceHook{after: func(cmd redis.Cmder) {
		if cmd.Name() == "eval_ro" && cmd.Args()[1] == presenceMembers {
			if _, err := f.mr.SRem(vecSetKey("t1"), "first"); err != nil {
				t.Fatal(err)
			}
			if _, err := f.mr.SAdd(vecSetKey("t1"), "second"); err != nil {
				t.Fatal(err)
			}
		}
	}})
	got := f.check(t, f.request(), 409, "unknown")
	if got["error"] != "snapshot_changed" || len(f.probes) != 0 {
		t.Fatalf("used stale membership %v", got)
	}
}

func TestIndexPresenceStaleDuringProbe(t *testing.T) {
	for _, change := range []string{"same size", "swap back", "forget", "archive", "source", "worker ack", "suspend", "cancel", "stale conflict"} {
		t.Run(change, func(t *testing.T) {
			f := newPresenceFixture(t)
			f.seed(t, "t1", presenceUUID)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			code := 409
			if change == "suspend" {
				code = 404
			}
			if change == "cancel" {
				code = 503
			}
			f.reply = func() *http.Response {
				set := vecSetKey("t1")
				switch change {
				case "same size", "swap back":
					if _, err := f.mr.SRem(set, presenceUUID); err != nil {
						t.Fatal(err)
					}
					next := strings.ToUpper(presenceUUID)
					if change == "swap back" {
						next = presenceUUID
					}
					if _, err := f.mr.SAdd(set, next); err != nil {
						t.Fatal(err)
					}
				case "forget":
					if err := f.mr.Set(memoryTombstoneKey("t1", presenceUUID), "hidden"); err != nil {
						t.Fatal(err)
					}
				case "archive":
					f.mr.HSet(memoryVaultKey("t1", presenceUUID), "text", "hidden")
				case "stale conflict":
					f.mr.Del(vecKey("t1", presenceUUID))
					return presenceReply(fmt.Sprintf(`{"status":"ok","result":[{"id":%q,"payload":{"source_id":"other"}}]}`, presenceUUID))
				case "source":
					f.mr.HSet(vecKey("t1", presenceUUID), "embedding", "[0,1]")
				case "worker ack":
					// Even an identical acknowledgement writes the watched hash.
					f.mr.HSet(vecKey("t1", presenceUUID), "indexed_revision", "old")
				case "suspend":
					if _, err := f.s.db.Exec(`UPDATE tenants SET status='suspended' WHERE id='t1'`); err != nil {
						t.Fatal(err)
					}
				case "cancel":
					cancel()
				}
				return presenceReply(emptyPoints)
			}
			got := f.check(t, f.request().WithContext(ctx), code, "unknown")
			if len(presenceSlots) != 0 {
				t.Fatal("failed observation leaked a diagnostic slot")
			}
			if len(f.probes) != 1 || (code == 409 && got["error"] != "snapshot_changed") {
				t.Fatalf("stale result or retry %v", got)
			}
		})
	}
}

func TestIndexPresenceLimitDoesNotGateOrdinaryIndexing(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	for i := 0; i <= maxPresenceMembers; i++ {
		if err := f.s.rdb.SAdd(ctx, vecSetKey("t1"), fmt.Sprintf("prior-%d", i)).Err(); err != nil {
			t.Fatal(err)
		}
	}
	// Exercise the existing store and worker beyond the diagnostic limit.
	f.store(t, "ordinary", "synthetic", "reader", nil, 1)
	if err := storeVec(ctx, f.s.rdb, "t1", storedVector{ID: "queued", Embedding: []float32{0, 1}}); err != nil {
		t.Fatal(err)
	}
	if err := drainSemanticIndex(ctx, f.s.rdb, defaultQdrantClient); err != nil {
		t.Fatal(err)
	}
	if n, err := f.s.rdb.ZCard(ctx, semanticPendingKey).Result(); err != nil || n != 0 {
		t.Fatalf("worker backlog %d %v", n, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range []string{"ordinary", "queued"} {
		wire := id
		ensureUUID(&wire)
		if f.points[wire].Payload["source_id"] != id {
			t.Fatalf("ordinary indexing lost %q", id)
		}
	}
}

func TestIndexPresenceEmptyHTTP2GET(t *testing.T) {
	f := newPresenceFixture(t)
	f.seed(t, "t1", "note")
	server := httptest.NewUnstartedServer(f.mux)
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	req, err := http.NewRequest(http.MethodGet, server.URL+presencePath, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header = f.request().Header
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.ProtoMajor != 2 || resp.StatusCode != http.StatusOK {
		t.Fatalf("empty GET returned %s %d", resp.Proto, resp.StatusCode)
	}
}
