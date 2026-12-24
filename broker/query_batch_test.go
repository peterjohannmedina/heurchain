package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// queryPageHook runs around each pipeline that scores a tenant's records, where
// page counts from 1, and once before the first that reads their text.
type queryPageHook struct {
	prefix                  string
	pages, widest           int
	bodyPages, widestBodies int
	before                  func(page int) error
	after                   func(page int)
	beforeBodies            func()
}

func (h *queryPageHook) DialHook(next redis.DialHook) redis.DialHook          { return next }
func (h *queryPageHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook { return next }
func (h *queryPageHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		records, bodies := 0, false
		for _, cmd := range cmds {
			if key, _ := cmd.Args()[1].(string); strings.HasPrefix(cmd.Name(), "h") && strings.HasPrefix(key, h.prefix) {
				records++
				for _, arg := range cmd.Args()[2:] {
					bodies = bodies || arg == "text"
				}
			}
		}
		if bodies {
			h.bodyPages++
			h.widestBodies = max(h.widestBodies, records)
			if h.beforeBodies != nil && h.bodyPages == 1 {
				h.beforeBodies()
			}
		}
		if records == 0 || bodies {
			return next(ctx, cmds)
		}
		h.pages++
		h.widest = max(h.widest, records)
		if h.before != nil {
			if err := h.before(h.pages); err != nil {
				return err
			}
		}
		err := next(ctx, cmds)
		if h.after != nil {
			h.after(h.pages)
		}
		return err
	}
}

func hookQueryPages(rdb *redis.Client, tenant string, hook queryPageHook) *queryPageHook {
	hook.prefix = vecKey(tenant, "")
	rdb.AddHook(&hook)
	return &hook
}

// seedQueryCorpus writes n records whose cosine against [1,0] falls as the
// index grows, so q-0000 is the best match.
func seedQueryCorpus(t *testing.T, rdb *redis.Client, tenant string, n int) {
	t.Helper()
	ctx := context.Background()
	pipe := rdb.Pipeline()
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("q-%04d", i)
		pipe.HSet(ctx, vecKey(tenant, id), "embedding", fmt.Sprintf("[1,%g]", float64(i)/100), "text", "body "+id,
			"metadata", `{"n":"`+id+`","set":"s"}`, "tags", fmt.Sprintf(`["mod-%d","all"]`, i%3), "agent_id", fmt.Sprintf("agent-%d", i%2),
			"created_at", "2026-01-01T00:00:00Z", "access_count", 1)
		pipe.SAdd(ctx, vecSetKey(tenant), id)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		t.Fatal(err)
	}
}

func queryIDs(results []searchResult) []string {
	ids := []string{}
	for _, r := range results {
		ids = append(ids, r.ID)
	}
	return ids
}

func TestQueryScanReadsInBatches(t *testing.T) {
	const batch = 256
	for _, n := range []int{1, batch - 1, batch, batch + 1, 2*batch + 1} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			ctx := context.Background()
			rdb := newTestRedis(t)
			seedQueryCorpus(t, rdb, "t1", n)
			seedQueryCorpus(t, rdb, "t2", 3)
			// The best match sits in the last batch, the runner-up in the first.
			last := fmt.Sprintf("q-%04d", n-1)
			rdb.HSet(ctx, vecKey("t1", last), "embedding", "[2,0]")
			rdb.HSet(ctx, vecKey("t1", "q-0000"), "embedding", "[1,0.001]")
			hook := hookQueryPages(rdb, "t1", queryPageHook{})

			top, err := searchVecs(ctx, rdb, "t1", "", nil, []float32{1, 0}, 3, 0, false)
			if err != nil {
				t.Fatal(err)
			}
			if hook.widest > batch || hook.pages != (n+batch-1)/batch {
				t.Errorf("read %d records in %d pages, widest %d", n, hook.pages, hook.widest)
			}
			if want := []string{last, "q-0000", "q-0001"}; n > 1 && !reflect.DeepEqual(queryIDs(top), want) {
				t.Errorf("top = %v, want %v", queryIDs(top), want)
			}
			if n > 1 && (top[1].Text != "body q-0000" || string(top[1].Metadata) != `{"n":"q-0000","set":"s"}` || top[1].AgentID != "agent-0" || top[1].Tags[0] != "mod-0") {
				t.Errorf("result fields = %+v", top[1])
			}
			// Only the returned records count as retrieved.
			for id, want := range map[string]string{"q-0000": "2", fmt.Sprintf("q-%04d", n/2): "1"} {
				if n > 6 && rdb.HGet(ctx, vecKey("t1", id), "access_count").Val() != want {
					t.Errorf("%s access_count != %s", id, want)
				}
			}

			all, err := searchVecs(ctx, rdb, "t1", "", nil, []float32{1, 0}, 0, -1, false)
			if err != nil || len(all) != n {
				t.Fatalf("top_k 0 returned %d of %d: %v", len(all), n, err)
			}
			for i := 1; i < len(all); i++ {
				if all[i-1].Score < all[i].Score {
					t.Fatalf("unordered at %d", i)
				}
			}
			if n > 1 && !reflect.DeepEqual(queryIDs(all[:3]), queryIDs(top)) {
				t.Errorf("top-K %v is not the head of the full ranking %v", queryIDs(top), queryIDs(all[:3]))
			}
		})
	}
}

func TestQueryScanReadsBodiesOnlyForWinners(t *testing.T) {
	ctx := context.Background()
	rdb := newTestRedis(t)
	seedQueryCorpus(t, rdb, "t1", 600)
	recorder := &commandRecorder{}
	rdb.AddHook(recorder)
	hook := hookQueryPages(rdb, "t1", queryPageHook{})
	for _, topK := range []int{3, 40} {
		recorder.cmds = nil
		got, err := searchVecs(ctx, rdb, "t1", "", []string{"all"}, []float32{1, 0}, topK, 0, true)
		if err != nil || len(got) != topK {
			t.Fatalf("%d results: %v", len(got), err)
		}
		hgetall, fields := recorder.vecHashReads("t1")
		if hgetall != 0 || fields["text"] != topK || fields["metadata"] != topK {
			t.Errorf("top %d: %d HGETALL, fields %v", topK, hgetall, fields)
		}
	}
	if hook.widestBodies > 16 {
		t.Errorf("read %d bodies at once", hook.widestBodies)
	}

	// A metadata filter has to read metadata, a few records at a time.
	hook.widest = 0
	recorder.cmds = nil
	filtered := context.WithValue(ctx, memoryFilterContextKey{}, &memoryFilters{Metadata: map[string]interface{}{"set": "s"}})
	if got, err := searchVecs(filtered, rdb, "t1", "", nil, []float32{1, 0}, 3, 0, false); err != nil || len(got) != 3 {
		t.Fatalf("%d results: %v", len(got), err)
	}
	if _, fields := recorder.vecHashReads("t1"); hook.widest > 16 || fields["text"] != 3 {
		t.Errorf("metadata filter read %d records at once, fields %v", hook.widest, fields)
	}
}

// A record can change after it is scored and before its text is read.
func TestQueryScanChecksWinnersAgain(t *testing.T) {
	filters := &memoryFilters{Metadata: map[string]interface{}{"set": "s"}}
	set := func(fields ...interface{}) func(*redis.Client) error {
		return func(rdb *redis.Client) error {
			return rdb.HSet(context.Background(), vecKey("t1", "q-0001"), fields...).Err()
		}
	}
	for _, tc := range []struct {
		name    string
		change  func(*redis.Client) error
		agent   string
		cross   bool
		filters *memoryFilters
		want    string
	}{
		{name: "forgotten", want: "q-0000,q-0002,q-0003", change: func(rdb *redis.Client) error {
			_, _, err := forgetMemory(context.Background(), rdb, "t1", "q-0001", 1)
			return err
		}},
		{name: "moved to the vault", want: "q-0000,q-0002,q-0003", change: func(rdb *redis.Client) error {
			return rdb.Rename(context.Background(), vecKey("t1", "q-0001"), memoryVaultKey("t1", "q-0001")).Err()
		}},
		{name: "scores far lower", want: "q-0000,q-0002,q-0003", change: set("embedding", "[0,1]")},
		{name: "scores one place lower", want: "q-0000,q-0002,q-0001", change: set("embedding", "[1,0.025]")},
		{name: "scores highest", want: "q-0001,q-0000,q-0002", change: set("embedding", "[1,0]")},
		{name: "embedding unreadable", want: "q-0000,q-0002,q-0003", change: set("embedding", "[1,")},
		{name: "now private", agent: "peer", cross: true, want: "q-0000,q-0002,q-0003", change: set("agent_id", "loner")},
		{name: "other author", agent: "agent-1", want: "q-0003,q-0005,q-0007", change: set("agent_id", "agent-0")},
		{name: "tag removed", want: "q-0000,q-0002,q-0003", change: set("tags", `["other"]`)},
		{name: "metadata no longer matches", filters: filters, want: "q-0000,q-0002,q-0003", change: set("metadata", `{"set":"x"}`)},
		{name: "corrected", want: "q-0000,q-0001,q-0002", change: set("text", "corrected", "metadata", `{"set":"s","v":2}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.WithValue(context.Background(), memoryFilterContextKey{}, tc.filters)
			rdb := newTestRedis(t)
			seedQueryCorpus(t, rdb, "t1", 600)
			rdb.HSet(ctx, vecKey("t1", "q-0000"), "embedding", "[1,0.001]")
			rdb.SAdd(ctx, isolatedAgentsKey("t1"), "loner")
			other := redis.NewClient(&redis.Options{Addr: rdb.Options().Addr})
			t.Cleanup(func() { _ = other.Close() })
			hookQueryPages(rdb, "t1", queryPageHook{beforeBodies: func() {
				if err := tc.change(other); err != nil {
					t.Error(err)
				}
			}})
			got, err := searchVecs(ctx, rdb, "t1", tc.agent, []string{"all"}, []float32{1, 0}, 3, 0.1, tc.cross)
			if err != nil {
				t.Fatal(err)
			}
			if ids := strings.Join(queryIDs(got), ","); ids != tc.want {
				t.Fatalf("results %s, want %s", ids, tc.want)
			}
			for i, r := range got {
				want := "body " + r.ID
				if tc.name == "corrected" && r.ID == "q-0001" {
					want = "corrected"
					if string(r.Metadata) != `{"set":"s","v":2}` {
						t.Errorf("corrected record has old metadata %s", r.Metadata)
					}
				}
				if r.Text != want || (i > 0 && r.Score > got[i-1].Score) {
					t.Errorf("result %d = %+v", i, r)
				}
				if n := other.HGet(ctx, vecKey("t1", r.ID), "access_count").Val(); n != "2" {
					t.Errorf("%s access_count = %s", r.ID, n)
				}
			}
		})
	}
}

// More forgets than the runners-up kept in reserve still leave a full result.
func TestQueryScanRunsAgainAfterManyForgets(t *testing.T) {
	ctx := context.Background()
	rdb := newTestRedis(t)
	seedQueryCorpus(t, rdb, "t1", 600)
	other := redis.NewClient(&redis.Options{Addr: rdb.Options().Addr})
	t.Cleanup(func() { _ = other.Close() })
	hookQueryPages(rdb, "t1", queryPageHook{beforeBodies: func() {
		for i := 0; i < 300; i++ {
			if _, _, err := forgetMemory(ctx, other, "t1", fmt.Sprintf("q-%04d", i), 1); err != nil {
				t.Error(err)
			}
		}
	}})
	got, err := searchVecs(ctx, rdb, "t1", "", nil, []float32{1, 0}, 3, 0, false)
	if err != nil || strings.Join(queryIDs(got), ",") != "q-0300,q-0301,q-0302" {
		t.Fatalf("results %v, %v", queryIDs(got), err)
	}
}

// Winners that now score below matches the scan left out must not fill the
// result, even when enough of them remain to reach top_k.
func TestQueryScanDropsWinnersBelowTheCut(t *testing.T) {
	ctx := context.Background()
	rdb := newTestRedis(t)
	seedQueryCorpus(t, rdb, "t1", 600)
	other := redis.NewClient(&redis.Options{Addr: rdb.Options().Addr})
	t.Cleanup(func() { _ = other.Close() })
	hookQueryPages(rdb, "t1", queryPageHook{beforeBodies: func() {
		for i := 0; i < 300; i++ {
			if err := other.HSet(ctx, vecKey("t1", fmt.Sprintf("q-%04d", i)), "embedding", "[0,1]").Err(); err != nil {
				t.Error(err)
			}
		}
	}})
	got, err := searchVecs(ctx, rdb, "t1", "", nil, []float32{1, 0}, 3, -1, false)
	if err != nil || strings.Join(queryIDs(got), ",") != "q-0300,q-0301,q-0302" {
		t.Fatalf("results %v, %v", queryIDs(got), err)
	}
}

func TestQueryScanKeepsRecordRulesAcrossBatches(t *testing.T) {
	ctx := context.Background()
	rdb := newTestRedis(t)
	seedQueryCorpus(t, rdb, "t1", 600)
	put := func(tenant, id string, fields ...interface{}) {
		t.Helper()
		if err := rdb.HSet(ctx, vecKey(tenant, id), append([]interface{}{"embedding", "[1,0]"}, fields...)...).Err(); err != nil {
			t.Fatal(err)
		}
		rdb.SAdd(ctx, vecSetKey(tenant), id)
	}
	rdb.SAdd(ctx, vecSetKey("t1"), "dangling")
	put("t1", "z-forgotten", "agent_id", "solo")
	rdb.Set(ctx, memoryTombstoneKey("t1", "z-forgotten"), "1", 0)
	put("t2", "foreign", "agent_id", "solo")
	put("t1", "z-broken", "agent_id", "solo", "embedding", "[1,")
	put("t1", "z-tie-b", "agent_id", "solo", "tags", `["rare"]`, "metadata", "broken")
	put("t1", "z-tie-a", "agent_id", "solo", "tags", `["rare"]`)
	put("t1", "z-low", "agent_id", "solo", "tags", `["rare"]`, "embedding", "[0,1]")
	put("t1", "z-legacy")

	query := func(agent string, tags []string, topK int, threshold float32, cross bool) string {
		t.Helper()
		got, err := searchVecs(ctx, rdb, "t1", agent, tags, []float32{1, 0}, topK, threshold, cross)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(queryIDs(got), ",")
	}
	if got := query("solo", nil, 10, 0, false); got != "z-tie-a,z-tie-b,z-low" {
		t.Errorf("agent = %s", got)
	}
	if got := query("solo", nil, 10, 0.5, false); got != "z-tie-a,z-tie-b" {
		t.Errorf("threshold = %s", got)
	}
	if got := query("", []string{"rare"}, 1, 0, false); got != "z-tie-a" {
		t.Errorf("tie at the cut = %s", got)
	}
	if got := query("", nil, 4, 0, false); got != "q-0000,z-legacy,z-tie-a,z-tie-b" {
		t.Errorf("unfiltered = %s", got)
	}
	// Cooperative visibility: a peer's isolated corpus stays hidden, unless shared.
	rdb.SAdd(ctx, isolatedAgentsKey("t1"), "solo", "agent-0", "agent-1")
	rdb.HSet(ctx, vecKey("t1", "z-tie-b"), "visibility", "tenant")
	if got := query("peer", nil, 10, 0, true); got != "z-legacy,z-tie-b" {
		t.Errorf("cooperative = %s", got)
	}
	filtered := context.WithValue(ctx, memoryFilterContextKey{}, &memoryFilters{Metadata: map[string]interface{}{"n": "q-0599"}})
	if got, err := searchVecs(filtered, rdb, "t1", "", nil, []float32{1, 0}, 5, 0, false); err != nil || strings.Join(queryIDs(got), ",") != "q-0599" {
		t.Errorf("structured filter = %v, %v", queryIDs(got), err)
	}
	if got, _ := searchVecs(ctx, rdb, "t1", "nobody", nil, []float32{1, 0}, 5, 0, false); got == nil || len(got) != 0 {
		t.Errorf("no match = %#v, want empty and non-nil", got)
	}
	if raw, _ := json.Marshal(queryResult(t, rdb, "z-tie-b")); string(raw) != `{"id":"z-tie-b","score":1,"agent_id":"solo","tags":["rare"],"metadata":{}}` {
		t.Errorf("encoded = %s", raw)
	}
	// A key of the wrong type fails the query, whichever batch it is in.
	rdb.Set(ctx, vecKey("t1", "wrong-type"), "not a hash", 0)
	rdb.SAdd(ctx, vecSetKey("t1"), "wrong-type")
	if _, err := searchVecs(ctx, rdb, "t1", "", nil, []float32{1, 0}, 5, 0, false); err == nil {
		t.Error("query ignored a wrong-type key")
	}
}

func queryResult(t *testing.T, rdb *redis.Client, id string) searchResult {
	t.Helper()
	all, err := searchVecs(context.Background(), rdb, "t1", "", nil, []float32{1, 0}, 0, -1, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range all {
		if r.ID == id {
			return r
		}
	}
	t.Fatalf("%s not returned", id)
	return searchResult{}
}

func TestQueryScanCapStillBoundsRecordsRead(t *testing.T) {
	SetVecScanCap(300)
	t.Cleanup(func() { SetVecScanCap(0) })
	rdb := newTestRedis(t)
	seedQueryCorpus(t, rdb, "t1", 700)
	hook := hookQueryPages(rdb, "t1", queryPageHook{})
	got, err := searchVecs(context.Background(), rdb, "t1", "", nil, []float32{1, 0}, 0, -1, false)
	if err != nil || len(got) != 300 || hook.pages != 2 {
		t.Fatalf("scored %d records in %d pages: %v", len(got), hook.pages, err)
	}
}

func TestQueryScanStopsWhenCanceled(t *testing.T) {
	rdb := newTestRedis(t)
	seedQueryCorpus(t, rdb, "t1", 1000)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hook := hookQueryPages(rdb, "t1", queryPageHook{after: func(int) { cancel() }})
	if _, err := searchVecs(ctx, rdb, "t1", "", nil, []float32{1, 0}, 5, 0, false); !errors.Is(err, context.Canceled) || hook.pages != 1 {
		t.Fatalf("err %v after %d pages, want canceled after 1", err, hook.pages)
	}
	if n := rdb.HGet(context.Background(), vecKey("t1", "q-0000"), "access_count").Val(); n != "1" {
		t.Fatalf("a canceled query changed access_count to %s", n)
	}
}

// A failure part way through is an error, never a partial ranking.
func TestQueryScanFailsWholeOnRedisErrorMidScan(t *testing.T) {
	f := newRecallFixture(t)
	seedQueryCorpus(t, f.s.rdb, "t1", 600)
	hookQueryPages(f.s.rdb, "t1", queryPageHook{before: func(page int) error {
		if page == 2 {
			return errors.New("connection reset")
		}
		return nil
	}})
	req := httptest.NewRequest(http.MethodPost, "/query", strings.NewReader(`{"embedding":[1,0]}`))
	req.Header.Set("X-HeurChain-API-Key", "test-key")
	req.Header.Set("X-HeurChain-Tenant", "t1")
	rec := httptest.NewRecorder()
	f.s.handleQuery(rec, req)
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "search failed") {
		t.Fatalf("/query = %d %s", rec.Code, rec.Body.String())
	}
}

// addSecondQueryTenant gives t2 its own key, other-key, next to the fixture's t1.
func addSecondQueryTenant(t *testing.T, s *Server) {
	t.Helper()
	for _, stmt := range []string{
		`INSERT INTO tenants (id, name, email) VALUES ('t2', 'Second fixture', 'second@example.test')`,
		`INSERT INTO api_keys (id, tenant_id, key_hash) VALUES (2, 't2', 'second-cache-hash')`,
	} {
		if _, err := s.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	auth, _ := json.Marshal(cachedAuth{KeyID: 2, TenantID: "t2"})
	if err := s.rdb.Set(context.Background(), authCacheKey("other-key"), auth, time.Hour).Err(); err != nil {
		t.Fatal(err)
	}
}

// churnQueryTenant stores and forgets the best-ranked memories of a tenant, and
// deletes and stores one ID again, until stop closes. gone receives each ID
// once its forget is confirmed.
func churnQueryTenant(t *testing.T, rdb *redis.Client, tenant string, stop <-chan struct{}, gone *sync.Map) {
	ctx := context.Background()
	put := func(id string) {
		if err := storeVec(ctx, rdb, tenant, storedVector{ID: id, AgentID: "shared", Text: tenant + " " + id,
			Metadata: json.RawMessage(`{"owner":"` + tenant + `"}`), Tags: []string{tenant}, Embedding: []float32{1, 0}, CreatedAt: "2027-01-01T00:00:00Z"}); err != nil {
			t.Error(err)
		}
	}
	for i := 0; ; i++ {
		select {
		case <-stop:
			return
		default:
		}
		id := fmt.Sprintf("a-churn-%04d", i)
		put(id)
		put("a-flip")
		if err := rdb.Del(ctx, vecKey(tenant, "a-flip")).Err(); err != nil {
			t.Error(err)
		}
		if _, _, err := forgetMemory(ctx, rdb, tenant, id, 1); err != nil {
			t.Error(err)
			return
		}
		gone.Store(tenant+" "+id, true)
	}
}

// Queries of two tenants run while both are written to. Every reply holds only
// its own tenant's memories, each from one revision the requester may see, and
// none forgotten before it was asked.
func TestQueryScanUnderConcurrentWrites(t *testing.T) {
	f := newRecallFixture(t)
	addSecondQueryTenant(t, f.s)
	f.s.config.Features = map[string]bool{"cross_agent_visibility": true}
	ctx := context.Background()
	keys := map[string]string{"t1": "test-key", "t2": "other-key"}
	pipe := f.s.rdb.Pipeline()
	for tenant := range keys {
		pipe.SAdd(ctx, isolatedAgentsKey(tenant), "loner")
		for i := 0; i < 300; i++ {
			id := fmt.Sprintf("q-%04d", i)
			pipe.HSet(ctx, vecKey(tenant, id), "embedding", fmt.Sprintf("[1,%d]", i+1), "text", tenant+" "+id, "agent_id", "shared",
				"metadata", `{"owner":"`+tenant+`"}`, "tags", `["`+tenant+`"]`, "created_at", "2026-01-01T00:00:00Z")
			pipe.SAdd(ctx, vecSetKey(tenant), id)
		}
		pipe.SAdd(ctx, vecSetKey(tenant), "a-shifty")
	}
	if _, err := pipe.Exec(ctx); err != nil {
		t.Fatal(err)
	}

	var gone sync.Map
	stop := make(chan struct{})
	var writers, readers sync.WaitGroup
	for tenant := range keys {
		writers.Add(2)
		go func() {
			defer writers.Done()
			churnQueryTenant(t, f.s.rdb, tenant, stop, &gone)
		}()
		// An isolated agent's memory that is shared only while it says so.
		go func() {
			defer writers.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				visibility, text := "tenant", tenant+" a-shifty"
				if i%2 == 1 {
					visibility, text = "", "private"
				}
				if err := f.s.rdb.HSet(ctx, vecKey(tenant, "a-shifty"), "embedding", "[1,0]", "agent_id", "loner", "visibility", visibility,
					"text", text, "metadata", `{"owner":"`+tenant+`"}`, "tags", `["`+tenant+`"]`).Err(); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	for tenant, key := range keys {
		for r := 0; r < 3; r++ {
			readers.Add(1)
			go func() {
				defer readers.Done()
				for n := 0; n < 25; n++ {
					before := map[string]bool{}
					gone.Range(func(k, _ interface{}) bool { before[k.(string)] = true; return true })
					req := httptest.NewRequest(http.MethodPost, "/query", strings.NewReader(`{"embedding":[1,0],"agent_id":"peer","top_k":5}`))
					req.Header.Set("X-HeurChain-API-Key", key)
					req.Header.Set("X-HeurChain-Tenant", tenant)
					rec := httptest.NewRecorder()
					f.s.handleQuery(rec, req)
					var reply struct{ Results []searchResult }
					if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &reply) != nil {
						t.Errorf("%s /query = %d %.200s", tenant, rec.Code, rec.Body.String())
						return
					}
					if len(reply.Results) != 5 {
						t.Errorf("%s got %d results", tenant, len(reply.Results))
					}
					for _, r := range reply.Results {
						if r.Text != tenant+" "+r.ID || string(r.Metadata) != `{"owner":"`+tenant+`"}` || len(r.Tags) != 1 || r.Tags[0] != tenant || before[r.Text] {
							t.Errorf("%s got %+v", tenant, r)
						}
					}
				}
			}()
		}
	}
	readers.Wait()
	close(stop)
	writers.Wait()
}
