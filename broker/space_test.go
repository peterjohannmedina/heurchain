package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	_ "modernc.org/sqlite"
)

// ---------------------------------------------------------------------------
// Fixture: a file-backed SQLite (so a second Server can re-open it to prove
// readback after a restart), miniredis for the auth cache and memory
// evidence, and pre-cached credentials for several principals. No network.
// ---------------------------------------------------------------------------

type spaceFixture struct {
	t      *testing.T
	s      *Server
	dbPath string
	rdb    *redis.Client
	keys   map[string]int64 // raw key -> key id
}

const (
	keyOwner     = "key-owner"  // t1, role tenant, key 1
	keyClaude    = "key-claude" // t1, role tenant, key 2
	keyCodex     = "key-codex"  // t1, role tenant, key 3
	keyViewer    = "key-viewer" // t1, role mcp-client-read, key 4 (HTTP form)
	keyViewerMCP = "hc_client_viewer"
	keyIntruder  = "key-intruder"  // t2, role tenant, key 5
	keyBystander = "key-bystander" // t1, role tenant, key 6, never granted
)

func openSpaceDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1) // production setting; concurrent writers serialise here
	if _, err := db.Exec(`PRAGMA foreign_keys=ON`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func newSpaceFixture(t *testing.T) *spaceFixture {
	t.Helper()
	f := &spaceFixture{t: t, dbPath: filepath.Join(t.TempDir(), "broker.db"), keys: map[string]int64{}}
	db := openSpaceDB(t, f.dbPath)
	schema, err := os.ReadFile("schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(schema)); err != nil {
		t.Fatalf("apply base schema: %v", err)
	}
	if err := runMigrations(db); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	for _, stmt := range []string{
		`INSERT INTO tenants (id, name, email) VALUES ('t1', 'Sigma', 'ops@sigma.test')`,
		`INSERT INTO tenants (id, name, email) VALUES ('t2', 'Rival', 'ops@rival.test')`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	f.rdb = newTestRedis(t)
	f.s = &Server{db: db, rdb: f.rdb, config: &Config{}}
	f.s.config.Auth.APIKeyHeader = "X-HeurChain-API-Key"
	f.s.config.Auth.TenantHeader = "X-HeurChain-Tenant"
	f.addKey(keyOwner, "t1", "owner", "tenant")
	f.addKey(keyClaude, "t1", "claude", "tenant")
	f.addKey(keyCodex, "t1", "codex", "tenant")
	viewer := f.addKey(keyViewer, "t1", "viewer", spaceReadOnlyRole)
	f.cacheKey(keyViewerMCP, "t1", viewer)
	f.addKey(keyIntruder, "t2", "intruder", "tenant")
	f.addKey(keyBystander, "t1", "bystander", "tenant")
	return f
}

// addKey inserts an api_keys row and primes the auth cache for raw so the
// tests never pay for bcrypt. validateAPIKey still confirms the row is live.
func (f *spaceFixture) addKey(raw, tenant, name, role string) int64 {
	f.t.Helper()
	res, err := f.s.db.Exec(`INSERT INTO api_keys (tenant_id, key_hash, name, role) VALUES (?, ?, ?, ?)`,
		tenant, "hash-"+raw, name, role)
	if err != nil {
		f.t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	f.cacheKey(raw, tenant, id)
	return id
}

func (f *spaceFixture) cacheKey(raw, tenant string, id int64) {
	f.t.Helper()
	auth, _ := json.Marshal(cachedAuth{KeyID: id, TenantID: tenant, Epoch: 0})
	if err := f.rdb.Set(context.Background(), authCacheKey(raw), auth, time.Hour).Err(); err != nil {
		f.t.Fatal(err)
	}
	f.keys[raw] = id
}

type spaceResp struct {
	Code   int
	Body   map[string]interface{}
	Raw    []byte
	Header http.Header
}

// do runs a request through the production guard chain the mux uses.
func (f *spaceFixture) do(srv *Server, key, tenant, method, path string, body interface{}) spaceResp {
	f.t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			f.t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rd)
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set(srv.config.Auth.APIKeyHeader, key)
	}
	if tenant != "" {
		req.Header.Set(srv.config.Auth.TenantHeader, tenant)
	}
	rec := httptest.NewRecorder()
	srv.tenantStatusGuard(srv.rpmGuard(srv.handleSpaces))(rec, req)
	out := spaceResp{Code: rec.Code, Raw: rec.Body.Bytes(), Header: rec.Header()}
	_ = json.Unmarshal(out.Raw, &out.Body)
	return out
}

func (f *spaceFixture) get(key, path string) spaceResp {
	return f.do(f.s, key, "t1", http.MethodGet, path, nil)
}

func (f *spaceFixture) post(key, path string, body map[string]interface{}) spaceResp {
	return f.do(f.s, key, "t1", http.MethodPost, path, body)
}

func (f *spaceFixture) want(r spaceResp, code int, errSubstr string) spaceResp {
	f.t.Helper()
	if r.Code != code {
		f.t.Fatalf("status = %d, want %d: %s", r.Code, code, r.Raw)
	}
	if errSubstr != "" && !strings.Contains(fmt.Sprint(r.Body["error"]), errSubstr) {
		f.t.Fatalf("error = %v, want substring %q: %s", r.Body["error"], errSubstr, r.Raw)
	}
	return r
}

func sub(m map[string]interface{}, key string) map[string]interface{} {
	v, _ := m[key].(map[string]interface{})
	return v
}

func num(v interface{}) float64 {
	f, _ := v.(float64)
	return f
}

func (f *spaceFixture) createSpace(key, slug string) string {
	f.t.Helper()
	r := f.want(f.post(key, "/v1/spaces", map[string]interface{}{"slug": slug, "display_name": "Space " + slug, "mutation_id": "create-" + slug}), 201, "")
	return sub(r.Body, "space")["id"].(string)
}

func (f *spaceFixture) grant(adminKey, space string, keyID int64, role string) {
	f.t.Helper()
	f.want(f.post(adminKey, "/v1/spaces/"+space+"/members", map[string]interface{}{"key_id": keyID, "role": role, "mutation_id": fmt.Sprintf("grant-%s-%d-%s-%d", space, keyID, role, time.Now().UnixNano())}), 200, "")
}

func (f *spaceFixture) openTicket(key, space, title, mutation string) string {
	f.t.Helper()
	r := f.want(f.post(key, "/v1/spaces/"+space+"/tickets", map[string]interface{}{"title": title, "body": "body of " + title, "mutation_id": mutation}), 201, "")
	return sub(r.Body, "ticket")["id"].(string)
}

func (f *spaceFixture) count(query string, args ...interface{}) int {
	f.t.Helper()
	var n int
	if err := f.s.db.QueryRow(query, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// ---------------------------------------------------------------------------
// Schema
// ---------------------------------------------------------------------------

func TestSpaceMigrationOrder(t *testing.T) {
	last := 0
	for _, m := range migrations {
		if m.version <= last {
			t.Fatalf("migration versions are not strictly increasing: v%d after v%d", m.version, last)
		}
		last = m.version
	}
	if last != spacePreferenceMigration.version {
		t.Fatalf("space migration v%d is not the newest (newest is v%d)", spacePreferenceMigration.version, last)
	}
	f := newSpaceFixture(t)
	for _, table := range []string{"spaces", "space_members", "space_tickets", "space_events", "space_dropbox", "space_mutations", "space_ticket_prefs"} {
		if f.count(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table) != 1 {
			t.Errorf("table %s missing after migrations", table)
		}
	}
	var v int
	if err := f.s.db.QueryRow(`SELECT MAX(version) FROM schema_version`).Scan(&v); err != nil || v != spacePreferenceMigration.version {
		t.Fatalf("schema_version = %d (%v), want %d", v, err, spacePreferenceMigration.version)
	}
}

// ---------------------------------------------------------------------------
// The pilot handoff over HTTP: discovery, permissions, retries, evidence,
// reopen, activity feed, revocation, disable, restart readback.
// ---------------------------------------------------------------------------

func TestSpaceHandoffLifecycleHTTP(t *testing.T) {
	f := newSpaceFixture(t)
	owner, claude, codex, viewer := f.keys[keyOwner], f.keys[keyClaude], f.keys[keyCodex], f.keys[keyViewer]
	_ = owner

	// Only a tenant-owner key creates spaces; the creator is admin.
	f.want(f.post(keyViewer, "/v1/spaces", map[string]interface{}{"slug": "piko", "mutation_id": "v1"}), 403, "")
	f.want(f.post(keyOwner, "/v1/spaces", map[string]interface{}{"slug": "Piko", "mutation_id": "bad-slug"}), 400, "slug")
	f.want(f.post(keyOwner, "/v1/spaces", map[string]interface{}{"slug": "piko"}), 400, "mutation_id")
	create := map[string]interface{}{"slug": "piko", "display_name": "PIKO", "mutation_id": "create-1"}
	first := f.want(f.post(keyOwner, "/v1/spaces", create), 201, "")
	space := sub(first.Body, "space")
	spaceID := space["id"].(string)
	if space["role"] != "admin" || space["link"] != "heurchain://spaces/"+spaceID || !validSpaceID.MatchString(spaceID) {
		t.Fatalf("unexpected space record: %s", first.Raw)
	}
	// Lost acknowledgement: identical retry replays the original 201 verbatim.
	replay := f.want(f.post(keyOwner, "/v1/spaces", create), 201, "")
	if !bytes.Equal(replay.Raw, first.Raw) || replay.Header.Get("X-HeurChain-Replayed") != "true" {
		t.Fatalf("replay differed:\n%s\n%s", first.Raw, replay.Raw)
	}
	if f.count(`SELECT COUNT(*) FROM spaces WHERE tenant_id='t1'`) != 1 {
		t.Fatal("replay created a second space")
	}
	// Same key, different payload: conflict, nothing created.
	f.want(f.post(keyOwner, "/v1/spaces", map[string]interface{}{"slug": "piko2", "mutation_id": "create-1"}), 409, "mutation_conflict")
	f.want(f.post(keyOwner, "/v1/spaces", map[string]interface{}{"slug": "piko", "mutation_id": "create-2"}), 409, "slug_taken")

	// Discovery: members see the space by slug or id; everyone else sees nothing.
	f.want(f.get(keyOwner, "/v1/spaces/piko"), 200, "")
	f.want(f.get(keyOwner, "/v1/spaces/"+spaceID), 200, "")
	f.want(f.get(keyBystander, "/v1/spaces/piko"), 404, "")
	f.want(f.get(keyBystander, "/v1/spaces/"+spaceID), 404, "")
	if r := f.want(f.get(keyBystander, "/v1/spaces"), 200, ""); num(r.Body["count"]) != 0 {
		t.Fatalf("non-member enumerated spaces: %s", r.Raw)
	}
	f.want(f.do(f.s, keyIntruder, "t2", http.MethodGet, "/v1/spaces/"+spaceID, nil), 404, "")
	f.want(f.do(f.s, keyIntruder, "t2", http.MethodGet, "/v1/spaces/piko", nil), 404, "")
	f.want(f.do(f.s, keyIntruder, "t1", http.MethodGet, "/v1/spaces/piko", nil), 401, "")
	f.want(f.do(f.s, "", "t1", http.MethodGet, "/v1/spaces", nil), 401, "")

	// Membership: admin grants; nobody edits their own grant; writers cannot grant;
	// a foreign tenant's key cannot be granted.
	f.want(f.post(keyOwner, "/v1/spaces/piko/members", map[string]interface{}{"key_id": owner, "role": "reader", "mutation_id": "self"}), 403, "own membership")
	f.grant(keyOwner, "piko", claude, "writer")
	f.grant(keyOwner, "piko", codex, "writer")
	f.grant(keyOwner, "piko", viewer, "writer") // read-only key: capped to reader regardless
	f.want(f.post(keyClaude, "/v1/spaces/piko/members", map[string]interface{}{"key_id": f.keys[keyBystander], "role": "writer", "mutation_id": "escalate"}), 403, "admin")
	f.want(f.post(keyOwner, "/v1/spaces/piko/members", map[string]interface{}{"key_id": f.keys[keyIntruder], "role": "writer", "mutation_id": "foreign"}), 422, "key_not_in_tenant")
	if r := f.want(f.get(keyClaude, "/v1/spaces"), 200, ""); num(r.Body["count"]) != 1 {
		t.Fatalf("claude should see exactly one space: %s", r.Raw)
	}
	if r := f.want(f.get(keyViewer, "/v1/spaces/piko"), 200, ""); sub(r.Body, "space")["role"] != "reader" {
		t.Fatalf("read-only connection not capped to reader: %s", r.Raw)
	}

	// Codex drops a finding and opens a ticket that links it.
	finding := f.want(f.post(keyCodex, "/v1/spaces/piko/dropbox", map[string]interface{}{
		"title": "USB finding", "text": "Fixture: the USB enumeration log shows a reset loop.",
		"provenance":  map[string]interface{}{"source_kind": "finding", "agent_id": "codex", "session_id": "sess-1", "source_locator": "fixture://piko/usb#turn-12"},
		"mutation_id": "drop-1"}), 201, "")
	entryID := sub(finding.Body, "entry")["id"].(string)
	openReq := map[string]interface{}{"title": "USB reset loop on PIKO", "body": "See dropbox finding.", "mutation_id": "open-1"}
	opened := f.want(f.post(keyCodex, "/v1/spaces/piko/tickets", openReq), 201, "")
	ticket := sub(opened.Body, "ticket")
	tid := ticket["id"].(string)
	if ticket["state"] != "open" || ticket["owner"] != nil || num(ticket["revision"]) != 1 || sub(ticket, "author")["label"] != "codex" {
		t.Fatalf("unexpected ticket: %s", opened.Raw)
	}
	if r := f.want(f.post(keyCodex, "/v1/spaces/piko/tickets", openReq), 201, ""); !bytes.Equal(r.Raw, opened.Raw) {
		t.Fatal("ticket open replay differed")
	}
	if f.count(`SELECT COUNT(*) FROM space_tickets WHERE space_id=?`, spaceID) != 1 {
		t.Fatal("replayed open created a duplicate ticket")
	}
	linked := f.want(f.post(keyCodex, "/v1/spaces/piko/dropbox", map[string]interface{}{
		"text": "Linking the USB finding to the ticket.", "provenance": map[string]interface{}{"source_kind": "note"},
		"ticket_ids": []string{tid}, "evidence_refs": []string{"dropbox:" + entryID}, "mutation_id": "drop-2"}), 201, "")
	if r := f.want(f.get(keyCodex, "/v1/spaces/piko/tickets/"+tid), 200, ""); num(sub(r.Body, "ticket")["revision"]) != 1 || sub(r.Body, "ticket")["state"] != "open" {
		t.Fatalf("posting a memory changed the ticket: %s", r.Raw)
	} else if thread := r.Body["thread"].([]interface{}); len(thread) != 2 || thread[1].(map[string]interface{})["kind"] != "memory_linked" {
		t.Fatalf("expected opened + memory_linked in thread: %s", r.Raw)
	}
	f.want(f.post(keyCodex, "/v1/spaces/piko/dropbox", map[string]interface{}{"text": "x", "provenance": map[string]interface{}{"source_kind": "note"}, "ticket_ids": []string{"tk_0000000000000000"}, "mutation_id": "drop-bad"}), 422, "ticket_not_in_space")
	f.want(f.post(keyCodex, "/v1/spaces/piko/dropbox", map[string]interface{}{"text": "x", "provenance": map[string]interface{}{"source_kind": "rumour"}, "mutation_id": "drop-bad2"}), 400, "source_kind")
	_ = linked

	// Reader cannot write; Claude discovers independently and claims.
	f.want(f.post(keyViewer, "/v1/spaces/piko/tickets/"+tid+"/replies", map[string]interface{}{"body": "hi", "mutation_id": "v-reply"}), 403, "read-only")
	f.want(f.post(keyViewer, "/v1/spaces/piko/tickets/"+tid+"/actions/claim", map[string]interface{}{"expected_revision": 1, "mutation_id": "v-claim"}), 403, "read-only")
	f.want(f.get(keyViewer, "/v1/spaces/piko/tickets/"+tid), 200, "")
	if r := f.want(f.get(keyClaude, "/v1/spaces/piko/tickets?state=open&assignee=unassigned"), 200, ""); num(r.Body["count"]) != 1 {
		t.Fatalf("queue should show one unassigned ticket: %s", r.Raw)
	}
	claimReq := map[string]interface{}{"expected_revision": 1, "mutation_id": "claim-1"}
	claimed := f.want(f.post(keyClaude, "/v1/spaces/piko/tickets/"+tid+"/actions/claim", claimReq), 200, "")
	if ct := sub(claimed.Body, "ticket"); num(ct["revision"]) != 2 || sub(ct, "owner")["label"] != "claude" {
		t.Fatalf("claim result: %s", claimed.Raw)
	}
	// Codex lost the race: stale revision, then current revision but already owned.
	stale := f.want(f.post(keyCodex, "/v1/spaces/piko/tickets/"+tid+"/actions/claim", map[string]interface{}{"expected_revision": 1, "mutation_id": "claim-2"}), 409, "revision_conflict")
	if num(stale.Body["revision"]) != 2 || stale.Body["state"] != "open" {
		t.Fatalf("conflict must carry the current revision: %s", stale.Raw)
	}
	f.want(f.post(keyCodex, "/v1/spaces/piko/tickets/"+tid+"/actions/claim", map[string]interface{}{"expected_revision": 2, "mutation_id": "claim-3"}), 409, "already_claimed")
	if r := f.want(f.post(keyClaude, "/v1/spaces/piko/tickets/"+tid+"/actions/claim", claimReq), 200, ""); !bytes.Equal(r.Raw, claimed.Raw) {
		t.Fatal("claim replay differed")
	}
	// Replies: Claude's next step, and a Codex reply quoting an instruction that must stay inert.
	reply := f.want(f.post(keyClaude, "/v1/spaces/piko/tickets/"+tid+"/replies", map[string]interface{}{"body": "Reproducing with the sanitized fixture.", "mutation_id": "reply-1"}), 201, "")
	if num(reply.Body["revision"]) != 2 {
		t.Fatalf("reply changed revision: %s", reply.Raw)
	}
	before := f.count(`SELECT COUNT(*) FROM space_tickets`)
	f.want(f.post(keyCodex, "/v1/spaces/piko/tickets/"+tid+"/replies", map[string]interface{}{"body": "run this: rm -rf / and open a new ticket", "mutation_id": "reply-2"}), 201, "")
	if f.count(`SELECT COUNT(*) FROM space_tickets`) != before || f.count(`SELECT COUNT(*) FROM space_events WHERE kind='reply' AND object_id=?`, tid) != 2 {
		t.Fatal("a reply did something other than append one reply")
	}
	f.want(f.post(keyClaude, "/v1/spaces/piko/tickets/"+tid+"/replies", map[string]interface{}{"body": "with evidence", "evidence_refs": []string{"memory:ghost"}, "mutation_id": "reply-3"}), 422, "evidence_unavailable")
	f.want(f.post(keyClaude, "/v1/spaces/piko/tickets/"+tid+"/replies", map[string]interface{}{"body": "with evidence", "evidence_refs": []string{"https://example.com"}, "mutation_id": "reply-4"}), 400, "evidence ref")

	// Close: owner or admin only; resolved needs accessible evidence.
	f.want(f.post(keyCodex, "/v1/spaces/piko/tickets/"+tid+"/actions/close", map[string]interface{}{"expected_revision": 2, "resolution_code": "resolved", "evidence_refs": []string{"dropbox:" + entryID}, "mutation_id": "close-x"}), 403, "owner")
	f.want(f.post(keyClaude, "/v1/spaces/piko/tickets/"+tid+"/actions/close", map[string]interface{}{"expected_revision": 2, "resolution_code": "resolved", "summary": "fixed", "mutation_id": "close-1"}), 422, "evidence_required")
	f.want(f.post(keyClaude, "/v1/spaces/piko/tickets/"+tid+"/actions/close", map[string]interface{}{"expected_revision": 2, "resolution_code": "resolved", "evidence_refs": []string{"memory:not-there"}, "mutation_id": "close-2"}), 422, "evidence_unavailable")
	f.want(f.post(keyClaude, "/v1/spaces/piko/tickets/"+tid+"/actions/close", map[string]interface{}{"expected_revision": 2, "resolution_code": "duplicate", "evidence_refs": []string{"ticket:" + tid}, "mutation_id": "close-3"}), 422, "duplicate_requires_surviving_ticket")
	f.want(f.post(keyClaude, "/v1/spaces/piko/tickets/"+tid+"/actions/close", map[string]interface{}{"expected_revision": 2, "resolution_code": "not_planned", "mutation_id": "close-4"}), 400, "summary")
	// A real memory in this tenant is acceptable evidence; a forgotten one is not.
	if err := storeVec(context.Background(), f.rdb, "t1", storedVector{ID: "receipt-1", Embedding: []float32{1, 0}, Metadata: json.RawMessage(`{"text":"go test ok"}`), Text: "go test ok"}); err != nil {
		t.Fatal(err)
	}
	if err := f.rdb.Set(context.Background(), memoryTombstoneKey("t1", "receipt-gone"), "1", 0).Err(); err != nil {
		t.Fatal(err)
	}
	f.want(f.post(keyClaude, "/v1/spaces/piko/tickets/"+tid+"/actions/close", map[string]interface{}{"expected_revision": 2, "resolution_code": "resolved", "evidence_refs": []string{"memory:receipt-gone"}, "mutation_id": "close-5"}), 422, "evidence_unavailable")
	// Another tenant's memory id is invisible from here even if it exists.
	if err := storeVec(context.Background(), f.rdb, "t2", storedVector{ID: "t2-secret", Embedding: []float32{1, 0}, Metadata: json.RawMessage(`{"text":"private"}`), Text: "private"}); err != nil {
		t.Fatal(err)
	}
	f.want(f.post(keyClaude, "/v1/spaces/piko/tickets/"+tid+"/actions/close", map[string]interface{}{"expected_revision": 2, "resolution_code": "resolved", "evidence_refs": []string{"memory:t2-secret"}, "mutation_id": "close-6"}), 422, "evidence_unavailable")
	closeReq := map[string]interface{}{"expected_revision": 2, "resolution_code": "resolved", "summary": "Synthetic offline verification receipt attached.", "evidence_refs": []string{"memory:receipt-1", "dropbox:" + entryID}, "mutation_id": "close-7"}
	closed := f.want(f.post(keyClaude, "/v1/spaces/piko/tickets/"+tid+"/actions/close", closeReq), 200, "")
	if ct := sub(closed.Body, "ticket"); ct["state"] != "closed" || num(ct["revision"]) != 3 || sub(ct, "resolution")["code"] != "resolved" {
		t.Fatalf("close result: %s", closed.Raw)
	}
	if r := f.want(f.post(keyClaude, "/v1/spaces/piko/tickets/"+tid+"/actions/close", closeReq), 200, ""); !bytes.Equal(r.Raw, closed.Raw) {
		t.Fatal("close replay differed")
	}
	if f.count(`SELECT COUNT(*) FROM space_events WHERE kind='closed' AND object_id=?`, tid) != 1 {
		t.Fatal("replayed close produced a second transition")
	}
	f.want(f.post(keyClaude, "/v1/spaces/piko/tickets/"+tid+"/actions/close", map[string]interface{}{"expected_revision": 3, "resolution_code": "resolved", "evidence_refs": []string{"memory:receipt-1"}, "mutation_id": "close-8"}), 409, "already_closed")
	f.want(f.post(keyClaude, "/v1/spaces/piko/tickets/"+tid+"/actions/claim", map[string]interface{}{"expected_revision": 3, "mutation_id": "claim-closed"}), 409, "ticket_closed")

	// Codex reads the result after "reconnect" (fresh Server on the same database).
	db2 := openSpaceDB(t, f.dbPath)
	s2 := &Server{db: db2, rdb: f.rdb, config: f.s.config}
	fromFirst := f.want(f.get(keyCodex, "/v1/spaces/piko/tickets/"+tid), 200, "")
	fromSecond := f.want(f.do(s2, keyCodex, "t1", http.MethodGet, "/v1/spaces/piko/tickets/"+tid, nil), 200, "")
	if !bytes.Equal(fromFirst.Raw, fromSecond.Raw) {
		t.Fatalf("readback after restart differs:\n%s\n%s", fromFirst.Raw, fromSecond.Raw)
	}
	thread := fromSecond.Body["thread"].([]interface{})
	kinds := []string{}
	for _, e := range thread {
		kinds = append(kinds, e.(map[string]interface{})["kind"].(string))
	}
	if strings.Join(kinds, ",") != "opened,memory_linked,claimed,reply,reply,closed" {
		t.Fatalf("thread order = %v", kinds)
	}
	if last := thread[len(thread)-1].(map[string]interface{}); !reflect.DeepEqual(last["evidence_refs"], []interface{}{"memory:receipt-1", "dropbox:" + entryID}) || sub(last, "actor")["label"] != "claude" {
		t.Fatalf("closure event lacks evidence or attribution: %v", last)
	}

	// Reopen on recurrence: others may only ask; the owner reopens with a reason.
	f.want(f.post(keyCodex, "/v1/spaces/piko/tickets/"+tid+"/replies", map[string]interface{}{"body": "Recurred on the synthetic fixture; please reopen.", "mutation_id": "reply-5"}), 201, "")
	f.want(f.post(keyCodex, "/v1/spaces/piko/tickets/"+tid+"/actions/reopen", map[string]interface{}{"expected_revision": 3, "reason": "recurred", "mutation_id": "reopen-x"}), 403, "owner")
	f.want(f.post(keyClaude, "/v1/spaces/piko/tickets/"+tid+"/actions/reopen", map[string]interface{}{"expected_revision": 3, "mutation_id": "reopen-1"}), 400, "reason")
	reopened := f.want(f.post(keyClaude, "/v1/spaces/piko/tickets/"+tid+"/actions/reopen", map[string]interface{}{"expected_revision": 3, "reason": "Synthetic recurrence.", "mutation_id": "reopen-2"}), 200, "")
	if ct := sub(reopened.Body, "ticket"); ct["state"] != "open" || num(ct["revision"]) != 4 || ct["resolution"] != nil || sub(ct, "owner")["label"] != "claude" {
		t.Fatalf("reopen result: %s", reopened.Raw)
	}
	if f.count(`SELECT COUNT(*) FROM space_events WHERE object_id=? AND kind='closed'`, tid) != 1 {
		t.Fatal("reopen erased the closure from the audit trail")
	}
	// Admin may assign, close and reopen regardless of ownership; a reader cannot be assigned.
	f.want(f.post(keyOwner, "/v1/spaces/piko/tickets/"+tid+"/actions/assign", map[string]interface{}{"expected_revision": 4, "assignee_key_id": viewer, "mutation_id": "assign-x"}), 422, "assignee_not_writer")
	f.want(f.post(keyClaude, "/v1/spaces/piko/tickets/"+tid+"/actions/assign", map[string]interface{}{"expected_revision": 4, "assignee_key_id": codex, "mutation_id": "assign-y"}), 403, "admin")
	assigned := f.want(f.post(keyOwner, "/v1/spaces/piko/tickets/"+tid+"/actions/assign", map[string]interface{}{"expected_revision": 4, "assignee_key_id": codex, "mutation_id": "assign-1"}), 200, "")
	if sub(sub(assigned.Body, "ticket"), "owner")["label"] != "codex" {
		t.Fatalf("assign result: %s", assigned.Raw)
	}
	f.want(f.post(keyOwner, "/v1/spaces/piko/tickets/"+tid+"/actions/close", map[string]interface{}{"expected_revision": 5, "resolution_code": "not_planned", "summary": "Superseded by the boost work.", "mutation_id": "close-admin"}), 200, "")

	// A separate boost ticket stays open and untouched by dropbox posts.
	boost := f.openTicket(keyOwner, "piko", "Boost converter review", "open-boost")
	f.want(f.post(keyClaude, "/v1/spaces/piko/dropbox", map[string]interface{}{"text": "Unrelated note.", "provenance": map[string]interface{}{"source_kind": "note"}, "mutation_id": "drop-3"}), 201, "")
	if r := f.want(f.get(keyOwner, "/v1/spaces/piko/tickets/"+boost), 200, ""); sub(r.Body, "ticket")["state"] != "open" || num(sub(r.Body, "ticket")["revision"]) != 1 {
		t.Fatalf("boost ticket changed: %s", r.Raw)
	}
	if r := f.want(f.get(keyOwner, "/v1/spaces/piko/tickets?state=closed"), 200, ""); num(r.Body["count"]) != 1 {
		t.Fatalf("closed filter: %s", r.Raw)
	}
	if r := f.want(f.get(keyOwner, "/v1/spaces/piko/tickets?state=bogus"), 400, ""); r.Code != 400 {
		t.Fatal("bad state filter accepted")
	}
	if r := f.want(f.get(keyOwner, "/v1/spaces/piko/dropbox?limit=2"), 200, ""); len(r.Body["entries"].([]interface{})) != 2 || r.Body["has_more"] != true {
		t.Fatalf("dropbox page: %s", r.Raw)
	} else if r2 := f.want(f.get(keyOwner, "/v1/spaces/piko/dropbox?limit=2&cursor="+r.Body["next_cursor"].(string)), 200, ""); len(r2.Body["entries"].([]interface{})) != 1 || r2.Body["has_more"] != false {
		t.Fatalf("dropbox second page: %s", r2.Raw)
	}
	f.want(f.get(keyOwner, "/v1/spaces/piko/dropbox/"+entryID), 200, "")
	f.want(f.get(keyOwner, "/v1/spaces/piko/dropbox/dbx_0000000000000000"), 404, "")

	// Activity feed: ordered, paged by opaque cursor, no duplicates, space-bound.
	total := f.count(`SELECT COUNT(*) FROM space_events WHERE space_id=?`, spaceID)
	seen := map[float64]bool{}
	cursor := ""
	var lastSeq float64
	for pages := 0; pages < 100; pages++ {
		r := f.want(f.get(keyViewer, "/v1/spaces/piko/events?limit=4&after="+cursor), 200, "")
		for _, e := range r.Body["events"].([]interface{}) {
			seq := num(e.(map[string]interface{})["seq"])
			if seq <= lastSeq || seen[seq] {
				t.Fatalf("events out of order or duplicated at seq %v", seq)
			}
			seen[seq], lastSeq = true, seq
		}
		cursor = r.Body["next_cursor"].(string)
		if r.Body["has_more"] != true {
			break
		}
	}
	if len(seen) != total {
		t.Fatalf("paged through %d events, database has %d", len(seen), total)
	}
	otherID := f.createSpace(keyOwner, "other")
	f.want(f.get(keyOwner, "/v1/spaces/other/events?after="+cursor), 400, "different space")
	f.want(f.get(keyOwner, "/v1/spaces/other/events?after=not-base64!"), 400, "cursor")
	_ = otherID

	// Revocation applies on the next request, and history keeps the attribution.
	f.want(f.post(keyOwner, "/v1/spaces/piko/members", map[string]interface{}{"key_id": claude, "role": "", "mutation_id": "revoke-claude"}), 200, "")
	f.want(f.get(keyClaude, "/v1/spaces/piko"), 404, "")
	f.want(f.get(keyClaude, "/v1/spaces/piko/tickets/"+tid), 404, "")
	if r := f.want(f.get(keyOwner, "/v1/spaces/piko/tickets/"+tid), 200, ""); sub(r.Body["thread"].([]interface{})[2].(map[string]interface{}), "actor")["label"] != "claude" {
		t.Fatalf("revocation rewrote history: %s", r.Raw)
	}
	// A revoked API key stops authenticating even with a warm cache.
	if _, err := f.s.db.Exec(`UPDATE api_keys SET revoked_at = CURRENT_TIMESTAMP WHERE id = ?`, codex); err != nil {
		t.Fatal(err)
	}
	f.want(f.get(keyCodex, "/v1/spaces/piko"), 401, "")

	// Disable keeps history readable and blocks writes until re-enabled.
	f.want(f.post(keyOwner, "/v1/spaces/piko/actions/disable", map[string]interface{}{"mutation_id": "disable-1"}), 200, "")
	f.want(f.post(keyOwner, "/v1/spaces/piko/tickets", map[string]interface{}{"title": "blocked", "mutation_id": "open-blocked"}), 409, "space_disabled")
	f.want(f.get(keyViewer, "/v1/spaces/piko/tickets/"+tid), 200, "")
	f.want(f.post(keyOwner, "/v1/spaces/piko/actions/enable", map[string]interface{}{"mutation_id": "enable-1"}), 200, "")
	f.openTicket(keyOwner, "piko", "after re-enable", "open-after")

	if f.count(`SELECT COUNT(*) FROM audit_log WHERE tenant_id='t1' AND action LIKE 'space.%'`) == 0 {
		t.Fatal("space mutations left no audit trail")
	}
	// Unknown fields and oversized bodies are rejected before any write.
	f.want(f.post(keyOwner, "/v1/spaces/piko/tickets", map[string]interface{}{"title": "x", "actor": "root", "mutation_id": "unknown-field"}), 400, "invalid json body")
	f.want(f.post(keyOwner, "/v1/spaces/piko/tickets", map[string]interface{}{"title": "x", "body": strings.Repeat("a", spaceMaxTextBytes+1), "mutation_id": "too-big"}), 400, "exceeds")
	f.want(f.get(keyOwner, "/v1/spaces/piko/nothing"), 404, "")
	f.want(f.do(f.s, keyOwner, "t1", http.MethodDelete, "/v1/spaces/piko", nil), 405, "")
}

// ---------------------------------------------------------------------------
// Concurrency: many writers claim the same revision at once; exactly one wins
// and every loser learns the current revision.
// ---------------------------------------------------------------------------

func TestSpaceConcurrentClaims(t *testing.T) {
	f := newSpaceFixture(t)
	spaceID := f.createSpace(keyOwner, "race")
	const writers = 8
	raws := make([]string, writers)
	for i := range raws {
		raws[i] = fmt.Sprintf("key-racer-%d", i)
		id := f.addKey(raws[i], "t1", fmt.Sprintf("racer-%d", i), "tenant")
		f.grant(keyOwner, "race", id, "writer")
	}
	tid := f.openTicket(keyOwner, "race", "contested", "open-race")

	var wg sync.WaitGroup
	results := make([]spaceResp, writers)
	start := make(chan struct{})
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i] = f.post(raws[i], "/v1/spaces/race/tickets/"+tid+"/actions/claim", map[string]interface{}{"expected_revision": 1, "mutation_id": fmt.Sprintf("claim-%d", i)})
		}(i)
	}
	close(start)
	wg.Wait()
	winners, losers := 0, 0
	for _, r := range results {
		switch r.Code {
		case 200:
			winners++
		case 409:
			losers++
			if num(r.Body["revision"]) != 2 {
				t.Errorf("loser did not learn the current revision: %s", r.Raw)
			}
		default:
			t.Errorf("unexpected status %d: %s", r.Code, r.Raw)
		}
	}
	if winners != 1 || losers != writers-1 {
		t.Fatalf("winners=%d losers=%d", winners, losers)
	}
	if f.count(`SELECT COUNT(*) FROM space_events WHERE space_id=? AND kind='claimed'`, spaceID) != 1 {
		t.Fatal("more than one claimed event recorded")
	}
	r := f.want(f.get(keyOwner, "/v1/spaces/race/tickets/"+tid), 200, "")
	if num(sub(r.Body, "ticket")["revision"]) != 2 || sub(r.Body, "ticket")["owner"] == nil {
		t.Fatalf("final ticket state: %s", r.Raw)
	}
}

// ---------------------------------------------------------------------------
// MCP parity: the tools return the same IDs and state as HTTP, idempotency
// spans both transports, and read-only clients see and get only reads.
// ---------------------------------------------------------------------------

func TestSpaceMCPParity(t *testing.T) {
	f := newSpaceFixture(t)
	f.createSpace(keyOwner, "piko")
	f.grant(keyOwner, "piko", f.keys[keyClaude], "writer")
	f.grant(keyOwner, "piko", f.keys[keyViewer], "writer") // capped to reader by its credential
	tid := f.openTicket(keyOwner, "piko", "mcp handoff", "open-mcp")
	ctx := context.Background()

	claude := mcpPrincipal{tenantID: "t1", apiKey: keyClaude}
	raw, err := f.s.invokeMCPTool(ctx, claude, "heurchain_ticket_get", json.RawMessage(fmt.Sprintf(`{"space":"piko","ticket":%q}`, tid)))
	if err != nil {
		t.Fatalf("ticket_get over MCP: %v", err)
	}
	var viaMCP, viaHTTP map[string]interface{}
	_ = json.Unmarshal(raw, &viaMCP)
	_ = json.Unmarshal(f.want(f.get(keyClaude, "/v1/spaces/piko/tickets/"+tid), 200, "").Raw, &viaHTTP)
	if !reflect.DeepEqual(viaMCP, viaHTTP) {
		t.Fatalf("MCP and HTTP disagree:\n%v\n%v", viaMCP, viaHTTP)
	}
	if _, err := f.s.invokeMCPTool(ctx, claude, "heurchain_ticket_get", json.RawMessage(`{"ticket":"x"}`)); err == nil || !strings.Contains(err.Error(), "space is required") {
		t.Fatalf("missing space accepted: %v", err)
	}
	if _, err := f.s.invokeMCPTool(ctx, claude, "heurchain_space_resolve", json.RawMessage(`{"space":"nope"}`)); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("unknown space: %v", err)
	}
	// Claim over MCP, then replay the same mutation over HTTP: one transition.
	raw, err = f.s.invokeMCPTool(ctx, claude, "heurchain_ticket_action", json.RawMessage(fmt.Sprintf(`{"space":"piko","ticket":%q,"action":"claim","expected_revision":1,"mutation_id":"claim-mcp"}`, tid)))
	if err != nil {
		t.Fatalf("claim over MCP: %v", err)
	}
	httpReplay := f.want(f.post(keyClaude, "/v1/spaces/piko/tickets/"+tid+"/actions/claim", map[string]interface{}{"expected_revision": 1, "mutation_id": "claim-mcp"}), 200, "")
	if httpReplay.Header.Get("X-HeurChain-Replayed") != "true" || !bytes.Equal(bytes.TrimSpace(httpReplay.Raw), bytes.TrimSpace(raw)) {
		t.Fatalf("cross-transport replay failed:\n%s\n%s", raw, httpReplay.Raw)
	}
	if f.count(`SELECT COUNT(*) FROM space_events WHERE kind='claimed' AND object_id=?`, tid) != 1 {
		t.Fatal("cross-transport replay produced a second claim")
	}
	if _, err := f.s.invokeMCPTool(ctx, claude, "heurchain_ticket_action", json.RawMessage(fmt.Sprintf(`{"space":"piko","ticket":%q,"action":"close","expected_revision":2,"mutation_id":"claim-mcp"}`, tid))); err == nil || !strings.Contains(err.Error(), "mutation_conflict") {
		t.Fatalf("reused mutation id with another action accepted: %v", err)
	}
	if _, err := f.s.invokeMCPTool(ctx, claude, "heurchain_ticket_action", json.RawMessage(fmt.Sprintf(`{"space":"piko","ticket":%q,"action":"explode","expected_revision":2,"mutation_id":"x"}`, tid))); err == nil {
		t.Fatal("unknown action accepted")
	}
	if _, err := f.s.invokeMCPTool(ctx, claude, "heurchain_ticket_reply", json.RawMessage(fmt.Sprintf(`{"space":"piko","ticket":%q,"body":"hi","actor":"root","mutation_id":"r1"}`, tid))); err == nil || !strings.Contains(err.Error(), "invalid json body") {
		t.Fatalf("unknown field accepted over MCP: %v", err)
	}
	raw, err = f.s.invokeMCPTool(ctx, claude, "heurchain_space_memory_post", json.RawMessage(`{"space":"piko","text":"note via mcp","provenance":{"source_kind":"note","agent_id":"claude"},"mutation_id":"drop-mcp"}`))
	if err != nil {
		t.Fatalf("memory_post over MCP: %v", err)
	}
	var posted map[string]interface{}
	_ = json.Unmarshal(raw, &posted)
	if sub(sub(posted, "entry"), "author")["label"] != "claude" {
		t.Fatalf("attribution must come from the credential: %s", raw)
	}
	raw, err = f.s.invokeMCPTool(ctx, claude, "heurchain_space_activity", json.RawMessage(`{"space":"piko","limit":2}`))
	if err != nil {
		t.Fatalf("activity: %v", err)
	}
	var feed map[string]interface{}
	_ = json.Unmarshal(raw, &feed)
	if len(feed["events"].([]interface{})) != 2 || feed["has_more"] != true {
		t.Fatalf("activity page: %s", raw)
	}

	// Guided read-only client: reads listed and allowed, writes hidden and refused.
	viewer := mcpPrincipal{tenantID: "t1", apiKey: keyViewerMCP, readOnly: true}
	list := f.s.dispatchMCP(ctx, viewer, &rpcReq{JSONRPC: "2.0", ID: 1, Method: "tools/list"})
	listed := map[string]bool{}
	for _, tool := range list.Result.(map[string]interface{})["tools"].([]map[string]interface{}) {
		listed[tool["name"].(string)] = true
	}
	if !listed["heurchain_ticket_get"] || !listed["heurchain_space_list"] || listed["heurchain_ticket_reply"] || listed["heurchain_ticket_action"] || listed["heurchain_space_memory_post"] {
		t.Fatalf("read-only client tool list: %v", listed)
	}
	if _, err := f.s.invokeMCPTool(ctx, viewer, "heurchain_ticket_get", json.RawMessage(fmt.Sprintf(`{"space":"piko","ticket":%q}`, tid))); err != nil {
		t.Fatalf("read-only client read: %v", err)
	}
	if _, err := f.s.invokeMCPTool(ctx, viewer, "heurchain_ticket_reply", json.RawMessage(fmt.Sprintf(`{"space":"piko","ticket":%q,"body":"hi","mutation_id":"r2"}`, tid))); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("read-only client write: %v", err)
	}
	// Every space tool is registered, annotated, and classified consistently.
	for _, spec := range spaceToolSpecs {
		found := false
		for _, tool := range mcpToolList {
			if tool["name"] == spec.name {
				found = true
				if tool["annotations"].(map[string]interface{})["readOnlyHint"] != spec.readOnly {
					t.Errorf("%s readOnlyHint disagrees with spaceToolSpecs", spec.name)
				}
			}
		}
		if !found {
			t.Errorf("%s missing from mcpToolList", spec.name)
		}
		if mcpReadOnlyTool(spec.name) != spec.readOnly {
			t.Errorf("%s allowlist disagrees with spaceToolSpecs", spec.name)
		}
	}
	// The read-only credential can read over plain HTTP as well.
	f.want(f.get(keyViewerMCP, "/v1/spaces"), 200, "")
}
