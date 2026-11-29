package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// The fence must be off unless an operator asks for it, and a typo must fail
// startup like every other key in the strict config schema.
func TestMaintenanceModeConfig(t *testing.T) {
	cfg, err := loadConfig(writeCfg(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaintenanceMode {
		t.Fatal("maintenance mode must default off")
	}

	cfg, err = loadConfig(writeCfg(t, "maintenance_mode: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.MaintenanceMode {
		t.Fatal("maintenance_mode: true was not honoured")
	}

	if _, err := loadConfig(writeCfg(t, "maintenance_mod: true\n")); err == nil {
		t.Fatal("unknown maintenance key accepted")
	}
}

func TestMaintenanceFence(t *testing.T) {
	t.Run("off passes every method", func(t *testing.T) {
		s := &Server{config: &Config{}}
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
			called := false
			h := s.maintenanceFence(func(w http.ResponseWriter, r *http.Request) {
				called = true
				w.WriteHeader(http.StatusNoContent)
			})
			w := httptest.NewRecorder()
			h(w, httptest.NewRequest(method, "/store", nil))
			if !called || w.Code != http.StatusNoContent {
				t.Fatalf("%s not passed through when off: called=%v code=%d", method, called, w.Code)
			}
		}
	})

	t.Run("on serves reads and rejects mutations", func(t *testing.T) {
		s := &Server{config: &Config{MaintenanceMode: true}}
		for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodOptions} {
			called := false
			h := s.maintenanceFence(func(w http.ResponseWriter, r *http.Request) {
				called = true
				w.WriteHeader(http.StatusNoContent)
			})
			w := httptest.NewRecorder()
			h(w, httptest.NewRequest(method, "/store", nil))
			if !called || w.Code != http.StatusNoContent {
				t.Fatalf("read method %s refused in maintenance", method)
			}
		}
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			called := false
			h := s.maintenanceFence(func(w http.ResponseWriter, r *http.Request) {
				called = true
			})
			w := httptest.NewRecorder()
			h(w, httptest.NewRequest(method, "/store", nil))
			if called {
				t.Fatalf("%s reached the handler in maintenance", method)
			}
			var body map[string]string
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if w.Code != http.StatusServiceUnavailable || body["error"] != "maintenance in progress" ||
				w.Header().Get("Retry-After") == "" || w.Header().Get("Access-Control-Allow-Origin") == "" {
				t.Fatalf("%s rejection: %d %s", method, w.Code, w.Body.String())
			}
		}
	})

	t.Run("nil config is not maintenance", func(t *testing.T) {
		if (&Server{}).maintenanceMode() {
			t.Fatal("nil config reported maintenance")
		}
	})
}

// MCP tools are dispatched in-process, so the route fence alone cannot see
// them. While the fence is up every non-read-only tool must be refused, and
// read-only tools must stay callable. With the flag off nothing changes.
func TestMCPToolsBlockedByMaintenance(t *testing.T) {
	tests := []struct {
		tool    string
		blocked bool
	}{
		{"heurchain_store", true},
		{"heurchain_memory_forget", true},
		{"heurchain_memory_update", true},
		{"heurchain_checkpoint", true},
		{"heurchain_promote", true},
		{"heurchain_session_start", true},
		{"heurchain_cache_set", true},
		{"heurchain_search", false},
		{"heurchain_query", false},
		{"heurchain_memory_get", false},
		{"heurchain_manifest", false},
	}
	on := &Server{config: &Config{MaintenanceMode: true}}
	off := &Server{config: &Config{}}
	for _, tc := range tests {
		if got := on.mcpToolBlockedByMaintenance(tc.tool); got != tc.blocked {
			t.Errorf("maintenance on: %s blocked=%v, want %v", tc.tool, got, tc.blocked)
		}
		if off.mcpToolBlockedByMaintenance(tc.tool) {
			t.Errorf("maintenance off: %s blocked", tc.tool)
		}
	}
}

// The gate must fire at the top of invokeMCPTool, before the session/client
// lookup touches a database or Redis that a minimal server does not have.
func TestInvokeMCPToolRefusesWritesDuringMaintenance(t *testing.T) {
	s := &Server{config: &Config{MaintenanceMode: true}}
	sess := mcpPrincipal{tenantID: "t1", apiKey: "key"}
	for _, tool := range []string{"heurchain_store", "heurchain_memory_forget"} {
		_, err := s.invokeMCPTool(context.Background(), sess, tool, json.RawMessage(`{"text":"x"}`))
		if err == nil || err.Error() != "maintenance in progress" {
			t.Fatalf("%s during maintenance: %v", tool, err)
		}
	}
}

func TestMaintenancePublicRoutesAllowReadsAndBlockMutations(t *testing.T) {
	s := newRecallFixture(t).s
	router := brokerRoutes(s)
	send := func(path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, newMCPFixtureRequest(path, body))
		return w
	}
	prepared := send("/memory/checkpoint", `{"id":"saved-cp","agent_id":"agent-1","summary":"A maintenance fixture"}`)
	if prepared.Code != http.StatusOK {
		t.Fatalf("checkpoint setup: %d %s", prepared.Code, prepared.Body)
	}
	s.config.MaintenanceMode = true
	resume := send("/memory/resume", `{"id":"saved-cp"}`)
	if resume.Code != http.StatusOK || !strings.Contains(resume.Body.String(), "A maintenance fixture") {
		t.Fatalf("REST resume: %d %s", resume.Code, resume.Body)
	}
	if w := send("/memory/forget", `{"id":"saved-cp"}`); w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
		t.Fatalf("REST mutation: %d %s", w.Code, w.Body)
	}

	legacyPath, events := openMCPFixtureSession(t, router)
	for _, tc := range []struct{ method, params, want string }{
		{"initialize", `{}`, "serverInfo"},
		{"tools/list", `{}`, "heurchain_resume"},
		{"tools/call", `{"name":"heurchain_resume","arguments":{"id":"saved-cp"}}`, "A maintenance fixture"},
		{"tools/call", `{"name":"heurchain_store","arguments":{"id":"maintenance-fixture","text":"synthetic memory"}}`, "maintenance in progress"},
	} {
		rpc := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, tc.method, tc.params)
		httpResult := send("/mcp/sse", rpc)
		if httpResult.Code != http.StatusOK || !strings.Contains(httpResult.Body.String(), tc.want) {
			t.Fatalf("HTTP %s: %d %s", tc.method, httpResult.Code, httpResult.Body)
		}
		if tc.method == "tools/list" && strings.Contains(httpResult.Body.String(), "heurchain_store") {
			t.Fatalf("maintenance advertised a mutating tool: %s", httpResult.Body)
		}
		legacy := send(legacyPath, rpc)
		if legacy.Code != http.StatusAccepted {
			t.Fatalf("SSE dispatch %s: %d %s", tc.method, legacy.Code, legacy.Body)
		}
		if result := readMCPFixtureEvent(t, events); !strings.Contains(result, tc.want) {
			t.Fatalf("SSE %s: %s", tc.method, result)
		}
	}
	if present := s.rdb.Exists(context.Background(), vecKey("t1", "maintenance-fixture")).Val(); present != 0 {
		t.Fatal("maintenance mutation stored a record")
	}
}

func TestMCPLegacyConcurrentReadRequestsUseCurrentRole(t *testing.T) {
	s := newRecallFixture(t).s
	router := brokerRoutes(s)
	path, events := openMCPFixtureSession(t, router)
	const requests = 8
	for _, role := range []string{"tenant", spaceReadOnlyRole} {
		if _, err := s.db.Exec(`UPDATE api_keys SET role=? WHERE id=1`, role); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 1; i <= requests; i++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				<-start
				rpc := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/list"}`, id)
				w := httptest.NewRecorder()
				router.ServeHTTP(w, newMCPFixtureRequest(path, rpc))
				if w.Code != http.StatusAccepted {
					t.Errorf("dispatch %d: %d %s", id, w.Code, w.Body)
				}
			}(i)
		}
		close(start)
		wg.Wait()
		ids := map[int]bool{}
		for i := 0; i < requests; i++ {
			body := readMCPFixtureEvent(t, events)
			var reply struct{ ID int }
			if err := json.Unmarshal([]byte(body), &reply); err != nil || reply.ID < 1 || reply.ID > requests || ids[reply.ID] {
				t.Fatalf("unexpected reply id %d: %v", reply.ID, err)
			}
			ids[reply.ID] = true
			if strings.Contains(body, "heurchain_store") != (role == "tenant") || !strings.Contains(body, "heurchain_resume") {
				t.Errorf("unexpected tools for role %s", role)
			}
		}
	}
}

func newMCPFixtureRequest(path, body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("X-HeurChain-API-Key", "test-key")
	req.Header.Set("X-HeurChain-Tenant", "t1")
	return req
}

func openMCPFixtureSession(t *testing.T, router http.Handler) (string, *bufio.Scanner) {
	t.Helper()
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/mcp/sse", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header = newMCPFixtureRequest("/mcp/sse", "").Header
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("open SSE: %d", resp.StatusCode)
	}
	events := bufio.NewScanner(resp.Body)
	return readMCPFixtureEvent(t, events), events
}

func readMCPFixtureEvent(t *testing.T, events *bufio.Scanner) string {
	t.Helper()
	for events.Scan() {
		if data, ok := strings.CutPrefix(events.Text(), "data: "); ok {
			return data
		}
	}
	t.Fatalf("no SSE data: %v", events.Err())
	return ""
}

func TestIndexOutboxDepth(t *testing.T) {
	ctx := context.Background()
	rdb := newTestRedis(t)
	now := time.Now().UnixMilli()
	if err := rdb.ZAdd(ctx, semanticPendingKey,
		redis.Z{Score: float64(now - 60_000), Member: semanticMember("t1", "due")},
		redis.Z{Score: float64(now + 3_600_000), Member: semanticMember("t1", "deferred")},
	).Err(); err != nil {
		t.Fatal(err)
	}

	stats, err := indexOutboxDepth(ctx, rdb)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Pending != 2 || stats.Due != 1 || stats.Deferred != 1 {
		t.Fatalf("unexpected outbox depth: %+v", stats)
	}
}

func TestAdminIndexOutboxHandler(t *testing.T) {
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASS", "hunter2")
	s := &Server{rdb: newTestRedis(t), config: &Config{MaintenanceMode: true}}
	ctx := context.Background()
	if err := s.rdb.ZAdd(ctx, semanticPendingKey, redis.Z{Score: 1, Member: semanticMember("t1", "doc")}).Err(); err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()
	s.handleAdminIndexOutbox(w, httptest.NewRequest(http.MethodGet, "/admin/index/outbox", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated depth read: %d", w.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/admin/index/outbox", nil)
	req.SetBasicAuth("admin", "hunter2")
	w = httptest.NewRecorder()
	s.handleAdminIndexOutbox(w, req)
	var body map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || body["pending"] != float64(1) || body["maintenance_mode"] != true {
		t.Fatalf("unexpected depth response: %d %s", w.Code, w.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/admin/index/outbox", nil)
	req.SetBasicAuth("admin", "hunter2")
	w = httptest.NewRecorder()
	s.handleAdminIndexOutbox(w, req)
	if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "GET" {
		t.Fatalf("unexpected method acceptance: %d %s", w.Code, w.Body.String())
	}
}

// A nil Qdrant client must refuse, not treat "unconfigured" as "nothing to
// drain", and it must leave the outbox intact.
func TestAdminIndexDrainFailsClosedWithoutQdrant(t *testing.T) {
	ctx := context.Background()
	rdb := newTestRedis(t)
	if err := rdb.ZAdd(ctx, semanticPendingKey, redis.Z{Score: 1, Member: semanticMember("t1", "doc")}).Err(); err != nil {
		t.Fatal(err)
	}
	old := defaultQdrantClient
	defaultQdrantClient = nil
	t.Cleanup(func() { defaultQdrantClient = old })

	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASS", "hunter2")
	s := &Server{rdb: rdb, config: &Config{MaintenanceMode: true}}
	req := httptest.NewRequest(http.MethodPost, "/admin/index/drain", nil)
	req.SetBasicAuth("admin", "hunter2")
	w := httptest.NewRecorder()
	s.handleAdminIndexDrain(w, req)

	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "qdrant is not configured") {
		t.Fatalf("drain without Qdrant: %d %s", w.Code, w.Body.String())
	}
	if got := rdb.ZCard(ctx, semanticPendingKey).Val(); got != 1 {
		t.Fatalf("failed drain changed the outbox: pending=%d", got)
	}

	w = httptest.NewRecorder()
	s.handleAdminIndexDrain(w, httptest.NewRequest(http.MethodPost, "/admin/index/drain", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated drain: %d", w.Code)
	}
}

func TestForceDrainIndexesDueWork(t *testing.T) {
	ctx := context.Background()
	rdb := newTestRedis(t)
	var upserts int32
	q := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet:
			// CollectionExists -> true: the tenant collection is already there.
			respondJSON(w, map[string]interface{}{})
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/points"):
			if r.URL.Query().Get("wait") != "true" {
				t.Error("drain acknowledged a point without wait=true")
			}
			atomic.AddInt32(&upserts, 1)
			respondJSON(w, map[string]interface{}{})
		default:
			t.Errorf("unexpected Qdrant request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer q.Close()

	if err := storeVec(ctx, rdb, "t1", storedVector{ID: "doc", Embedding: []float32{1, 0}}); err != nil {
		t.Fatal(err)
	}

	result := forceDrainSemanticIndex(ctx, rdb, NewQdrantClient(q.URL, 2))
	if result.Error != "" || !result.Complete || result.After.Pending != 0 {
		t.Fatalf("drain did not complete: %+v", result)
	}
	if result.Before.Pending == 0 || result.Passes == 0 {
		t.Fatalf("drain receipt does not show work: %+v", result)
	}
	if atomic.LoadInt32(&upserts) == 0 {
		t.Fatal("drain never upserted the due document")
	}
}

// A drain against a failing Qdrant must report failure and keep the work queued:
// drainSemanticIndex defers it, and forceDrainSemanticIndex must not translate
// "nothing left that is due" into "complete".
func TestForceDrainReportsIndexFailure(t *testing.T) {
	ctx := context.Background()
	rdb := newTestRedis(t)
	q := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer q.Close()

	if err := storeVec(ctx, rdb, "t1", storedVector{ID: "doc", Embedding: []float32{1, 0}}); err != nil {
		t.Fatal(err)
	}

	result := forceDrainSemanticIndex(ctx, rdb, NewQdrantClient(q.URL, 2))
	if result.Complete || result.Error == "" {
		t.Fatalf("failed drain reported success: %+v", result)
	}
	if result.After.Pending != 1 {
		t.Fatalf("failed drain changed the outbox: %+v", result)
	}
}

// A backlog that an earlier failed attempt deferred entirely has nothing due, so
// a drain runs no pass at all. It must still report that it did not drain, with a
// cause — a receipt of {Pending:N, Due:0, Passes:0, Complete:false} and no error
// reads as a clean run while N acknowledged documents are absent from Qdrant.
func TestForceDrainReportsDeferredOnlyBacklog(t *testing.T) {
	ctx := context.Background()
	rdb := newTestRedis(t)
	q := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("deferred-only drain contacted Qdrant: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer q.Close()

	future := float64(time.Now().Add(time.Hour).UnixMilli())
	for i := 0; i < 3; i++ {
		member := semanticMember("t1", fmt.Sprintf("deferred-%d", i))
		if err := rdb.ZAdd(ctx, semanticPendingKey, redis.Z{Score: future, Member: member}).Err(); err != nil {
			t.Fatal(err)
		}
	}

	result := forceDrainSemanticIndex(ctx, rdb, NewQdrantClient(q.URL, 2))
	if result.Complete {
		t.Fatalf("deferred-only backlog reported complete: %+v", result)
	}
	if result.Passes != 0 {
		t.Fatalf("deferred-only backlog ran %d passes", result.Passes)
	}
	if !strings.Contains(result.Error, "deferred by retry backoff") {
		t.Fatalf("deferred-only backlog produced no cause: %+v", result)
	}
	if result.After.Pending != 3 || result.After.Due != 0 {
		t.Fatalf("deferred-only drain changed the outbox: %+v", result)
	}
}

// The same shape must not look like success over HTTP: a caller gating on the
// status (curl -f) has to fail when the outbox is still populated.
func TestAdminIndexDrainRejectsDeferredOnlyBacklog(t *testing.T) {
	ctx := context.Background()
	rdb := newTestRedis(t)
	q := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("deferred-only drain contacted Qdrant: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer q.Close()
	old := defaultQdrantClient
	defaultQdrantClient = NewQdrantClient(q.URL, 2)
	t.Cleanup(func() { defaultQdrantClient = old })

	if err := rdb.ZAdd(ctx, semanticPendingKey, redis.Z{
		Score:  float64(time.Now().Add(time.Hour).UnixMilli()),
		Member: semanticMember("t1", "deferred"),
	}).Err(); err != nil {
		t.Fatal(err)
	}

	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASS", "hunter2")
	s := &Server{rdb: rdb, config: &Config{MaintenanceMode: true}}
	req := httptest.NewRequest(http.MethodPost, "/admin/index/drain", nil)
	req.SetBasicAuth("admin", "hunter2")
	w := httptest.NewRecorder()
	s.handleAdminIndexDrain(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("incomplete drain returned %d: %s", w.Code, w.Body.String())
	}
	var body map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["complete"] != false {
		t.Fatalf("deferred-only drain reported complete: %v", body)
	}
	if msg, _ := body["error"].(string); msg == "" {
		t.Fatalf("deferred-only drain reported no cause: %v", body)
	}
	if got := rdb.ZCard(ctx, semanticPendingKey).Val(); got != 1 {
		t.Fatalf("deferred-only drain acknowledged queued work: pending=%d", got)
	}
}

// /ready must never imply index coverage, and maintenance mode must be visible
// without changing the default response at all.
func TestReadyReportsMaintenanceWithoutClaimingCoverage(t *testing.T) {
	s := newExportTestServer(t)
	q := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"result":{"collections":[]}}`))
	}))
	defer q.Close()
	old := defaultQdrantClient
	defaultQdrantClient = NewQdrantClient(q.URL, 768)
	t.Cleanup(func() { defaultQdrantClient = old })

	read := func() map[string]interface{} {
		w := httptest.NewRecorder()
		s.handleReady(w, httptest.NewRequest(http.MethodGet, "/ready", nil))
		var body map[string]interface{}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body["index_coverage"] != "not_checked" {
			t.Fatalf("readiness claimed coverage: %v", body)
		}
		return body
	}

	if body := read(); body["maintenance_mode"] != nil {
		t.Fatalf("maintenance marker present while off: %v", body)
	}

	s.config.MaintenanceMode = true
	if body := read(); body["maintenance_mode"] != true {
		t.Fatalf("maintenance mode not reported: %v", body)
	}
}
