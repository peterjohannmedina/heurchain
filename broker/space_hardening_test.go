package main

// Regression tests for the five findings of the defensive review of the
// Common Agent Space backend. Everything here is synthetic and offline: a
// temp-file SQLite and miniredis.
// The tests assert the intended (positive) behaviour and the safe refusal of
// each fixed path; none of them reproduces an attack.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// Finding 1 — a mutation and its audit row commit together or not at all.
// ---------------------------------------------------------------------------

func TestSpaceHardeningAuditIsAtomic(t *testing.T) {
	f := newSpaceFixture(t)
	spaceID := f.createSpace(keyOwner, "audit")
	f.grant(keyOwner, "audit", f.keys[keyClaude], "writer")
	tid := f.openTicket(keyOwner, "audit", "audit ticket", "open-a")

	snapshot := func() [6]int {
		return [6]int{
			f.count(`SELECT COUNT(*) FROM space_tickets WHERE space_id=?`, spaceID),
			f.count(`SELECT COUNT(*) FROM space_events WHERE space_id=?`, spaceID),
			f.count(`SELECT COUNT(*) FROM space_mutations WHERE tenant_id='t1'`),
			f.count(`SELECT COUNT(*) FROM space_dropbox WHERE space_id=?`, spaceID),
			f.count(`SELECT COUNT(*) FROM space_members WHERE space_id=?`, spaceID),
			f.count(`SELECT COUNT(*) FROM audit_log WHERE tenant_id='t1' AND action LIKE 'space.%'`),
		}
	}
	revision := func() float64 {
		return num(sub(f.want(f.get(keyOwner, "/v1/spaces/audit/tickets/"+tid), 200, "").Body, "ticket")["revision"])
	}
	before := snapshot()

	// Synthetic audit-sink outage: only space audit inserts fail, and they fail
	// at statement level so the surrounding transaction stays usable. That is
	// exactly the case where a best-effort audit write would have let the
	// mutation commit without its row.
	if _, err := f.s.db.Exec(`CREATE TRIGGER space_audit_sink_down BEFORE INSERT ON audit_log
		WHEN NEW.action LIKE 'space.%' BEGIN SELECT RAISE(FAIL, 'synthetic audit sink outage'); END`); err != nil {
		t.Fatal(err)
	}
	writes := []struct {
		name, key, path string
		body            map[string]interface{}
	}{
		{"open", keyClaude, "/v1/spaces/audit/tickets", map[string]interface{}{"title": "during outage", "mutation_id": "out-open"}},
		{"reply", keyClaude, "/v1/spaces/audit/tickets/" + tid + "/replies", map[string]interface{}{"body": "during outage", "mutation_id": "out-reply"}},
		{"claim", keyClaude, "/v1/spaces/audit/tickets/" + tid + "/actions/claim", map[string]interface{}{"expected_revision": 1, "mutation_id": "out-claim"}},
		{"dropbox", keyClaude, "/v1/spaces/audit/dropbox", map[string]interface{}{"text": "during outage", "provenance": map[string]interface{}{"source_kind": "note"}, "mutation_id": "out-drop"}},
		{"member", keyOwner, "/v1/spaces/audit/members", map[string]interface{}{"key_id": f.keys[keyCodex], "role": "writer", "mutation_id": "out-member"}},
		{"disable", keyOwner, "/v1/spaces/audit/actions/disable", map[string]interface{}{"mutation_id": "out-disable"}},
		{"create", keyOwner, "/v1/spaces", map[string]interface{}{"slug": "audit-two", "mutation_id": "out-create"}},
	}
	for _, w := range writes {
		r := f.post(w.key, w.path, w.body)
		if r.Code != http.StatusInternalServerError {
			t.Fatalf("%s during audit outage: status %d, want 500: %s", w.name, r.Code, r.Raw)
		}
		if strings.Contains(string(r.Raw), "synthetic audit sink outage") || strings.Contains(string(r.Raw), "audit_log") {
			t.Fatalf("%s leaked internals to the client: %s", w.name, r.Raw)
		}
	}
	if after := snapshot(); after != before {
		t.Fatalf("state changed without an audit row: before %v after %v", before, after)
	}
	if revision() != 1 || f.count(`SELECT COUNT(*) FROM spaces WHERE tenant_id='t1'`) != 1 {
		t.Fatal("ticket revision or space inventory moved during the outage")
	}
	if f.want(f.get(keyOwner, "/v1/spaces/audit"), 200, "").Body["space"].(map[string]interface{})["status"] != "active" {
		t.Fatal("space was disabled without an audit row")
	}

	// Sink restored: the very same mutation ids now succeed exactly once.
	if _, err := f.s.db.Exec(`DROP TRIGGER space_audit_sink_down`); err != nil {
		t.Fatal(err)
	}
	claim := f.post(keyClaude, "/v1/spaces/audit/tickets/"+tid+"/actions/claim", map[string]interface{}{"expected_revision": 1, "mutation_id": "out-claim"})
	if f.want(claim, 200, ""); claim.Header.Get("X-HeurChain-Replayed") != "" {
		t.Fatal("first success after the outage was reported as a replay")
	}
	again := f.post(keyClaude, "/v1/spaces/audit/tickets/"+tid+"/actions/claim", map[string]interface{}{"expected_revision": 1, "mutation_id": "out-claim"})
	if f.want(again, 200, ""); again.Header.Get("X-HeurChain-Replayed") != "true" || !bytes.Equal(again.Raw, claim.Raw) {
		t.Fatal("retry after recovery did not replay the stored result")
	}
	if revision() != 2 || f.count(`SELECT COUNT(*) FROM space_events WHERE object_id=? AND kind='claimed'`, tid) != 1 {
		t.Fatal("claim did not apply exactly once")
	}
	after := snapshot()
	if after[1] != before[1]+1 || after[2] != before[2]+1 || after[5] != before[5]+1 {
		t.Fatalf("one mutation must add exactly one event, one receipt and one audit row: before %v after %v", before, after)
	}
	if f.count(`SELECT COUNT(*) FROM audit_log WHERE tenant_id='t1' AND action='space.ticket.claim' AND resource=? AND actor=?`, "ticket:"+tid, fmt.Sprint(f.keys[keyClaude])) != 1 {
		t.Fatal("the committed claim has no matching audit row")
	}
}

// ---------------------------------------------------------------------------
// Finding 2 — thread and activity reads are bounded and fully traversable.
// ---------------------------------------------------------------------------

func TestSpaceHardeningThreadPagination(t *testing.T) {
	f := newSpaceFixture(t)
	spaceID := f.createSpace(keyOwner, "long")
	otherID := f.createSpace(keyOwner, "short")
	tid := f.openTicket(keyOwner, "long", "long thread", "open-long")
	const replies = 450
	for i := 0; i < replies; i++ {
		if _, err := f.s.db.Exec(`INSERT INTO space_events (space_id, tenant_id, object_type, object_id, kind, actor_key_id, actor_label, body, evidence, payload, created_at)
			VALUES (?, 't1', 'ticket', ?, 'reply', 1, 'owner', ?, '[]', '{}', ?)`, spaceID, tid, fmt.Sprintf("synthetic reply %d", i), spaceNow()); err != nil {
			t.Fatal(err)
		}
	}
	total := replies + 1 // + opened

	// Default read: first page only, never the whole thread.
	first := f.want(f.get(keyOwner, "/v1/spaces/long/tickets/"+tid), 200, "")
	if n := len(first.Body["thread"].([]interface{})); n != spaceMaxPage || first.Body["thread_has_more"] != true || num(first.Body["thread_limit"]) != spaceMaxPage {
		t.Fatalf("default thread page = %d events (has_more=%v), want %d", n, first.Body["thread_has_more"], spaceMaxPage)
	}
	if sub(first.Body, "ticket")["id"] != tid {
		t.Fatal("ticket missing from a paged read")
	}
	// An oversized limit is clamped.
	if r := f.want(f.get(keyOwner, "/v1/spaces/long/tickets/"+tid+"?limit=100000"), 200, ""); len(r.Body["thread"].([]interface{})) != spaceMaxPage {
		t.Fatal("limit above the maximum was honoured")
	}

	// Complete traversal with a small page: every event once, in order.
	traverse := func(fetch func(cursor string) map[string]interface{}) []float64 {
		var seqs []float64
		cursor := ""
		for page := 0; page < 100; page++ {
			body := fetch(cursor)
			thread := body["thread"].([]interface{})
			if len(thread) > 64 {
				t.Fatalf("page of %d exceeds the requested limit", len(thread))
			}
			for _, e := range thread {
				seqs = append(seqs, num(e.(map[string]interface{})["seq"]))
			}
			cursor = body["thread_next_cursor"].(string)
			if body["thread_has_more"] != true {
				return seqs
			}
		}
		t.Fatal("thread traversal did not terminate")
		return nil
	}
	checkComplete := func(label string, seqs []float64) {
		if len(seqs) != total {
			t.Fatalf("%s: traversed %d events, thread has %d", label, len(seqs), total)
		}
		for i := 1; i < len(seqs); i++ {
			if seqs[i] <= seqs[i-1] {
				t.Fatalf("%s: thread out of order or duplicated at index %d", label, i)
			}
		}
	}
	httpSeqs := traverse(func(cursor string) map[string]interface{} {
		return f.want(f.get(keyOwner, "/v1/spaces/long/tickets/"+tid+"?limit=64&after="+cursor), 200, "").Body
	})
	checkComplete("http", httpSeqs)

	// The MCP tool pages the same way and yields the same sequence.
	ctx := context.Background()
	sess := mcpPrincipal{tenantID: "t1", apiKey: keyOwner}
	mcpSeqs := traverse(func(cursor string) map[string]interface{} {
		args := map[string]interface{}{"space": "long", "ticket": tid, "limit": 64}
		if cursor != "" {
			args["after"] = cursor
		}
		raw, _ := json.Marshal(args)
		out, err := f.s.invokeMCPTool(ctx, sess, "heurchain_ticket_get", raw)
		if err != nil {
			t.Fatalf("ticket_get over MCP: %v", err)
		}
		var body map[string]interface{}
		_ = json.Unmarshal(out, &body)
		return body
	})
	checkComplete("mcp", mcpSeqs)
	if fmt.Sprint(httpSeqs) != fmt.Sprint(mcpSeqs) {
		t.Fatal("MCP and HTTP thread traversals disagree")
	}

	// A cursor at the end returns an empty, stable page; cursors stay space-bound.
	end := encodeSpaceCursor(spaceID, int64(httpSeqs[len(httpSeqs)-1]))
	if r := f.want(f.get(keyOwner, "/v1/spaces/long/tickets/"+tid+"?after="+end), 200, ""); len(r.Body["thread"].([]interface{})) != 0 || r.Body["thread_has_more"] != false || r.Body["thread_next_cursor"] != end {
		t.Fatalf("end-of-thread page: %s", r.Raw)
	}
	f.want(f.get(keyOwner, "/v1/spaces/long/tickets/"+tid+"?after="+encodeSpaceCursor(otherID, 1)), 400, "different space")
	f.want(f.get(keyOwner, "/v1/spaces/long/tickets/"+tid+"?after=%21%21"), 400, "cursor")

	// A short thread is unaffected: one page, has_more false.
	shortTid := f.openTicket(keyOwner, "short", "short thread", "open-short")
	if r := f.want(f.get(keyOwner, "/v1/spaces/short/tickets/"+shortTid), 200, ""); len(r.Body["thread"].([]interface{})) != 1 || r.Body["thread_has_more"] != false {
		t.Fatalf("short thread: %s", r.Raw)
	}
}

func TestSpaceHardeningReplayHashKeepsExactIntegers(t *testing.T) {
	type claim struct {
		ExpectedRevision int64  `json:"expected_revision"`
		MutationID       string `json:"mutation_id"`
	}
	hash := func(body string) string {
		t.Helper()
		var req claim
		h, err := decodeSpaceBody([]byte(body), &req)
		if err != nil {
			t.Fatalf("decode %s: %v", body, err)
		}
		return h
	}
	// 2^53 and 2^53+1 are distinct int64 values that a float64 cannot tell apart.
	a := hash(`{"expected_revision":9007199254740992,"mutation_id":"m"}`)
	b := hash(`{"expected_revision":9007199254740993,"mutation_id":"m"}`)
	if a == b {
		t.Fatal("adjacent 64-bit integers produced the same replay hash")
	}
	if hash(`{"expected_revision":9223372036854775806,"mutation_id":"m"}`) == hash(`{"expected_revision":9223372036854775807,"mutation_id":"m"}`) {
		t.Fatal("adjacent integers at the top of the int64 range collided")
	}
	// Ordinary retries still match: key order, whitespace and mutation_id do not matter.
	if b != hash(`{ "mutation_id" : "other", "expected_revision" : 9007199254740993 }`) {
		t.Fatal("reordered retry no longer matches")
	}
	if hash(`{"expected_revision":2,"mutation_id":"m"}`) != hash(`{"expected_revision":2,"mutation_id":"m"}`) {
		t.Fatal("identical retry no longer matches")
	}
	// Nested values are canonicalised the same way.
	type drop struct {
		Text       string          `json:"text"`
		Provenance spaceProvenance `json:"provenance"`
		TicketIDs  []string        `json:"ticket_ids"`
		MutationID string          `json:"mutation_id"`
	}
	var d1, d2 drop
	h1, err1 := decodeSpaceBody([]byte(`{"text":"x","provenance":{"source_kind":"note","run_id":"r1"},"ticket_ids":["a","b"],"mutation_id":"m"}`), &d1)
	h2, err2 := decodeSpaceBody([]byte(`{"ticket_ids":["a","b"],"provenance":{"run_id":"r1","source_kind":"note"},"text":"x","mutation_id":"m"}`), &d2)
	if err1 != nil || err2 != nil || h1 != h2 {
		t.Fatalf("nested reorder: %v %v equal=%v", err1, err2, h1 == h2)
	}

	// End to end on a synthetic ticket whose revision sits beyond float64
	// precision: the exact value succeeds, the same mutation id with the
	// adjacent value is a conflict (never a replay of the earlier success),
	// and the identical retry replays.
	f := newSpaceFixture(t)
	f.createSpace(keyOwner, "ints")
	tid := f.openTicket(keyOwner, "ints", "big revision", "open-i")
	const big = int64(9007199254740993)
	if _, err := f.s.db.Exec(`UPDATE space_tickets SET revision = ? WHERE id = ?`, big, tid); err != nil {
		t.Fatal(err)
	}
	path := "/v1/spaces/ints/tickets/" + tid + "/actions/claim"
	post := func(body string) spaceResp {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set(f.s.config.Auth.APIKeyHeader, keyOwner)
		req.Header.Set(f.s.config.Auth.TenantHeader, "t1")
		rec := httptest.NewRecorder()
		f.s.tenantStatusGuard(f.s.rpmGuard(f.s.handleSpaces))(rec, req)
		out := spaceResp{Code: rec.Code, Raw: rec.Body.Bytes(), Header: rec.Header()}
		_ = json.Unmarshal(out.Raw, &out.Body)
		return out
	}
	// The adjacent (stale) value is rejected as a revision conflict and not recorded.
	f.want(post(`{"expected_revision":9007199254740992,"mutation_id":"big-1"}`), 409, "revision_conflict")
	first := f.want(post(`{"expected_revision":9007199254740993,"mutation_id":"big-1"}`), 200, "")
	if !strings.Contains(string(first.Raw), `"revision":9007199254740994`) {
		t.Fatalf("revision was not carried exactly: %s", first.Raw)
	}
	f.want(post(`{"expected_revision":9007199254740992,"mutation_id":"big-1"}`), 409, "mutation_conflict")
	again := f.want(post(`{ "mutation_id":"big-1", "expected_revision":9007199254740993 }`), 200, "")
	if again.Header.Get("X-HeurChain-Replayed") != "true" || !bytes.Equal(again.Raw, first.Raw) {
		t.Fatal("identical retry did not replay")
	}
	if f.count(`SELECT COUNT(*) FROM space_events WHERE object_id=? AND kind='claimed'`, tid) != 1 {
		t.Fatal("claim applied more than once")
	}
}
