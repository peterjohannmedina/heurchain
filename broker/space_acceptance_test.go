package main

// Independent acceptance checks for the Common Agent Space slice, written
// against the /v1/spaces contract. These cover
// edges space_test.go does not: idempotency scoping, replay re-authorization,
// cursor safety across tenants, a full role matrix, cross-space evidence and
// dropbox scoping, feed durability across a restart, evidence retention after
// decay/forget, disabled-space
// writes, and concurrent lost-acknowledgement retries.
//
// Everything runs offline on the newSpaceFixture harness (file SQLite +
// miniredis). Subtests are avoided on purpose: the fixture's helpers fail
// through the parent *testing.T.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// accDo sends a raw (pre-serialised) body through the production guard chain,
// optionally with a request context.
func accDo(f *spaceFixture, srv *Server, ctx context.Context, key, tenant, method, path, raw string) spaceResp {
	f.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(raw))
	if ctx != nil {
		req = req.WithContext(ctx)
	}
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

func accReplayed(r spaceResp) bool { return r.Header.Get("X-HeurChain-Replayed") == "true" }

// accSeqs extracts the seq list from an /events page.
func accSeqs(t *testing.T, r spaceResp) []float64 {
	t.Helper()
	evs, ok := r.Body["events"].([]interface{})
	if !ok {
		t.Fatalf("no events array: %s", r.Raw)
	}
	out := make([]float64, 0, len(evs))
	for _, e := range evs {
		out = append(out, num(e.(map[string]interface{})["seq"]))
	}
	return out
}

// ---------------------------------------------------------------------------
// 1. Idempotency edge cases
// ---------------------------------------------------------------------------

func TestSpaceAcceptanceIdempotencyEdges(t *testing.T) {
	f := newSpaceFixture(t)
	spaceID := f.createSpace(keyOwner, "idem")
	f.grant(keyOwner, "idem", f.keys[keyClaude], "writer")
	f.grant(keyOwner, "idem", f.keys[keyCodex], "writer")

	// (a) The same mutation_id from two different principals is two
	// independent writes, never a replay of the other principal's result.
	shared := map[string]interface{}{"title": "shared id", "body": "same body", "mutation_id": "m-shared"}
	a := f.want(f.post(keyClaude, "/v1/spaces/idem/tickets", shared), 201, "")
	b := f.want(f.post(keyCodex, "/v1/spaces/idem/tickets", shared), 201, "")
	if accReplayed(b) {
		t.Fatalf("codex's write was treated as a replay of claude's: %s", b.Raw)
	}
	ta, tb := sub(a.Body, "ticket"), sub(b.Body, "ticket")
	if ta["id"] == tb["id"] || sub(ta, "author")["label"] != "claude" || sub(tb, "author")["label"] != "codex" {
		t.Fatalf("cross-principal mutation ids not independent:\n%s\n%s", a.Raw, b.Raw)
	}
	if n := f.count(`SELECT COUNT(*) FROM space_tickets WHERE space_id=? AND title='shared id'`, spaceID); n != 2 {
		t.Fatalf("expected 2 tickets for two principals, got %d", n)
	}

	// (b) Same payload with reordered keys, extra whitespace and an
	// equivalent unicode escape replays the original response byte-for-byte.
	first := accDo(f, f.s, nil, keyClaude, "t1", http.MethodPost, "/v1/spaces/idem/tickets",
		`{"title":"order","body":"x","mutation_id":"m-order"}`)
	f.want(first, 201, "")
	second := accDo(f, f.s, nil, keyClaude, "t1", http.MethodPost, "/v1/spaces/idem/tickets",
		"{ \"mutation_id\" : \"m-order\",\n \"body\":\"x\", \"title\":\"ord\\u0065r\" }")
	f.want(second, 201, "")
	if !accReplayed(second) || !bytes.Equal(first.Raw, second.Raw) {
		t.Fatalf("reordered-key retry did not replay:\n%s\n%s", first.Raw, second.Raw)
	}
	if n := f.count(`SELECT COUNT(*) FROM space_tickets WHERE space_id=? AND title='order'`, spaceID); n != 1 {
		t.Fatalf("reordered-key retry created %d tickets", n)
	}

	// (c) Reusing a mutation_id against a different target (another ticket)
	// with an otherwise identical payload is a conflict, and writes nothing.
	t1 := f.openTicket(keyOwner, "idem", "target A", "open-A")
	t2 := f.openTicket(keyOwner, "idem", "target B", "open-B")
	reply := map[string]interface{}{"body": "same reply text", "mutation_id": "m-target"}
	f.want(f.post(keyClaude, "/v1/spaces/idem/tickets/"+t1+"/replies", reply), 201, "")
	c := f.want(f.post(keyClaude, "/v1/spaces/idem/tickets/"+t2+"/replies", reply), 409, "mutation_conflict")
	if c.Body["original_target"] != "ticket:"+t1 {
		t.Fatalf("conflict should name the original target: %s", c.Raw)
	}
	if n := f.count(`SELECT COUNT(*) FROM space_events WHERE object_id=? AND kind='reply'`, t2); n != 0 {
		t.Fatalf("conflicting mutation wrote %d replies to the second ticket", n)
	}
	// Reuse across spaces is a conflict too (receipts are per principal, not per space).
	f.createSpace(keyOwner, "idem2")
	f.grant(keyOwner, "idem2", f.keys[keyClaude], "writer")
	f.want(f.post(keyClaude, "/v1/spaces/idem2/tickets", map[string]interface{}{"title": "order", "body": "x", "mutation_id": "m-order"}), 409, "mutation_conflict")

	// (d) A failed attempt (409 revision_conflict) is not recorded: the
	// corrected retry under the same mutation_id applies, and is not a replay.
	stale := f.want(f.post(keyClaude, "/v1/spaces/idem/tickets/"+t1+"/actions/claim", map[string]interface{}{"expected_revision": 7, "mutation_id": "m-retry"}), 409, "revision_conflict")
	if num(stale.Body["revision"]) != 1 {
		t.Fatalf("conflict lacks current revision: %s", stale.Raw)
	}
	if n := f.count(`SELECT COUNT(*) FROM space_mutations WHERE mutation_id='m-retry'`); n != 0 {
		t.Fatalf("failed attempt left %d receipts", n)
	}
	ok := f.want(f.post(keyClaude, "/v1/spaces/idem/tickets/"+t1+"/actions/claim", map[string]interface{}{"expected_revision": 1, "mutation_id": "m-retry"}), 200, "")
	if accReplayed(ok) || num(sub(ok.Body, "ticket")["revision"]) != 2 {
		t.Fatalf("corrected retry: %s", ok.Raw)
	}

	// (e) A byte-identical request that failed on evidence (422) succeeds once
	// the evidence exists: failures are never cached as the receipt.
	late := map[string]interface{}{"body": "receipt attached", "evidence_refs": []string{"memory:late-receipt"}, "mutation_id": "m-late"}
	f.want(f.post(keyClaude, "/v1/spaces/idem/tickets/"+t1+"/replies", late), 422, "evidence_unavailable")
	if err := storeVec(context.Background(), f.rdb, "t1", storedVector{ID: "late-receipt", Embedding: []float32{1, 0}, Metadata: json.RawMessage(`{"text":"ok"}`), Text: "ok"}); err != nil {
		t.Fatal(err)
	}
	r1 := f.want(f.post(keyClaude, "/v1/spaces/idem/tickets/"+t1+"/replies", late), 201, "")
	if accReplayed(r1) {
		t.Fatal("first success after a failure was flagged as a replay")
	}
	r2 := f.want(f.post(keyClaude, "/v1/spaces/idem/tickets/"+t1+"/replies", late), 201, "")
	if !accReplayed(r2) || !bytes.Equal(r1.Raw, r2.Raw) {
		t.Fatalf("second success was not a replay:\n%s\n%s", r1.Raw, r2.Raw)
	}

	// Observation (not asserted): an explicit default ([] / 0) and an omitted
	// field hash differently, so a client that adds defaults on retry conflicts.
	f.want(f.post(keyClaude, "/v1/spaces/idem/tickets/"+t2+"/replies", map[string]interface{}{"body": "defaults", "mutation_id": "m-defaults"}), 201, "")
	if r := f.post(keyClaude, "/v1/spaces/idem/tickets/"+t2+"/replies", map[string]interface{}{"body": "defaults", "evidence_refs": []string{}, "mutation_id": "m-defaults"}); r.Code != 201 {
		t.Logf("OBSERVATION: omitted vs explicit empty evidence_refs under one mutation_id -> %d %s", r.Code, bytes.TrimSpace(r.Raw))
	}
}

// ---------------------------------------------------------------------------
// 1b. Replay re-authorizes before returning the stored receipt.
// ---------------------------------------------------------------------------

func TestSpaceAcceptanceReplayReauthorizes(t *testing.T) {
	f := newSpaceFixture(t)
	f.createSpace(keyOwner, "reauth")
	claude := f.keys[keyClaude]
	f.grant(keyOwner, "reauth", claude, "writer")
	tid := f.openTicket(keyOwner, "reauth", "reauth", "open-reauth")
	req := map[string]interface{}{"body": "next step", "mutation_id": "m-reauth"}
	orig := f.want(f.post(keyClaude, "/v1/spaces/reauth/tickets/"+tid+"/replies", req), 201, "")

	f.want(f.post(keyOwner, "/v1/spaces/reauth/members", map[string]interface{}{"key_id": claude, "role": "", "mutation_id": "revoke"}), 200, "")
	if r := f.post(keyClaude, "/v1/spaces/reauth/tickets/"+tid+"/replies", req); r.Code != 404 || accReplayed(r) {
		t.Fatalf("revoked principal got a replay instead of 404: %d %s", r.Code, r.Raw)
	}
	f.grant(keyOwner, "reauth", claude, "reader")
	if r := f.post(keyClaude, "/v1/spaces/reauth/tickets/"+tid+"/replies", req); r.Code != 403 || accReplayed(r) {
		t.Fatalf("downgraded principal got a replay instead of 403: %d %s", r.Code, r.Raw)
	}
	f.grant(keyOwner, "reauth", claude, "writer")
	r := f.want(f.post(keyClaude, "/v1/spaces/reauth/tickets/"+tid+"/replies", req), 201, "")
	if !accReplayed(r) || !bytes.Equal(r.Raw, orig.Raw) {
		t.Fatalf("restored principal should replay the original:\n%s\n%s", orig.Raw, r.Raw)
	}
	if n := f.count(`SELECT COUNT(*) FROM space_events WHERE object_id=? AND kind='reply'`, tid); n != 1 {
		t.Fatalf("replies = %d, want 1", n)
	}
}

// ---------------------------------------------------------------------------
// 2. Event-cursor safety
// ---------------------------------------------------------------------------

func TestSpaceAcceptanceEventCursorSafety(t *testing.T) {
	f := newSpaceFixture(t)
	t1Space := f.createSpace(keyOwner, "feed")
	f.openTicket(keyOwner, "feed", "one", "o1")
	f.openTicket(keyOwner, "feed", "two", "o2")

	page := f.want(f.get(keyOwner, "/v1/spaces/feed/events?limit=200"), 200, "")
	all := accSeqs(t, page)
	if len(all) < 3 || page.Body["has_more"] != false {
		t.Fatalf("unexpected feed: %s", page.Raw)
	}
	tailCursor := page.Body["next_cursor"].(string)
	firstCursor := f.want(f.get(keyOwner, "/v1/spaces/feed/events?limit=1"), 200, "").Body["next_cursor"].(string)

	// The same slug in another tenant is a different space (tenant-unique slugs).
	t2Create := f.do(f.s, keyIntruder, "t2", http.MethodPost, "/v1/spaces", map[string]interface{}{"slug": "feed", "mutation_id": "t2-create"})
	f.want(t2Create, 201, "")
	t2Space := sub(t2Create.Body, "space")["id"].(string)
	if t2Space == t1Space {
		t.Fatal("tenants share a space id")
	}

	// t1's cursors presented by t2 against its own same-slug space: rejected.
	for _, c := range []string{firstCursor, tailCursor} {
		r := f.do(f.s, keyIntruder, "t2", http.MethodGet, "/v1/spaces/feed/events?after="+c, nil)
		if r.Code != 400 {
			t.Fatalf("t2 reused t1 cursor: %d %s", r.Code, r.Raw)
		}
		if bytes.Contains(r.Raw, []byte(t1Space)) {
			t.Fatalf("rejection leaked the t1 space id: %s", r.Raw)
		}
	}
	// t2 against t1's space id (with or without t1's cursor): 404.
	f.want(f.do(f.s, keyIntruder, "t2", http.MethodGet, "/v1/spaces/"+t1Space+"/events?after="+firstCursor, nil), 404, "")
	f.want(f.do(f.s, keyIntruder, "t2", http.MethodGet, "/v1/spaces/"+t1Space+"/events", nil), 404, "")
	// A forged cursor re-bound to t2's own space reads only t2's events.
	forged := base64.RawURLEncoding.EncodeToString([]byte(t2Space + ":0"))
	r := f.want(f.do(f.s, keyIntruder, "t2", http.MethodGet, "/v1/spaces/feed/events?after="+forged+"&limit=200", nil), 200, "")
	for _, e := range r.Body["events"].([]interface{}) {
		if e.(map[string]interface{})["space_id"] != t2Space {
			t.Fatalf("t2 feed contains a foreign event: %s", r.Raw)
		}
	}

	// Cursor at the last seq: empty page, has_more=false, stable next_cursor.
	for i := 0; i < 2; i++ {
		tail := f.want(f.get(keyOwner, "/v1/spaces/feed/events?after="+tailCursor), 200, "")
		if len(accSeqs(t, tail)) != 0 || tail.Body["has_more"] != false || tail.Body["next_cursor"] != tailCursor {
			t.Fatalf("tail page not empty/stable: %s", tail.Raw)
		}
	}
	// A cursor past the end (forged high seq for this space) is also empty and stable.
	high := base64.RawURLEncoding.EncodeToString([]byte(t1Space + ":999999"))
	if hp := f.want(f.get(keyOwner, "/v1/spaces/feed/events?after="+high), 200, ""); len(accSeqs(t, hp)) != 0 || hp.Body["next_cursor"] != high {
		t.Fatalf("past-end cursor: %s", hp.Raw)
	}
	// A new event after the tail appears exactly once from the saved cursor.
	f.openTicket(keyOwner, "feed", "three", "o3")
	next := f.want(f.get(keyOwner, "/v1/spaces/feed/events?after="+tailCursor), 200, "")
	got := accSeqs(t, next)
	if len(got) != 1 || got[0] <= all[len(all)-1] {
		t.Fatalf("expected exactly one newer event: %s", next.Raw)
	}
	// Malformed cursors: negative seq, missing separator.
	f.want(f.get(keyOwner, "/v1/spaces/feed/events?after="+base64.RawURLEncoding.EncodeToString([]byte(t1Space+":-1"))), 400, "cursor")
	f.want(f.get(keyOwner, "/v1/spaces/feed/events?after="+base64.RawURLEncoding.EncodeToString([]byte(t1Space))), 400, "cursor")
}

// ---------------------------------------------------------------------------
// 3. Membership / role matrix
// ---------------------------------------------------------------------------

func TestSpaceAcceptanceRoleMatrix(t *testing.T) {
	f := newSpaceFixture(t)
	f.createSpace(keyOwner, "matrix")
	roles := []struct{ name, key string }{
		{"reader", "key-m-reader"}, {"writer", "key-m-writer"}, {"admin", "key-m-admin"}, {"nonmember", keyBystander},
	}
	for _, r := range roles[:3] {
		id := f.addKey(r.key, "t1", "m-"+r.name, "tenant")
		f.grant(keyOwner, "matrix", id, r.name)
	}
	other := f.addKey("key-m-other", "t1", "m-other", "tenant")
	f.grant(keyOwner, "matrix", other, "writer")
	grantTarget := f.addKey("key-m-target", "t1", "m-target", "tenant")

	seq := 0
	mid := func() string { seq++; return fmt.Sprintf("mx-%d", seq) }
	base := "/v1/spaces/matrix/tickets/"
	fresh := func() string { return f.openTicket(keyOwner, "matrix", "matrix ticket", mid()) }
	claimedBy := func(keyID int64) string { // revision 2, owned by keyID
		tid := fresh()
		f.want(f.post(keyOwner, base+tid+"/actions/assign", map[string]interface{}{"expected_revision": 1, "assignee_key_id": keyID, "mutation_id": mid()}), 200, "")
		return tid
	}
	closedBy := func(keyID int64) string { // revision 3, closed, owned by keyID
		tid := claimedBy(keyID)
		f.want(f.post(keyOwner, base+tid+"/actions/close", map[string]interface{}{"expected_revision": 2, "resolution_code": "not_planned", "summary": "setup", "mutation_id": mid()}), 200, "")
		return tid
	}
	ownable := func(role string) int64 { // readers and non-members can never own a ticket
		if role == "reader" || role == "nonmember" {
			return other
		}
		return f.keys["key-m-"+role]
	}

	type cell = map[string]int
	cases := []struct {
		name string
		want cell
		run  func(role, key string) spaceResp
	}{
		{"open", cell{"reader": 403, "writer": 201, "admin": 201, "nonmember": 404}, func(role, key string) spaceResp {
			return f.post(key, "/v1/spaces/matrix/tickets", map[string]interface{}{"title": "by " + role, "mutation_id": mid()})
		}},
		{"reply", cell{"reader": 403, "writer": 201, "admin": 201, "nonmember": 404}, func(role, key string) spaceResp {
			return f.post(key, base+fresh()+"/replies", map[string]interface{}{"body": "hi", "mutation_id": mid()})
		}},
		{"claim", cell{"reader": 403, "writer": 200, "admin": 200, "nonmember": 404}, func(role, key string) spaceResp {
			return f.post(key, base+fresh()+"/actions/claim", map[string]interface{}{"expected_revision": 1, "mutation_id": mid()})
		}},
		{"assign", cell{"reader": 403, "writer": 403, "admin": 200, "nonmember": 404}, func(role, key string) spaceResp {
			return f.post(key, base+fresh()+"/actions/assign", map[string]interface{}{"expected_revision": 1, "assignee_key_id": other, "mutation_id": mid()})
		}},
		{"close(own)", cell{"reader": 403, "writer": 200, "admin": 200, "nonmember": 404}, func(role, key string) spaceResp {
			return f.post(key, base+claimedBy(ownable(role))+"/actions/close", map[string]interface{}{"expected_revision": 2, "resolution_code": "not_planned", "summary": "done", "mutation_id": mid()})
		}},
		{"close(other's)", cell{"reader": 403, "writer": 403, "admin": 200, "nonmember": 404}, func(role, key string) spaceResp {
			return f.post(key, base+claimedBy(other)+"/actions/close", map[string]interface{}{"expected_revision": 2, "resolution_code": "not_planned", "summary": "done", "mutation_id": mid()})
		}},
		{"close(unowned)", cell{"reader": 403, "writer": 403, "admin": 200, "nonmember": 404}, func(role, key string) spaceResp {
			return f.post(key, base+fresh()+"/actions/close", map[string]interface{}{"expected_revision": 1, "resolution_code": "not_planned", "summary": "done", "mutation_id": mid()})
		}},
		{"reopen(own)", cell{"reader": 403, "writer": 200, "admin": 200, "nonmember": 404}, func(role, key string) spaceResp {
			return f.post(key, base+closedBy(ownable(role))+"/actions/reopen", map[string]interface{}{"expected_revision": 3, "reason": "recurred", "mutation_id": mid()})
		}},
		{"reopen(other's)", cell{"reader": 403, "writer": 403, "admin": 200, "nonmember": 404}, func(role, key string) spaceResp {
			return f.post(key, base+closedBy(other)+"/actions/reopen", map[string]interface{}{"expected_revision": 3, "reason": "recurred", "mutation_id": mid()})
		}},
		{"dropbox post", cell{"reader": 403, "writer": 201, "admin": 201, "nonmember": 404}, func(role, key string) spaceResp {
			return f.post(key, "/v1/spaces/matrix/dropbox", map[string]interface{}{"text": "note", "provenance": map[string]interface{}{"source_kind": "note"}, "mutation_id": mid()})
		}},
		{"members POST", cell{"reader": 403, "writer": 403, "admin": 200, "nonmember": 404}, func(role, key string) spaceResp {
			return f.post(key, "/v1/spaces/matrix/members", map[string]interface{}{"key_id": grantTarget, "role": "reader", "mutation_id": mid()})
		}},
		{"members GET", cell{"reader": 200, "writer": 200, "admin": 200, "nonmember": 404}, func(role, key string) spaceResp {
			return f.get(key, "/v1/spaces/matrix/members")
		}},
		{"ticket GET", cell{"reader": 200, "writer": 200, "admin": 200, "nonmember": 404}, func(role, key string) spaceResp {
			return f.get(key, base+fresh())
		}},
		{"events GET", cell{"reader": 200, "writer": 200, "admin": 200, "nonmember": 404}, func(role, key string) spaceResp {
			return f.get(key, "/v1/spaces/matrix/events?limit=1")
		}},
		{"dropbox GET", cell{"reader": 200, "writer": 200, "admin": 200, "nonmember": 404}, func(role, key string) spaceResp {
			return f.get(key, "/v1/spaces/matrix/dropbox?limit=1")
		}},
		{"disable", cell{"reader": 403, "writer": 403, "admin": 200, "nonmember": 404}, func(role, key string) spaceResp {
			r := f.post(key, "/v1/spaces/matrix/actions/disable", map[string]interface{}{"mutation_id": mid()})
			if r.Code == 200 { // restore for the next row
				f.want(f.post(keyOwner, "/v1/spaces/matrix/actions/enable", map[string]interface{}{"mutation_id": mid()}), 200, "")
			}
			return r
		}},
		{"enable", cell{"reader": 403, "writer": 403, "admin": 200, "nonmember": 404}, func(role, key string) spaceResp {
			f.want(f.post(keyOwner, "/v1/spaces/matrix/actions/disable", map[string]interface{}{"mutation_id": mid()}), 200, "")
			r := f.post(key, "/v1/spaces/matrix/actions/enable", map[string]interface{}{"mutation_id": mid()})
			if r.Code != 200 {
				f.want(f.post(keyOwner, "/v1/spaces/matrix/actions/enable", map[string]interface{}{"mutation_id": mid()}), 200, "")
			}
			return r
		}},
	}
	for _, c := range cases {
		for _, r := range roles {
			got := c.run(r.name, r.key)
			if got.Code != c.want[r.name] {
				t.Errorf("%-16s as %-9s: status %d, want %d: %s", c.name, r.name, got.Code, c.want[r.name], bytes.TrimSpace(got.Raw))
			}
		}
	}
}

// ---------------------------------------------------------------------------
// 4. Dropbox and cross-space scoping within one tenant
// ---------------------------------------------------------------------------

func TestSpaceAcceptanceDropboxScope(t *testing.T) {
	f := newSpaceFixture(t)
	alphaID := f.createSpace(keyOwner, "alpha")
	f.createSpace(keyOwner, "beta")
	claude := f.keys[keyClaude]
	f.grant(keyOwner, "alpha", claude, "writer")
	f.grant(keyOwner, "beta", claude, "writer")
	f.grant(keyOwner, "beta", f.keys[keyViewer], "writer") // capped to reader

	betaEntry := sub(f.want(f.post(keyClaude, "/v1/spaces/beta/dropbox", map[string]interface{}{
		"title": "beta secret", "text": "only beta members", "provenance": map[string]interface{}{"source_kind": "finding"}, "mutation_id": "b-drop"}), 201, "").Body, "entry")["id"].(string)
	betaTicket := f.openTicket(keyClaude, "beta", "beta ticket", "b-open")
	alphaTicket := f.openTicket(keyClaude, "alpha", "alpha ticket", "a-open")

	alphaEvents := f.count(`SELECT COUNT(*) FROM space_events WHERE space_id=?`, alphaID)
	// Cross-space references from alpha are rejected even though claude can read beta.
	f.want(f.post(keyClaude, "/v1/spaces/alpha/dropbox", map[string]interface{}{"text": "x", "provenance": map[string]interface{}{"source_kind": "note"}, "evidence_refs": []string{"dropbox:" + betaEntry}, "mutation_id": "a-x1"}), 422, "evidence_unavailable")
	f.want(f.post(keyClaude, "/v1/spaces/alpha/dropbox", map[string]interface{}{"text": "x", "provenance": map[string]interface{}{"source_kind": "note"}, "ticket_ids": []string{betaTicket}, "mutation_id": "a-x2"}), 422, "ticket_not_in_space")
	f.want(f.post(keyClaude, "/v1/spaces/alpha/tickets/"+alphaTicket+"/replies", map[string]interface{}{"body": "x", "evidence_refs": []string{"ticket:" + betaTicket}, "mutation_id": "a-x3"}), 422, "evidence_unavailable")
	f.want(f.post(keyClaude, "/v1/spaces/alpha/tickets/"+alphaTicket+"/actions/claim", map[string]interface{}{"expected_revision": 1, "mutation_id": "a-claim"}), 200, "")
	f.want(f.post(keyClaude, "/v1/spaces/alpha/tickets/"+alphaTicket+"/actions/close", map[string]interface{}{"expected_revision": 2, "resolution_code": "duplicate", "evidence_refs": []string{"ticket:" + betaTicket}, "mutation_id": "a-dup"}), 422, "")
	if n := f.count(`SELECT COUNT(*) FROM space_dropbox WHERE space_id=?`, alphaID); n != 0 {
		t.Fatalf("rejected posts left %d alpha dropbox rows", n)
	}
	if n := f.count(`SELECT COUNT(*) FROM space_events WHERE space_id=?`, alphaID); n != alphaEvents+1 { // +1 claim
		t.Fatalf("rejected writes appended events: %d -> %d", alphaEvents, n)
	}

	// Direct reads of beta objects through the alpha route: 404.
	f.want(f.get(keyClaude, "/v1/spaces/alpha/dropbox/"+betaEntry), 404, "")
	f.want(f.get(keyClaude, "/v1/spaces/alpha/tickets/"+betaTicket), 404, "")
	f.want(f.post(keyClaude, "/v1/spaces/alpha/tickets/"+betaTicket+"/replies", map[string]interface{}{"body": "x", "mutation_id": "a-x4"}), 404, "")
	f.want(f.post(keyClaude, "/v1/spaces/alpha/tickets/"+betaTicket+"/actions/claim", map[string]interface{}{"expected_revision": 1, "mutation_id": "a-x5"}), 404, "")
	// Visible to members only.
	f.want(f.get(keyClaude, "/v1/spaces/beta/dropbox/"+betaEntry), 200, "")
	f.want(f.get(keyViewer, "/v1/spaces/beta/dropbox/"+betaEntry), 200, "")
	f.want(f.post(keyViewer, "/v1/spaces/beta/dropbox", map[string]interface{}{"text": "x", "provenance": map[string]interface{}{"source_kind": "note"}, "mutation_id": "v-x"}), 403, "read-only")
	f.want(f.get(keyBystander, "/v1/spaces/beta/dropbox/"+betaEntry), 404, "")
	f.want(f.get(keyBystander, "/v1/spaces/beta/dropbox"), 404, "")
	f.want(f.get(keyOwner, "/v1/spaces/beta/dropbox/"+betaEntry), 200, "")
	f.want(f.do(f.s, keyIntruder, "t2", http.MethodGet, "/v1/spaces/beta/dropbox/"+betaEntry, nil), 404, "")
	// Another tenant cannot cite this tenant's dropbox entry from its own space.
	f.want(f.do(f.s, keyIntruder, "t2", http.MethodPost, "/v1/spaces", map[string]interface{}{"slug": "beta", "mutation_id": "t2-beta"}), 201, "")
	f.want(f.do(f.s, keyIntruder, "t2", http.MethodPost, "/v1/spaces/beta/dropbox", map[string]interface{}{"text": "x", "provenance": map[string]interface{}{"source_kind": "note"}, "evidence_refs": []string{"dropbox:" + betaEntry}, "mutation_id": "t2-x"}), 422, "evidence_unavailable")
	// Revocation hides the entry on the next request.
	f.want(f.post(keyOwner, "/v1/spaces/beta/members", map[string]interface{}{"key_id": claude, "role": "", "mutation_id": "revoke-claude"}), 200, "")
	f.want(f.get(keyClaude, "/v1/spaces/beta/dropbox/"+betaEntry), 404, "")
	f.want(f.get(keyClaude, "/v1/spaces/beta/dropbox"), 404, "")
}

// ---------------------------------------------------------------------------
// 5. Durability: the whole feed reads back identically after a restart
// ---------------------------------------------------------------------------

func TestSpaceAcceptanceFeedDurability(t *testing.T) {
	f := newSpaceFixture(t)
	f.createSpace(keyOwner, "durable")
	f.grant(keyOwner, "durable", f.keys[keyClaude], "writer")
	f.grant(keyOwner, "durable", f.keys[keyCodex], "writer")
	entry := sub(f.want(f.post(keyCodex, "/v1/spaces/durable/dropbox", map[string]interface{}{"text": "finding", "provenance": map[string]interface{}{"source_kind": "finding", "agent_id": "codex"}, "mutation_id": "d-drop"}), 201, "").Body, "entry")["id"].(string)
	tid := f.openTicket(keyCodex, "durable", "handoff", "d-open")
	f.want(f.post(keyClaude, "/v1/spaces/durable/tickets/"+tid+"/actions/claim", map[string]interface{}{"expected_revision": 1, "mutation_id": "d-claim"}), 200, "")
	replyReq := map[string]interface{}{"body": "next step", "mutation_id": "d-reply"}
	reply := f.want(f.post(keyClaude, "/v1/spaces/durable/tickets/"+tid+"/replies", replyReq), 201, "")
	f.want(f.post(keyClaude, "/v1/spaces/durable/tickets/"+tid+"/actions/close", map[string]interface{}{"expected_revision": 2, "resolution_code": "resolved", "summary": "ok", "evidence_refs": []string{"dropbox:" + entry}, "mutation_id": "d-close"}), 200, "")
	f.want(f.post(keyClaude, "/v1/spaces/durable/tickets/"+tid+"/actions/reopen", map[string]interface{}{"expected_revision": 3, "reason": "recurred", "mutation_id": "d-reopen"}), 200, "")

	before := f.want(f.get(keyCodex, "/v1/spaces/durable/events?limit=200"), 200, "")

	db2 := openSpaceDB(t, f.dbPath)
	s2 := &Server{db: db2, rdb: f.rdb, config: f.s.config}
	after := f.want(f.do(s2, keyCodex, "t1", http.MethodGet, "/v1/spaces/durable/events?limit=200", nil), 200, "")
	if !bytes.Equal(before.Raw, after.Raw) {
		t.Fatalf("feed differs after restart:\n%s\n%s", before.Raw, after.Raw)
	}
	// Paging on the restarted server yields the same seqs with no gaps or duplicates.
	want := accSeqs(t, before)
	var paged []float64
	cursor := ""
	for i := 0; i < 50; i++ {
		p := f.want(f.do(s2, keyCodex, "t1", http.MethodGet, "/v1/spaces/durable/events?limit=3&after="+cursor, nil), 200, "")
		paged = append(paged, accSeqs(t, p)...)
		cursor = p.Body["next_cursor"].(string)
		if p.Body["has_more"] != true {
			break
		}
	}
	if fmt.Sprint(paged) != fmt.Sprint(want) {
		t.Fatalf("paged seqs after restart %v, want %v", paged, want)
	}
	// Idempotency receipts survive the restart: the lost-ack retry replays.
	rr := f.want(f.do(s2, keyClaude, "t1", http.MethodPost, "/v1/spaces/durable/tickets/"+tid+"/replies", replyReq), 201, "")
	if !accReplayed(rr) || !bytes.Equal(rr.Raw, reply.Raw) {
		t.Fatalf("reply retry after restart did not replay:\n%s\n%s", reply.Raw, rr.Raw)
	}
	if n := f.count(`SELECT COUNT(*) FROM space_events WHERE object_id=? AND kind='reply'`, tid); n != 1 {
		t.Fatalf("replies after restart retry = %d, want 1", n)
	}
	// A write on the restarted server continues the sequence and is visible to both.
	f.want(f.do(s2, keyClaude, "t1", http.MethodPost, "/v1/spaces/durable/tickets/"+tid+"/replies", map[string]interface{}{"body": "post-restart", "mutation_id": "d-reply-2"}), 201, "")
	tail := f.want(f.get(keyCodex, "/v1/spaces/durable/events?after="+before.Body["next_cursor"].(string)), 200, "")
	if got := accSeqs(t, tail); len(got) != 1 || got[0] <= want[len(want)-1] {
		t.Fatalf("post-restart event not appended after the saved cursor: %s", tail.Raw)
	}
}

// ---------------------------------------------------------------------------
// 6. Read-only credential path
// ---------------------------------------------------------------------------

func TestSpaceAcceptanceEvidenceRetention(t *testing.T) {
	f := newSpaceFixture(t)
	ctx := context.Background()
	f.createSpace(keyOwner, "keep")
	f.grant(keyOwner, "keep", f.keys[keyClaude], "writer")
	if err := storeVec(ctx, f.rdb, "t1", storedVector{ID: "rcpt", Embedding: []float32{1, 0}, Metadata: json.RawMessage(`{"text":"tests ok"}`), Text: "tests ok"}); err != nil {
		t.Fatal(err)
	}
	tid := f.openTicket(keyOwner, "keep", "kept", "k-open")
	f.want(f.post(keyClaude, "/v1/spaces/keep/tickets/"+tid+"/actions/claim", map[string]interface{}{"expected_revision": 1, "mutation_id": "k-claim"}), 200, "")
	f.want(f.post(keyClaude, "/v1/spaces/keep/tickets/"+tid+"/actions/close", map[string]interface{}{"expected_revision": 2, "resolution_code": "resolved", "summary": "verified", "evidence_refs": []string{"memory:rcpt"}, "mutation_id": "k-close"}), 200, "")
	snapshot := f.want(f.get(keyOwner, "/v1/spaces/keep/tickets/"+tid), 200, "")

	// Memory decay: the consolidation worker MOVES vec -> vault.
	fields, err := f.rdb.HGetAll(ctx, vecKey("t1", "rcpt")).Result()
	if err != nil || len(fields) == 0 {
		t.Fatalf("seeded memory missing: %v", err)
	}
	vals := []interface{}{}
	for k, v := range fields {
		vals = append(vals, k, v)
	}
	if err := f.rdb.HSet(ctx, memoryVaultKey("t1", "rcpt"), vals...).Err(); err != nil {
		t.Fatal(err)
	}
	f.rdb.Del(ctx, vecKey("t1", "rcpt"))
	f.rdb.SRem(ctx, vecSetKey("t1"), "rcpt")
	if r := f.want(f.get(keyOwner, "/v1/spaces/keep/tickets/"+tid), 200, ""); !bytes.Equal(r.Raw, snapshot.Raw) {
		t.Fatalf("memory decay changed the ticket:\n%s\n%s", snapshot.Raw, r.Raw)
	}
	// An archived (decayed) memory is still acceptable evidence.
	t2 := f.openTicket(keyOwner, "keep", "second", "k-open-2")
	f.want(f.post(keyOwner, "/v1/spaces/keep/tickets/"+t2+"/actions/close", map[string]interface{}{"expected_revision": 1, "resolution_code": "resolved", "evidence_refs": []string{"memory:rcpt"}, "mutation_id": "k-close-2"}), 200, "")

	// Forget: new citations are refused, but history is not suppressed.
	if err := f.rdb.Set(ctx, memoryTombstoneKey("t1", "rcpt"), "1", 0).Err(); err != nil {
		t.Fatal(err)
	}
	f.want(f.post(keyClaude, "/v1/spaces/keep/tickets/"+tid+"/replies", map[string]interface{}{"body": "cite", "evidence_refs": []string{"memory:rcpt"}, "mutation_id": "k-cite"}), 422, "evidence_unavailable")
	after := f.want(f.get(keyOwner, "/v1/spaces/keep/tickets/"+tid), 200, "")
	if !bytes.Equal(after.Raw, snapshot.Raw) {
		t.Fatalf("forgetting the evidence rewrote the ticket:\n%s\n%s", snapshot.Raw, after.Raw)
	}
	res := sub(sub(after.Body, "ticket"), "resolution")
	if fmt.Sprint(res["evidence_refs"]) != "[memory:rcpt]" || sub(after.Body, "ticket")["state"] != "closed" {
		t.Fatalf("resolution evidence suppressed after forget: %s", after.Raw)
	}
	// Record whether any marker exists for an unavailable reference.
	if !bytes.Contains(after.Raw, []byte("unavailable")) {
		t.Logf("OBSERVATION: ticket GET after the cited memory was forgotten carries no availability marker for memory:rcpt (refs are bare strings)")
	}
	// Retention: closed tickets stay listed.
	if r := f.want(f.get(keyOwner, "/v1/spaces/keep/tickets?state=closed"), 200, ""); num(r.Body["count"]) != 2 {
		t.Fatalf("closed tickets not browsable: %s", r.Raw)
	}
}

// ---------------------------------------------------------------------------
// 7b. Disabled space: history readable, every write path blocked
// ---------------------------------------------------------------------------

func TestSpaceAcceptanceDisabledSpaceWrites(t *testing.T) {
	f := newSpaceFixture(t)
	spaceID := f.createSpace(keyOwner, "off")
	f.grant(keyOwner, "off", f.keys[keyClaude], "writer")
	tid := f.openTicket(keyOwner, "off", "pre-disable", "off-open")
	replyReq := map[string]interface{}{"body": "before", "mutation_id": "off-reply"}
	f.want(f.post(keyClaude, "/v1/spaces/off/tickets/"+tid+"/replies", replyReq), 201, "")
	f.want(f.post(keyClaude, "/v1/spaces/off/actions/disable", map[string]interface{}{"mutation_id": "c-dis"}), 403, "")
	f.want(f.post(keyOwner, "/v1/spaces/off/actions/disable", map[string]interface{}{"mutation_id": "off-dis"}), 200, "")
	events := f.count(`SELECT COUNT(*) FROM space_events WHERE space_id=?`, spaceID)

	f.want(f.post(keyClaude, "/v1/spaces/off/tickets/"+tid+"/replies", map[string]interface{}{"body": "x", "mutation_id": "off-r2"}), 409, "space_disabled")
	f.want(f.post(keyClaude, "/v1/spaces/off/tickets/"+tid+"/actions/claim", map[string]interface{}{"expected_revision": 1, "mutation_id": "off-c"}), 409, "space_disabled")
	f.want(f.post(keyOwner, "/v1/spaces/off/tickets/"+tid+"/actions/close", map[string]interface{}{"expected_revision": 1, "resolution_code": "not_planned", "summary": "x", "mutation_id": "off-cl"}), 409, "space_disabled")
	f.want(f.post(keyClaude, "/v1/spaces/off/dropbox", map[string]interface{}{"text": "x", "provenance": map[string]interface{}{"source_kind": "note"}, "mutation_id": "off-d"}), 409, "space_disabled")
	if n := f.count(`SELECT COUNT(*) FROM space_events WHERE space_id=?`, spaceID); n != events {
		t.Fatalf("disabled space accepted writes: events %d -> %d", events, n)
	}
	// Reads still work for members.
	if r := f.want(f.get(keyClaude, "/v1/spaces/off"), 200, ""); sub(r.Body, "space")["status"] != "disabled" {
		t.Fatalf("resolve on disabled space: %s", r.Raw)
	}
	f.want(f.get(keyClaude, "/v1/spaces/off/tickets/"+tid), 200, "")
	f.want(f.get(keyClaude, "/v1/spaces/off/events"), 200, "")
	f.want(f.get(keyClaude, "/v1/spaces/off/dropbox"), 200, "")
	// Behaviour notes (logged, not asserted): replay of a pre-disable write, and
	// membership changes while disabled.
	if r := f.post(keyClaude, "/v1/spaces/off/tickets/"+tid+"/replies", replyReq); r.Code != 201 {
		t.Logf("OBSERVATION: replay of a pre-disable reply while disabled -> %d %s", r.Code, bytes.TrimSpace(r.Raw))
	}
	if r := f.post(keyOwner, "/v1/spaces/off/members", map[string]interface{}{"key_id": f.keys[keyCodex], "role": "writer", "mutation_id": "off-grant"}); r.Code == 200 {
		t.Logf("OBSERVATION: membership grants are accepted while the space is disabled")
	}
}

// ---------------------------------------------------------------------------
// 7c. Lost acknowledgements under concurrency: N identical retries, one write
// ---------------------------------------------------------------------------

func TestSpaceAcceptanceConcurrentRetrySameMutation(t *testing.T) {
	f := newSpaceFixture(t)
	spaceID := f.createSpace(keyOwner, "retry")
	f.grant(keyOwner, "retry", f.keys[keyClaude], "writer")
	tid := f.openTicket(keyOwner, "retry", "retry", "r-open")
	const n = 8
	type job struct {
		name string
		path string
		body map[string]interface{}
		sql  string
	}
	jobs := []job{
		{"open", "/v1/spaces/retry/tickets", map[string]interface{}{"title": "once", "mutation_id": "cr-open"}, `SELECT COUNT(*) FROM space_tickets WHERE space_id='` + spaceID + `' AND title='once'`},
		{"reply", "/v1/spaces/retry/tickets/" + tid + "/replies", map[string]interface{}{"body": "once", "mutation_id": "cr-reply"}, `SELECT COUNT(*) FROM space_events WHERE object_id='` + tid + `' AND kind='reply'`},
		{"claim", "/v1/spaces/retry/tickets/" + tid + "/actions/claim", map[string]interface{}{"expected_revision": 1, "mutation_id": "cr-claim"}, `SELECT COUNT(*) FROM space_events WHERE object_id='` + tid + `' AND kind='claimed'`},
	}
	for _, j := range jobs {
		var wg sync.WaitGroup
		res := make([]spaceResp, n)
		start := make(chan struct{})
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				res[i] = f.post(keyClaude, j.path, j.body)
			}(i)
		}
		close(start)
		wg.Wait()
		fresh := 0
		for i, r := range res {
			if r.Code != res[0].Code || r.Code >= 300 {
				t.Errorf("%s retry %d: status %d (first %d): %s", j.name, i, r.Code, res[0].Code, r.Raw)
			}
			if !accReplayed(r) {
				fresh++
			}
			if !bytes.Equal(r.Raw, res[0].Raw) {
				t.Errorf("%s retry %d body differs:\n%s\n%s", j.name, i, res[0].Raw, r.Raw)
			}
		}
		if fresh != 1 {
			t.Errorf("%s: %d non-replayed responses, want exactly 1", j.name, fresh)
		}
		if c := f.count(j.sql); c != 1 {
			t.Errorf("%s: %d rows written, want 1", j.name, c)
		}
	}
}

// ---------------------------------------------------------------------------
// 7d. Orphaned space: when the sole admin's key is revoked, can any other
// tenant-owner key recover administration? (Observation; the design leaves the
// issuance/revocation path open, so this is logged rather than asserted.)
// ---------------------------------------------------------------------------

func TestSpaceAcceptanceOrphanedSpaceObservation(t *testing.T) {
	f := newSpaceFixture(t)
	f.createSpace(keyOwner, "orphan")
	f.grant(keyOwner, "orphan", f.keys[keyClaude], "writer")
	tid := f.openTicket(keyOwner, "orphan", "owned by claude", "or-open")
	f.want(f.post(keyClaude, "/v1/spaces/orphan/tickets/"+tid+"/actions/claim", map[string]interface{}{"expected_revision": 1, "mutation_id": "or-claim"}), 200, "")
	if _, err := f.s.db.Exec(`UPDATE api_keys SET revoked_at = CURRENT_TIMESTAMP WHERE id = ?`, f.keys[keyOwner]); err != nil {
		t.Fatal(err)
	}
	// keyCodex has the same tenant-owner key role as the creator.
	if r := f.get(keyCodex, "/v1/spaces/orphan"); r.Code == 404 {
		if g := f.post(keyCodex, "/v1/spaces/orphan/members", map[string]interface{}{"key_id": f.keys[keyCodex] + 1000, "role": "admin", "mutation_id": "or-recover"}); g.Code == 404 {
			t.Logf("OBSERVATION: after the only admin key is revoked, another tenant-owner key cannot see or administer the space (404); no admin-recovery path over /v1/spaces")
		}
	}
	// A ticket owned by a principal whose membership is revoked keeps that owner;
	// only an admin could reassign, which in this state nobody is.
	f.want(f.get(keyClaude, "/v1/spaces/orphan/tickets/"+tid), 200, "")
	if n := f.count(`SELECT COUNT(*) FROM space_members m JOIN api_keys k ON k.id=m.key_id WHERE m.role='admin' AND k.revoked_at IS NULL AND m.space_id=(SELECT id FROM spaces WHERE slug='orphan')`); n == 0 {
		t.Logf("OBSERVATION: space 'orphan' has 0 live admins; ticket %s can only be closed by its owner", tid)
	}
}

// ---------------------------------------------------------------------------
// 7e. MCP sessions: revocation applies to an existing session, and MCP and
// HTTP see the same cursor order (permissions and discovery).
// ---------------------------------------------------------------------------

func TestSpaceAcceptanceMCPRevocationAndCursorParity(t *testing.T) {
	f := newSpaceFixture(t)
	f.createSpace(keyOwner, "mcp")
	claude := f.keys[keyClaude]
	f.grant(keyOwner, "mcp", claude, "writer")
	for i := 0; i < 4; i++ {
		f.openTicket(keyOwner, "mcp", fmt.Sprintf("t%d", i), fmt.Sprintf("mcp-open-%d", i))
	}
	ctx := context.Background()
	sess := mcpPrincipal{tenantID: "t1", apiKey: keyClaude}

	// Page the feed over MCP and over HTTP with the same limit; same seqs, same cursors.
	var mcpSeqs, httpSeqs []float64
	var mcpCursors, httpCursors []string
	mc, hc := "", ""
	for i := 0; i < 20; i++ {
		args := fmt.Sprintf(`{"space":"mcp","limit":2,"after":%q}`, mc)
		raw, err := f.s.invokeMCPTool(ctx, sess, "heurchain_space_activity", json.RawMessage(args))
		if err != nil {
			t.Fatalf("activity over MCP: %v", err)
		}
		var page map[string]interface{}
		_ = json.Unmarshal(raw, &page)
		for _, e := range page["events"].([]interface{}) {
			mcpSeqs = append(mcpSeqs, num(e.(map[string]interface{})["seq"]))
		}
		mc = page["next_cursor"].(string)
		mcpCursors = append(mcpCursors, mc)
		if page["has_more"] != true {
			break
		}
	}
	for i := 0; i < 20; i++ {
		r := f.want(f.get(keyClaude, "/v1/spaces/mcp/events?limit=2&after="+hc), 200, "")
		httpSeqs = append(httpSeqs, accSeqs(t, r)...)
		hc = r.Body["next_cursor"].(string)
		httpCursors = append(httpCursors, hc)
		if r.Body["has_more"] != true {
			break
		}
	}
	if fmt.Sprint(mcpSeqs) != fmt.Sprint(httpSeqs) || fmt.Sprint(mcpCursors) != fmt.Sprint(httpCursors) {
		t.Fatalf("MCP and HTTP feeds disagree:\nmcp  %v %v\nhttp %v %v", mcpSeqs, mcpCursors, httpSeqs, httpCursors)
	}

	// Revoke membership: the same, still-open MCP session loses access next call.
	f.want(f.post(keyOwner, "/v1/spaces/mcp/members", map[string]interface{}{"key_id": claude, "role": "", "mutation_id": "mcp-revoke"}), 200, "")
	if _, err := f.s.invokeMCPTool(ctx, sess, "heurchain_space_resolve", json.RawMessage(`{"space":"mcp"}`)); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("revoked member still resolves over an existing MCP session: %v", err)
	}
	raw, err := f.s.invokeMCPTool(ctx, sess, "heurchain_space_list", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("space_list: %v", err)
	}
	if !bytes.Contains(raw, []byte(`"count":0`)) {
		t.Fatalf("revoked member still lists the space: %s", raw)
	}
	if _, err := f.s.invokeMCPTool(ctx, sess, "heurchain_space_activity", json.RawMessage(fmt.Sprintf(`{"space":"mcp","after":%q}`, mc))); err == nil {
		t.Fatal("revoked member can still read activity with a saved cursor")
	}
	// Revoking the API key itself also ends the existing session.
	f.grant(keyOwner, "mcp", claude, "writer")
	if _, err := f.s.db.Exec(`UPDATE api_keys SET revoked_at = CURRENT_TIMESTAMP WHERE id = ?`, claude); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.invokeMCPTool(ctx, sess, "heurchain_space_resolve", json.RawMessage(`{"space":"mcp"}`)); err == nil {
		t.Fatal("revoked API key still works over an existing MCP session")
	}
}
