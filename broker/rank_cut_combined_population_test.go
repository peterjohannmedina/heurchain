package main

// A tenant with dated, undated, forgotten-residue and stale members must scan
// to the exact population, exempt undated and forgotten records from the cut,
// tolerate the stale member, and demote deterministically (oldest dated).

import (
	"context"
	"fmt"
	"testing"
)

func TestRankCutCombinesUndatedForgottenAndStale(t *testing.T) {
	ctx := context.Background()
	rdb := newTestRedis(t)
	rankCutConfig(t, 0)
	consolidationCfg.DemoteFraction, consolidationCfg.DemoteFloor = 0.5, 1000
	seedMixedTenant(t, rdb, 10, 4, 1)
	// Forgotten residue: a readable hash hidden by a lifecycle tombstone.
	if err := rdb.HSet(ctx, vecKey("t1", "ghost"), "created_at", "2020-01-01T00:00:00Z",
		"access_count", "0", "text", "forgotten body", "embedding", "[1,0]",
		"metadata", "{}").Err(); err != nil {
		t.Fatal(err)
	}
	if err := rdb.SAdd(ctx, vecSetKey("t1"), "ghost").Err(); err != nil {
		t.Fatal(err)
	}
	if err := rdb.Set(ctx, memoryTombstoneKey("t1", "ghost"), "{}", 0).Err(); err != nil {
		t.Fatal(err)
	}

	h, pop, err := scanActivations(ctx, rdb, "t1", 5)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if want := (rankPopulation{dated: 10, undated: 4, forgotten: 1, missing: 1}); pop != want {
		t.Fatalf("population %+v, want %+v", pop, want)
	}
	for _, c := range h {
		if c.docID == "ghost" {
			t.Fatalf("forgotten residue %q entered the rank cut", c.docID)
		}
	}

	moved, err := consolidateTenantRanked(ctx, rdb, "t1")
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	// Dated cut only: 50% of 10 dated = 5, the five oldest (doc-005..doc-009:
	// a higher index is older in the seed helper).
	if moved != 5 {
		t.Fatalf("moved %d, want 5", moved)
	}
	archived := archivedIDs(t, rdb)
	for i := 5; i < 10; i++ {
		if id := fmt.Sprintf("doc-%03d", i); !archived[id] {
			t.Errorf("%s is among the oldest dated records but stayed active", id)
		}
	}
	for _, id := range []string{"doc-000", "ghost"} {
		if archived[id] {
			t.Errorf("%s must stay active", id)
		}
	}
	for i := 0; i < 4; i++ {
		if id := fmt.Sprintf("undated-%03d", i); archived[id] {
			t.Errorf("undated %s must stay active", id)
		}
	}
}
