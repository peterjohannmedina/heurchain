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

// corpusPageHook runs around each pipeline that reads a tenant's records. page
// counts from 1.
type corpusPageHook struct {
	prefix        string
	pages, widest int
	loose         int // pages not read in one transaction
	before        func(page int) error
	after         func(page int)
}

func (h *corpusPageHook) DialHook(next redis.DialHook) redis.DialHook          { return next }
func (h *corpusPageHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook { return next }
func (h *corpusPageHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		records := map[string]bool{}
		for _, cmd := range cmds {
			if len(cmd.Args()) < 2 {
				continue // MULTI, EXEC
			}
			if key, _ := cmd.Args()[1].(string); strings.HasPrefix(key, h.prefix) {
				records[key] = true
			}
		}
		if len(records) == 0 {
			return next(ctx, cmds)
		}
		h.pages++
		if cmds[0].Name() != "multi" {
			h.loose++
		}
		h.widest = max(h.widest, len(records))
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

func hookCorpusPages(rdb *redis.Client, tenant string, hook corpusPageHook) *corpusPageHook {
	hook.prefix = vecKey(tenant, "")
	rdb.AddHook(&hook)
	return &hook
}

// seedListingCorpus writes n records, d-0000 the oldest, alternating between
// two agents, each with the bulky fields a listing must not read.
func seedListingCorpus(t *testing.T, rdb *redis.Client, tenant string, n int) {
	t.Helper()
	ctx := context.Background()
	pipe := rdb.Pipeline()
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("d-%04d", i)
		pipe.HSet(ctx, vecKey(tenant, id), "embedding", "[1,0]", "text", "body "+id,
			"metadata", `{"n":"`+id+`"}`, "tags", `["fact"]`, "agent_id", fmt.Sprintf("agent-%d", i%2),
			"created_at", time.Date(2026, 1, 1, 0, i, 0, 0, time.UTC).Format(time.RFC3339))
		pipe.SAdd(ctx, vecSetKey(tenant), id)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		t.Fatal(err)
	}
}

func listingJSON(t *testing.T, value interface{}) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestCorpusListingsReadInBatches(t *testing.T) {
	const batch = 256
	for _, n := range []int{1, batch - 1, batch, batch + 1, 2*batch + 1} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			ctx := context.Background()
			rdb := newTestRedis(t)
			seedListingCorpus(t, rdb, "t1", n)
			seedListingCorpus(t, rdb, "t2", 3)
			recorder := &commandRecorder{}
			rdb.AddHook(recorder)
			hook := hookCorpusPages(rdb, "t1", corpusPageHook{})

			m, err := buildManifest(ctx, rdb, "t1")
			if err != nil {
				t.Fatal(err)
			}
			if hook.widest > batch || hook.pages != (n+batch-1)/batch {
				t.Errorf("read %d records in %d pages, widest %d", n, hook.pages, hook.widest)
			}
			// Otherwise a record stored again between two reads of the batch
			// could be listed without its fields.
			if hook.loose != 0 {
				t.Errorf("%d pages were not read in one transaction", hook.loose)
			}
			hgetall, fields := recorder.vecHashReads("t1")
			if hgetall != 0 || fields["embedding"]+fields["text"]+fields["metadata"] != 0 {
				t.Errorf("manifest read whole records: %d HGETALL, fields %v", hgetall, fields)
			}
			if m["total"] != n || listingJSON(t, m["tags"]) != fmt.Sprintf(`[{"tag":"fact","count":%d}]`, n) {
				t.Errorf("total %v tags %v, want %d", m["total"], m["tags"], n)
			}
			agents := 0
			for _, a := range m["agents"].([]manifestAgentCount) {
				agents += a.Count
			}
			if agents != n {
				t.Errorf("agent counts add up to %d, want %d", agents, n)
			}
			var got, want []string
			for _, r := range m["recent"].([]manifestRecentItem) {
				got = append(got, r.ID)
			}
			for i := n - 1; i >= 0 && len(want) < manifestRecentLimit; i-- {
				want = append(want, fmt.Sprintf("d-%04d", i))
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("recent = %v, want %v", got, want)
			}

			hook.pages, hook.widest = 0, 0
			recorder.cmds = nil
			items, err := recentAgentMemories(ctx, rdb, "t1", "agent-0", 4)
			if err != nil {
				t.Fatal(err)
			}
			hgetall, fields = recorder.vecHashReads("t1")
			if hook.widest > batch || hgetall != 0 || fields["embedding"] != 0 {
				t.Errorf("agent listing: widest page %d, %d HGETALL, fields %v", hook.widest, hgetall, fields)
			}
			if fields["text"] != len(items) || fields["metadata"] != len(items) {
				t.Errorf("agent listing read %d bodies for %d items", fields["text"], len(items))
			}
			newest := (n - 1) / 2 * 2
			for i, item := range items {
				id := fmt.Sprintf("d-%04d", newest-2*i)
				if item.ID != id || item.Text != "body "+id || item.Metadata["n"] != id {
					t.Errorf("item %d = %+v, want %s", i, item, id)
				}
			}
			if want := min(4, (n+1)/2); len(items) != want {
				t.Errorf("%d items, want %d", len(items), want)
			}
		})
	}
}

// One corpus with every kind of member the listings treat specially.
func TestCorpusListingsKeepRecordRules(t *testing.T) {
	ctx := context.Background()
	rdb := newTestRedis(t)
	seedListingCorpus(t, rdb, "t1", 300)
	hset := func(tenant, id string, fields ...interface{}) {
		t.Helper()
		if err := rdb.HSet(ctx, vecKey(tenant, id), fields...).Err(); err != nil {
			t.Fatal(err)
		}
		rdb.SAdd(ctx, vecSetKey(tenant), id)
	}
	rdb.SAdd(ctx, vecSetKey("t1"), "dangling")
	hset("t1", "forgotten", "agent_id", "solo", "created_at", "2027-01-01T00:00:00Z", "tags", `["gone"]`)
	rdb.Set(ctx, memoryTombstoneKey("t1", "forgotten"), "1", 0)
	hset("t2", "foreign", "agent_id", "solo", "created_at", "2027-01-01T00:00:00Z", "tags", `["foreign"]`)
	hset("t1", "tie-b", "agent_id", "solo", "created_at", "2026-06-01T00:00:00Z", "text", "b", "metadata", "broken")
	hset("t1", "tie-a", "agent_id", "solo", "created_at", "2026-06-01T02:00:00+02:00", "text", "a", "tags", `["x"]`, "metadata", `{"k":1}`)
	hset("t1", "legacy-seconds", "agent_id", "solo", "created_at", "1780272001", "text", "s")
	hset("t1", "unknown-b", "agent_id", "solo", "created_at_state", "unknown")
	hset("t1", "unknown-a", "agent_id", "solo", "created_at", "", "created_at_state", "unknown")
	hset("t1", "bare", "text", "none of the listed fields", "embedding", "[1,0]")

	m, err := buildManifest(ctx, rdb, "t1")
	if err != nil {
		t.Fatal(err)
	}
	// The 300 seeded, the dangling ID and six more records count; the forgotten
	// one does not.
	if m["total"] != 307 || m["unknown_created_at"] != 2 {
		t.Errorf("total %v unknown %v", m["total"], m["unknown_created_at"])
	}
	if got := listingJSON(t, m["tags"]); got != `[{"tag":"fact","count":300},{"tag":"x","count":1}]` {
		t.Errorf("tags = %s", got)
	}
	if got := listingJSON(t, m["agents"]); got != `[{"agent_id":"agent-0","count":150},{"agent_id":"agent-1","count":150},{"agent_id":"solo","count":5}]` {
		t.Errorf("agents = %s", got)
	}
	recent := listingJSON(t, m["recent"])
	if want := `[{"id":"legacy-seconds","agent_id":"solo","created_at":"2026-06-01T00:00:01Z"},` +
		`{"id":"tie-a","agent_id":"solo","tags":["x"],"created_at":"2026-06-01T00:00:00Z"},` +
		`{"id":"tie-b","agent_id":"solo","created_at":"2026-06-01T00:00:00Z"},{"id":"d-0299",`; !strings.HasPrefix(recent, want) {
		t.Errorf("recent = %s\nwant prefix %s", recent, want)
	}

	items, err := recentAgentMemories(ctx, rdb, "t1", "solo", 10)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := listingJSON(t, items), `[{"id":"legacy-seconds","text":"s","created_at":"2026-06-01T00:00:01Z"},`+
		`{"id":"tie-a","text":"a","tags":["x"],"metadata":{"k":1},"created_at":"2026-06-01T00:00:00Z"},`+
		`{"id":"tie-b","text":"b","created_at":"2026-06-01T00:00:00Z"},`+
		`{"id":"unknown-a","text":"","created_at_state":"unknown"},{"id":"unknown-b","text":"","created_at_state":"unknown"}]`; got != want {
		t.Errorf("items = %s\nwant %s", got, want)
	}

	// Undated and field-less records are listed once nothing dated is left.
	hset("t3", "bare", "text", "none of the listed fields")
	hset("t3", "unknown", "created_at_state", "unknown")
	if m, err = buildManifest(ctx, rdb, "t3"); err != nil {
		t.Fatal(err)
	}
	if got := listingJSON(t, m["recent"]); got != `[{"id":"bare"},{"id":"unknown","created_at_state":"unknown"}]` {
		t.Errorf("undated recent = %s", got)
	}

	// A key of the wrong type fails the listing, whichever batch it is in.
	rdb.Set(ctx, vecKey("t1", "wrong-type"), "not a hash", 0)
	rdb.SAdd(ctx, vecSetKey("t1"), "wrong-type")
	if _, err := buildManifest(ctx, rdb, "t1"); err == nil {
		t.Error("manifest ignored a wrong-type key")
	}
	if _, err := recentAgentMemories(ctx, rdb, "t1", "solo", 10); err == nil {
		t.Error("agent listing ignored a wrong-type key")
	}

	// Nothing listable still encodes as empty arrays.
	rdb.SAdd(ctx, vecSetKey("t4"), "dangling")
	for _, tenant := range []string{"t4", "empty"} {
		if m, err = buildManifest(ctx, rdb, tenant); err != nil {
			t.Fatal(err)
		}
		if got := listingJSON(t, []interface{}{m["tags"], m["agents"], m["recent"]}); got != `[[],[],[]]` {
			t.Errorf("%s lists = %s", tenant, got)
		}
		if items, err = recentAgentMemories(ctx, rdb, tenant, "solo", 10); err != nil || listingJSON(t, items) != `[]` {
			t.Errorf("%s items = %v, %v", tenant, items, err)
		}
	}
}

// Records can change between being ranked and having their bodies read.
func TestRecentAgentMemoriesSurviveChangesBeforeBodiesAreRead(t *testing.T) {
	ctx := context.Background()
	rdb := newTestRedis(t)
	seedListingCorpus(t, rdb, "t1", 20)
	other := redis.NewClient(&redis.Options{Addr: rdb.Options().Addr})
	t.Cleanup(func() { _ = other.Close() })
	hookCorpusPages(rdb, "t1", corpusPageHook{after: func(page int) {
		if page != 1 {
			return
		}
		if _, _, err := forgetMemory(ctx, other, "t1", "d-0018", 1); err != nil {
			t.Error(err)
		}
		other.HSet(ctx, vecKey("t1", "d-0016"), "agent_id", "agent-1")
		other.HSet(ctx, vecKey("t1", "d-0014"), "text", "corrected", "tags", `["corrected"]`)
	}})
	items, err := recentAgentMemories(ctx, rdb, "t1", "agent-0", 3)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, item := range items {
		got = append(got, item.ID+":"+item.Text+":"+strings.Join(item.Tags, ","))
	}
	want := []string{"d-0014:corrected:corrected", "d-0012:body d-0012:fact", "d-0010:body d-0010:fact"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("items = %v, want %v", got, want)
	}
}

// More forgets than the runners-up kept in reserve still leave a full list.
func TestRecentAgentMemoriesRanksAgainAfterManyForgets(t *testing.T) {
	ctx := context.Background()
	rdb := newTestRedis(t)
	seedListingCorpus(t, rdb, "t1", 1000)
	other := redis.NewClient(&redis.Options{Addr: rdb.Options().Addr})
	t.Cleanup(func() { _ = other.Close() })
	hookCorpusPages(rdb, "t1", corpusPageHook{after: func(page int) {
		if page != 4 {
			return
		}
		for i := 998; i > 998-2*270; i -= 2 {
			if _, _, err := forgetMemory(ctx, other, "t1", fmt.Sprintf("d-%04d", i), 1); err != nil {
				t.Error(err)
			}
		}
	}})
	items, err := recentAgentMemories(ctx, rdb, "t1", "agent-0", 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 || items[0].ID != "d-0458" || items[1].ID != "d-0456" || items[2].ID != "d-0454" {
		t.Fatalf("items = %+v", items)
	}
}

func TestCorpusListingsStopWhenCanceled(t *testing.T) {
	rdb := newTestRedis(t)
	seedListingCorpus(t, rdb, "t1", 1000)
	var cancel context.CancelFunc
	hook := hookCorpusPages(rdb, "t1", corpusPageHook{after: func(int) { cancel() }})
	for name, list := range map[string]func(context.Context) error{
		"manifest": func(ctx context.Context) error { _, err := buildManifest(ctx, rdb, "t1"); return err },
		"agent": func(ctx context.Context) error {
			_, err := recentAgentMemories(ctx, rdb, "t1", "agent-0", 5)
			return err
		},
	} {
		var ctx context.Context
		ctx, cancel = context.WithCancel(context.Background())
		hook.pages = 0
		if err := list(ctx); !errors.Is(err, context.Canceled) || hook.pages != 1 {
			t.Errorf("%s: err %v after %d pages, want canceled after 1", name, err, hook.pages)
		}
		cancel()
	}
}

// A failure part way through is an error, never a shorter listing.
func TestCorpusListingsFailWholeOnRedisErrorMidScan(t *testing.T) {
	f := newRecallFixture(t)
	seedListingCorpus(t, f.s.rdb, "t1", 600)
	hook := hookCorpusPages(f.s.rdb, "t1", corpusPageHook{before: func(page int) error {
		if page == 2 {
			return errors.New("connection reset")
		}
		return nil
	}})
	for _, tc := range []struct {
		path, body string
		handler    http.HandlerFunc
	}{
		{"/memory/manifest", "manifest failed", f.s.handleMemoryManifest},
		{"/agent/agent-0", "agent memories failed", f.s.handleAgentRecall},
	} {
		hook.pages = 0
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		req.Header.Set("X-HeurChain-API-Key", "test-key")
		req.Header.Set("X-HeurChain-Tenant", "t1")
		rec := httptest.NewRecorder()
		tc.handler(rec, req)
		if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), tc.body) {
			t.Errorf("%s = %d %s", tc.path, rec.Code, rec.Body.String())
		}
	}
}

// addSecondTenant gives t2 its own key, other-key, next to the fixture's t1.
func addSecondTenant(t *testing.T, s *Server) {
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

// churnTenant stores and forgets the best-ranked memories of a tenant, and
// deletes and stores one ID again, until stop closes. gone receives each ID
// once its forget is confirmed.
func churnTenant(t *testing.T, rdb *redis.Client, tenant string, stop <-chan struct{}, gone *sync.Map) {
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

// Listings of two tenants run while both are written to. Every reply holds only
// its own tenant's memories, complete, and none forgotten before it was asked.
func TestCorpusListingsUnderConcurrentWrites(t *testing.T) {
	f := newRecallFixture(t)
	addSecondTenant(t, f.s)
	keys := map[string]string{"t1": "test-key", "t2": "other-key"}
	const stable = 300
	pipe := f.s.rdb.Pipeline()
	for tenant := range keys {
		for i := 0; i < stable; i++ {
			id := fmt.Sprintf("d-%04d", i)
			pipe.HSet(context.Background(), vecKey(tenant, id), "embedding", "[1,0]", "text", tenant+" "+id, "agent_id", "shared",
				"tags", `["`+tenant+`"]`, "metadata", `{"owner":"`+tenant+`"}`, "created_at", "2026-01-01T00:00:00Z")
			pipe.SAdd(context.Background(), vecSetKey(tenant), id)
		}
	}
	if _, err := pipe.Exec(context.Background()); err != nil {
		t.Fatal(err)
	}

	var gone sync.Map
	stop := make(chan struct{})
	var writers, readers sync.WaitGroup
	for tenant := range keys {
		writers.Add(1)
		go func() {
			defer writers.Done()
			churnTenant(t, f.s.rdb, tenant, stop, &gone)
		}()
	}
	get := func(tenant, path string, handler http.HandlerFunc, out interface{}) bool {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-HeurChain-API-Key", keys[tenant])
		req.Header.Set("X-HeurChain-Tenant", tenant)
		rec := httptest.NewRecorder()
		handler(rec, req)
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), out) != nil {
			t.Errorf("%s %s = %d %.200s", tenant, path, rec.Code, rec.Body.String())
			return false
		}
		return true
	}
	for tenant := range keys {
		for r := 0; r < 3; r++ {
			readers.Add(1)
			go func() {
				defer readers.Done()
				for n := 0; n < 15; n++ {
					before := map[string]bool{}
					gone.Range(func(k, _ interface{}) bool { before[k.(string)] = true; return true })
					var m struct {
						Total  int
						Tags   []manifestTagCount
						Recent []manifestRecentItem
					}
					if !get(tenant, "/memory/manifest", f.s.handleMemoryManifest, &m) {
						return
					}
					if m.Total < stable || m.Total > stable+2 || len(m.Tags) != 1 || m.Tags[0].Tag != tenant || len(m.Recent) != manifestRecentLimit {
						t.Errorf("%s manifest total %d tags %v recent %d", tenant, m.Total, m.Tags, len(m.Recent))
					}
					for _, item := range m.Recent {
						if item.AgentID != "shared" || item.CreatedAt == "" || len(item.Tags) != 1 || item.Tags[0] != tenant || before[tenant+" "+item.ID] {
							t.Errorf("%s manifest lists %+v", tenant, item)
						}
					}
					var a struct{ Items []agentMemoryItem }
					if !get(tenant, "/agent/shared?limit=5", f.s.handleAgentRecall, &a) {
						return
					}
					if len(a.Items) != 5 {
						t.Errorf("%s agent listing has %d items", tenant, len(a.Items))
					}
					for _, item := range a.Items {
						if item.Text != tenant+" "+item.ID || item.Metadata["owner"] != tenant || before[item.Text] {
							t.Errorf("%s agent listing has %+v", tenant, item)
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
