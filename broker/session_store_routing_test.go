package main

import (
	"context"
	"net/http"
	"reflect"
	"testing"
	"time"
)

// A top-level session_id must be honoured on the ordinary store path like
// metadata.session_id, and its write must appear in the session context.
func TestStoreTopLevelSessionID(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	sid, err := startSession(ctx, f.s.rdb, "t1", "codex", 3600)
	if err != nil {
		t.Fatal(err)
	}
	w := lifecycleCall(t, f, f.s.handleStore, map[string]interface{}{
		"id": "x1", "text": "hello", "session_id": sid, "embedding": []float32{1, 1},
	})
	if w.Code != http.StatusOK {
		t.Fatalf("store: %d %s", w.Code, w.Body)
	}
	got, err := getContext(ctx, f.s.rdb, "t1", sid, 20)
	if err != nil || !reflect.DeepEqual(got, []string{"hello"}) {
		t.Fatalf("context = %v, %v", got, err)
	}
}

func TestSessionStartValidatesAgentAndClampsTTL(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	w := lifecycleCall(t, f, f.s.handleSessionStart, map[string]interface{}{"agent_id": "not valid/agent id"})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid agent_id: %d %s", w.Code, w.Body)
	}
	w = lifecycleCall(t, f, f.s.handleSessionStart, map[string]interface{}{"agent_id": "a", "ttl_seconds": int64(10000000000)})
	if w.Code != http.StatusOK {
		t.Fatalf("huge ttl: %d %s", w.Code, w.Body)
	}
	sid, _ := lifecycleJSON(t, w)["session_id"].(string)
	ttl, err := f.s.rdb.TTL(ctx, sessMetaKey("t1", sid)).Result()
	if err != nil || ttl <= 0 || ttl > maxSessionTTLSeconds*time.Second {
		t.Fatalf("session meta TTL = %v, %v; want (0, %ds]", ttl, err, maxSessionTTLSeconds)
	}
}
