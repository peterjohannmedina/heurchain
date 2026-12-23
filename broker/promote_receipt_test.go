package main

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"testing"
)

func promoteCall(t *testing.T, f *recallFixture, id string) (int, map[string]any) {
	t.Helper()
	w := lifecycleCall(t, f, f.s.handlePromote, map[string]string{"tenant_id": "t1", "doc_id": id})
	return w.Code, lifecycleJSON(t, w)
}

func TestPromoteMissingOrForgottenIDIsNotFound(t *testing.T) {
	f := newRecallFixture(t)
	f.store(t, "removed", "discard this", "writer", nil, 1)
	w := lifecycleCall(t, f, f.s.handleMemoryForget, map[string]any{"id": "removed", "expected_revision": 1, "confirm": true})
	if w.Code != http.StatusOK {
		t.Fatalf("forget: %d %s", w.Code, w.Body)
	}
	for _, id := range []string{"absent", "removed"} {
		if code, out := promoteCall(t, f, id); code != http.StatusNotFound || out["error"] != "memory not found" {
			t.Errorf("%s: REST %d %v, want 404 memory not found", id, code, out)
		}
		if got := callVaultMCP(t, f.s, "heurchain_promote", map[string]any{"id": id}, true); got != "memory not found" {
			t.Errorf("%s: MCP error %q, want memory not found", id, got)
		}
	}
}

func TestPromoteArchivedIDReportsAlreadyVaulted(t *testing.T) {
	f := newRecallFixture(t)
	old := *consolidationCfg
	t.Cleanup(func() { *consolidationCfg = old })
	consolidationCfg.PromotionThreshold = 100
	const id = "archived"
	f.store(t, id, "keep this text", "writer", nil, 1)

	code, out := promoteCall(t, f, id)
	if code != http.StatusOK || out["promoted"] != true || out["reason"] != nil {
		t.Fatalf("first promote: %d %v", code, out)
	}
	requireMemoryKey(t, f.s, vecKey("t1", id), 0)

	alreadyVaulted := func(via string, code int, out map[string]any) {
		t.Helper()
		score, hasScore := out["activation"]
		if code != http.StatusOK || out["promoted"] != false || out["reason"] != "already_vaulted" || !hasScore || score != nil {
			t.Errorf("%s retry: %d %v, want promoted=false reason=already_vaulted activation=null", via, code, out)
		}
	}
	code, out = promoteCall(t, f, id)
	alreadyVaulted("REST", code, out)
	text := callVaultMCP(t, f.s, "heurchain_promote", map[string]any{"id": id}, false)
	var mcpOut map[string]any
	if err := json.Unmarshal([]byte(text), &mcpOut); err != nil {
		t.Fatalf("MCP retry reply %q: %v", text, err)
	}
	alreadyVaulted("MCP", http.StatusOK, mcpOut)

	// A retry leaves the archived copy alone.
	requireMemoryKey(t, f.s, vecKey("t1", id), 0)
	if body, err := f.s.rdb.HGet(context.Background(), memoryVaultKey("t1", id), "text").Result(); err != nil || body != "keep this text" {
		t.Fatalf("archive body: %q, %v", body, err)
	}
}

// An active record that cannot be scored is still a server-side failure, not
// a missing or archived ID.
func TestPromoteUnscorableActiveRecordStillFails(t *testing.T) {
	f := newRecallFixture(t)
	const id = "unscorable"
	f.store(t, id, "active text", "writer", nil, 1)
	if err := f.s.rdb.HSet(context.Background(), vecKey("t1", id), "created_at", "not-a-time").Err(); err != nil {
		t.Fatal(err)
	}
	if code, out := promoteCall(t, f, id); code != http.StatusInternalServerError || out["error"] != "promotion failed" {
		t.Fatalf("unscorable: %d %v, want 500 promotion failed", code, out)
	}
	requireMemoryKey(t, f.s, vecKey("t1", id), 1)
}

// A record marked as having an unknown creation time has no activation score.
// That is a property of the record, not a server failure.
func TestPromoteUndatedRecordIsAConflict(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	const id = "undated"
	if err := storeVec(ctx, f.s.rdb, "t1", storedVector{
		ID: id, Text: "undated body", Embedding: []float32{1, 0},
		Metadata: json.RawMessage(`{}`), CreatedAtState: "unknown",
	}); err != nil {
		t.Fatal(err)
	}
	before := f.s.rdb.HGetAll(ctx, vecKey("t1", id)).Val()
	if code, out := promoteCall(t, f, id); code != http.StatusConflict || out["error"] != errPromoteUndated.Error() {
		t.Errorf("REST %d %v, want 409 %q", code, out, errPromoteUndated)
	}
	if got := callVaultMCP(t, f.s, "heurchain_promote", map[string]any{"id": id}, true); got != errPromoteUndated.Error() {
		t.Errorf("MCP error %q, want %q", got, errPromoteUndated)
	}
	requireTier(t, f.s.rdb, id, true)
	if after := f.s.rdb.HGetAll(ctx, vecKey("t1", id)).Val(); !maps.Equal(before, after) {
		t.Errorf("refused promotion changed the record: %v -> %v", before, after)
	}
}
