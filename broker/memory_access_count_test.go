package main

import (
	"context"
	"net/http"
	"testing"
)

// A correction, re-tag or same-ID upsert must not reset the recall counter:
// consolidation scores activation from access_count and the original
// created_at, so a reset would make a heavily recalled memory look like a
// never-read one of the same age and evict it on the next sweep.
func TestMemoryChangedWritesKeepAccessCount(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	f.store(t, "pref", "prefers tea", "codex", []string{"fact"}, 1)
	key := vecKey("t1", "pref")
	if got, _ := f.s.rdb.HGet(ctx, key, "access_count").Result(); got != "1" {
		t.Fatalf("new memory access_count = %q, want 1", got)
	}
	created, _ := f.s.rdb.HGet(ctx, key, "created_at").Result()
	if err := f.s.rdb.HSet(ctx, key, "access_count", 50).Err(); err != nil {
		t.Fatal(err)
	}

	w := lifecycleCall(t, f, f.s.handleMemoryUpdate, map[string]interface{}{"id": "pref", "expected_revision": 1, "tags": []string{"fact", "drink"}, "reason": "retag"})
	if w.Code != http.StatusOK {
		t.Fatalf("update: %d %s", w.Code, w.Body)
	}
	if got, _ := f.s.rdb.HGet(ctx, key, "access_count").Result(); got != "50" {
		t.Fatalf("access_count after update = %q, want 50", got)
	}

	f.store(t, "pref", "prefers coffee", "codex", []string{"fact"}, 1)
	if got, _ := f.s.rdb.HGet(ctx, key, "access_count").Result(); got != "50" {
		t.Fatalf("access_count after same-ID store = %q, want 50", got)
	}
	if got, _ := f.s.rdb.HGet(ctx, key, "created_at").Result(); got != created {
		t.Fatalf("created_at changed: %q -> %q", created, got)
	}

	f.store(t, "fresh", "brand new", "codex", nil, 1)
	if got, _ := f.s.rdb.HGet(ctx, vecKey("t1", "fresh"), "access_count").Result(); got != "1" {
		t.Fatalf("brand-new access_count = %q, want 1", got)
	}
}
