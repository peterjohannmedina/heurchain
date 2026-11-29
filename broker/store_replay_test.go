package main

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

// Issue #123: a capture client retries a fragment after a lost acknowledgement
// or a 202. Replaying the same document must not bill, audit or reorder session
// context again; changed content still must.

type storeSideEffects struct {
	usage, audit int
	context      []string
}

func replaySideEffects(t *testing.T, f *recallFixture, session string) storeSideEffects {
	t.Helper()
	var e storeSideEffects
	if err := f.s.db.QueryRow(`SELECT COUNT(*) FROM usage_events WHERE tenant_id='t1' AND event_type='store'`).Scan(&e.usage); err != nil {
		t.Fatal(err)
	}
	if err := f.s.db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE tenant_id='t1' AND action='store'`).Scan(&e.audit); err != nil {
		t.Fatal(err)
	}
	e.context = f.s.rdb.LRange(context.Background(), sessMemoryCtxKey("t1", session), 0, -1).Val()
	return e
}

func replayStore(t *testing.T, f *recallFixture, id, text, session string, wantCode int) (changed, indexed bool) {
	t.Helper()
	w := f.call(t, "/store", map[string]interface{}{"id": id, "text": text, "embedding": []float32{1, 0},
		"metadata": map[string]interface{}{"session_id": session, "chunk_index": 2}})
	if w.Code != wantCode {
		t.Fatalf("store %s: %d %s", id, w.Code, w.Body.String())
	}
	var body struct{ Changed, Indexed bool }
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body.Changed, body.Indexed
}

func replaySession(t *testing.T, f *recallFixture, session string) {
	t.Helper()
	if err := f.s.rdb.HSet(context.Background(), sessMetaKey("t1", session), "ttl_s", 3600).Err(); err != nil {
		t.Fatal(err)
	}
}

func TestUnchangedStoreReplayAddsNoSideEffects(t *testing.T) {
	f := newRecallFixture(t)
	replaySession(t, f, "s1")
	if changed, _ := replayStore(t, f, "fragment-a", "first fragment", "s1", http.StatusOK); !changed {
		t.Fatal("first store reported unchanged")
	}
	replayStore(t, f, "fragment-b", "second fragment", "s1", http.StatusOK)
	before := replaySideEffects(t, f, "s1")
	if before.usage != 2 || before.audit != 2 || len(before.context) != 2 {
		t.Fatalf("baseline side effects: %+v", before)
	}
	for i := 0; i < 3; i++ {
		changed, indexed := replayStore(t, f, "fragment-a", "first fragment", "s1", http.StatusOK)
		if changed || !indexed {
			t.Fatalf("replay %d: changed=%v indexed=%v", i, changed, indexed)
		}
	}
	after := replaySideEffects(t, f, "s1")
	if after.usage != before.usage || after.audit != before.audit {
		t.Fatalf("unchanged replay added side effects: before %+v after %+v", before, after)
	}
	// The replayed fragment is not moved ahead of the newer one.
	if len(after.context) != 2 || after.context[0] != "fragment-b" || after.context[1] != "fragment-a" {
		t.Fatalf("unchanged replay reordered session context: %v", after.context)
	}
}

func TestUnchangedReplayLinksSessionContextOnlyWhenMissing(t *testing.T) {
	f := newRecallFixture(t)
	// The session did not exist at the first store, so nothing was linked.
	replayStore(t, f, "fragment-a", "first fragment", "s1", http.StatusOK)
	replaySession(t, f, "s1")
	replayStore(t, f, "fragment-a", "first fragment", "s1", http.StatusOK)
	if got := replaySideEffects(t, f, "s1").context; len(got) != 1 || got[0] != "fragment-a" {
		t.Fatalf("unchanged replay did not link missing context entry: %v", got)
	}
}

func TestChangedStoreStillRecordsSideEffects(t *testing.T) {
	f := newRecallFixture(t)
	replaySession(t, f, "s1")
	replayStore(t, f, "fragment-a", "first fragment", "s1", http.StatusOK)
	replayStore(t, f, "fragment-b", "second fragment", "s1", http.StatusOK)
	before := replaySideEffects(t, f, "s1")
	if changed, _ := replayStore(t, f, "fragment-a", "corrected first fragment", "s1", http.StatusOK); !changed {
		t.Fatal("changed content reported unchanged")
	}
	after := replaySideEffects(t, f, "s1")
	if after.usage != before.usage+1 || after.audit != before.audit+1 {
		t.Fatalf("changed store side effects: before %+v after %+v", before, after)
	}
	if after.context[0] != "fragment-a" {
		t.Fatalf("changed store was not moved to the front of context: %v", after.context)
	}
}

func TestUnchangedRetryAfter202RepairsSemanticIndex(t *testing.T) {
	f := newRecallFixture(t)
	f.fail.Store(true)
	if changed, indexed := replayStore(t, f, "fragment-a", "first fragment", "", http.StatusAccepted); !changed || indexed {
		t.Fatalf("first store during outage: changed=%v indexed=%v", changed, indexed)
	}
	f.mu.Lock()
	outage := len(f.points)
	f.mu.Unlock()
	if outage != 0 {
		t.Fatal("point written during outage")
	}
	f.fail.Store(false)
	changed, indexed := replayStore(t, f, "fragment-a", "first fragment", "", http.StatusOK)
	if changed || !indexed {
		t.Fatalf("retry: changed=%v indexed=%v", changed, indexed)
	}
	f.mu.Lock()
	points := len(f.points)
	f.mu.Unlock()
	if points != 1 {
		t.Fatalf("unchanged retry did not repair the dense index: %d points", points)
	}
	if e := replaySideEffects(t, f, ""); e.usage != 1 || e.audit != 1 {
		t.Fatalf("202 retry duplicated side effects: %+v", e)
	}
}
