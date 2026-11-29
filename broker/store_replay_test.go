package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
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

func TestIdenticalReplayRepairsMissingMembershipWithoutChangingCappedHistory(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	const tenant, id, session = "t1", "fragment-history", "s1"
	replaySession(t, f, session)
	var content string
	for n := 0; n <= memoryRevisionRetention; n++ {
		content = fmt.Sprintf("Fixture revision %03d", n)
		if changed, _ := replayStore(t, f, id, content, session, http.StatusOK); !changed {
			t.Fatalf("store %d did not report a content change", n)
		}
	}
	replayStore(t, f, "fragment-later", "A later session entry", session, http.StatusOK)

	key, versions := vecKey(tenant, id), memoryVersionsKey(tenant, id)
	before := f.s.rdb.HGetAll(ctx, key).Val()
	history := f.s.rdb.LRange(ctx, versions, 0, -1).Val()
	effects := replaySideEffects(t, f, session)
	wantRevision := fmt.Sprint(memoryRevisionRetention + 1)
	if len(history) != memoryRevisionRetention || before["revision"] != wantRevision ||
		before["index_revision"] == "" || before["completed_index_revision"] != before["index_revision"] ||
		effects.usage != memoryRevisionRetention+2 || effects.audit != memoryRevisionRetention+2 {
		t.Fatalf("unexpected fixture revision, history or accounting: revision=%s history=%d effects=%+v",
			before["revision"], len(history), effects)
	}
	if n, err := f.s.rdb.SRem(ctx, vecSetKey(tenant), id).Result(); err != nil || n != 1 {
		t.Fatalf("remove fixture membership: removed=%d err=%v", n, err)
	}
	f.fail.Store(true) // The in-process Qdrant fixture leaves durable work queued.
	changed, indexed := replayStore(t, f, id, content, session, http.StatusAccepted)
	if changed || indexed {
		t.Fatalf("repair: changed=%v indexed=%v", changed, indexed)
	}
	if member := f.s.rdb.SIsMember(ctx, vecSetKey(tenant), id).Val(); !member {
		t.Fatal("replay did not repair membership")
	}
	if err := f.s.rdb.ZScore(ctx, semanticPendingKey, semanticMember(tenant, id)).Err(); err != nil {
		t.Fatal("repair did not enqueue projection:", err)
	}
	after := f.s.rdb.HGetAll(ctx, key).Val()
	for _, field := range []string{"revision", "updated_at", "index_revision", "completed_index_revision"} {
		if after[field] != before[field] {
			t.Errorf("repair changed %s from %q to %q", field, before[field], after[field])
		}
	}
	if proof := after["completed_replay_revision"]; proof == "" || proof == before["index_revision"] {
		t.Errorf("repair lacks its own completion marker: %q", proof)
	}
	if got := f.s.rdb.LRange(ctx, versions, 0, -1).Val(); !reflect.DeepEqual(got, history) {
		t.Fatal("retained history changed")
	}

	f.fail.Store(false)
	if changed, indexed := replayStore(t, f, id, content, session, http.StatusOK); changed || !indexed {
		t.Fatalf("projection retry: changed=%v indexed=%v", changed, indexed)
	}
	if got := replaySideEffects(t, f, session); !reflect.DeepEqual(got, effects) {
		t.Fatalf("repair changed side effects: before %+v after %+v", effects, got)
	}
	var vectors int
	if err := f.s.db.QueryRow(`SELECT SUM(vectors_stored) FROM usage_events WHERE tenant_id='t1' AND event_type='store'`).Scan(&vectors); err != nil || vectors != memoryRevisionRetention+2 {
		t.Fatalf("charged vectors=%d err=%v", vectors, err)
	}
}
