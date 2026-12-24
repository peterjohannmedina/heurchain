package main

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// Keys loaded into a running Redis from an older dump, or a tombstone-unaware
// broker, can put a forgotten memory's hash back next to its tombstone. (A full
// restore replaces the tombstone as well.) Reads hide it. Archiving must leave
// it alone too: a move would copy the forgotten text into the vault tier.

// seedForgottenResidue stores id as an old, never-read record, which every
// selector picks first, and then adds its tombstone.
func seedForgottenResidue(t *testing.T, f *recallFixture, id string) map[string]string {
	t.Helper()
	ctx := context.Background()
	f.store(t, id, "forgotten payload "+id, "codex", nil, 1)
	if err := f.s.rdb.HSet(ctx, vecKey("t1", id), "created_at", time.Now().Add(-5*365*24*time.Hour).UTC().Format(time.RFC3339), "access_count", 1).Err(); err != nil {
		t.Fatal(err)
	}
	seedForgetTombstone(t, f, id)
	return f.s.rdb.HGetAll(ctx, vecKey("t1", id)).Val()
}

func assertNotArchived(t *testing.T, f *recallFixture, id string, before map[string]string) {
	t.Helper()
	ctx := context.Background()
	if n := f.s.rdb.Exists(ctx, memoryVaultKey("t1", id)).Val(); n != 0 {
		t.Errorf("forgotten payload was archived: %v", f.s.rdb.HGet(ctx, memoryVaultKey("t1", id), "text").Val())
	}
	if n := f.s.rdb.Exists(ctx, memoryTombstoneKey("t1", id)).Val(); n != 1 {
		t.Error("tombstone is gone")
	}
	if after := f.s.rdb.HGetAll(ctx, vecKey("t1", id)).Val(); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("refused move changed the record:\n%v\n%v", before, after)
	}
}

func useConsolidation(t *testing.T, change func(*ConsolidationConfig)) {
	t.Helper()
	saved := consolidationCfg
	t.Cleanup(func() { consolidationCfg = saved })
	cfg := *saved
	cfg.PromoteLive, cfg.DemoteFraction, cfg.DemoteMinWorkingSet = true, 0, 0
	change(&cfg)
	consolidationCfg = &cfg
}

func TestArchiveMoveRefusesForgottenMemory(t *testing.T) {
	f := newRecallFixture(t)
	before := seedForgottenResidue(t, f, "gone")
	selected := activationFields(before)
	for name, sel := range map[string]*activationSnapshot{"unconditional": nil, "selected": &selected} {
		moved, err := moveSelectedToVault(context.Background(), f.s.rdb, "t1", "gone", 0, sel)
		if moved || err != nil {
			t.Errorf("%s move = %v, %v; want refused without error", name, moved, err)
		}
		assertNotArchived(t, f, "gone", before)
	}
}

func TestThresholdSweepDoesNotArchiveForgottenMemory(t *testing.T) {
	f := newRecallFixture(t)
	useConsolidation(t, func(c *ConsolidationConfig) { c.PromotionThreshold = 1000 })
	f.store(t, "cold", "ordinary cold memory", "codex", nil, 1)
	before := seedForgottenResidue(t, f, "gone")
	n, err := consolidateTenant(context.Background(), f.s.rdb, "t1")
	if err != nil || n != 1 {
		t.Fatalf("sweep = %d, %v; want only the ordinary memory archived", n, err)
	}
	if f.s.rdb.Exists(context.Background(), memoryVaultKey("t1", "cold")).Val() != 1 {
		t.Error("ordinary memory was not archived")
	}
	assertNotArchived(t, f, "gone", before)
}

// The forgotten record has the lowest activation, so it would take the only
// place in the cut. It must neither be archived nor use up that place.
func TestRankedSweepSkipsForgottenMemory(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	useConsolidation(t, func(c *ConsolidationConfig) { c.DemoteFraction, c.DemoteFloor = 0.34, 10 })
	for i, id := range []string{"cold", "b", "c"} {
		f.store(t, id, "ordinary "+id, "codex", nil, 1)
		f.s.rdb.HSet(ctx, vecKey("t1", id), "created_at", time.Now().Add(-time.Duration(300-100*i)*24*time.Hour).UTC().Format(time.RFC3339))
	}
	seedForgottenResidue(t, f, "gone")
	// An unreadable leftover must not stop the tenant's sweep either.
	f.s.rdb.HDel(ctx, vecKey("t1", "gone"), "embedding")
	before := f.s.rdb.HGetAll(ctx, vecKey("t1", "gone")).Val()
	n, err := consolidateTenantRanked(ctx, f.s.rdb, "t1")
	if err != nil || n != 1 {
		t.Fatalf("ranked sweep = %d, %v; want 1", n, err)
	}
	if f.s.rdb.Exists(ctx, memoryVaultKey("t1", "cold")).Val() != 1 {
		t.Error("the coldest ordinary memory was not archived")
	}
	assertNotArchived(t, f, "gone", before)
}

// Leftovers are still set members, but not part of the working set: the cut and
// the floor count live memories only.
func TestRankedSweepSizesCutAndFloorOnLiveMemories(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		live, gone, floor    int
		fraction             float64
		wantArchived, wantUp int
	}{
		{"already at the floor", 3, 3, 4, 0.5, 0, 3},
		{"stops at the floor", 5, 3, 4, 0.8, 1, 4},
		{"fraction of live memories", 4, 4, 0, 0.5, 2, 2},
		{"no leftovers", 4, 0, 0, 0.5, 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecallFixture(t)
			ctx := context.Background()
			useConsolidation(t, func(c *ConsolidationConfig) {
				c.DemoteFraction, c.DemoteFloor, c.DemoteMinWorkingSet = tc.fraction, 10, tc.floor
			})
			for i := 0; i < tc.gone; i++ {
				seedForgottenResidue(t, f, fmt.Sprintf("gone-%d", i))
			}
			for i := 0; i < tc.live; i++ {
				f.store(t, fmt.Sprintf("live-%d", i), "ordinary memory", "codex", nil, 1)
			}
			n, err := consolidateTenantRanked(ctx, f.s.rdb, "t1")
			if err != nil || n != tc.wantArchived {
				t.Fatalf("ranked sweep = %d, %v; want %d", n, err, tc.wantArchived)
			}
			up := 0
			for i := 0; i < tc.live; i++ {
				up += int(f.s.rdb.Exists(ctx, vecKey("t1", fmt.Sprintf("live-%d", i))).Val())
			}
			if up != tc.wantUp {
				t.Errorf("%d live memories left, want %d", up, tc.wantUp)
			}
		})
	}
}

func TestPromoteDoesNotArchiveForgottenMemory(t *testing.T) {
	f := newRecallFixture(t)
	useConsolidation(t, func(c *ConsolidationConfig) { c.PromotionThreshold = 1000 })
	before := seedForgottenResidue(t, f, "gone")
	moved, _, err := promoteSingleDoc(context.Background(), f.s.rdb, "t1", "gone")
	if moved || err == nil {
		t.Errorf("promote = %v, %v; want an error and no move", moved, err)
	}
	assertNotArchived(t, f, "gone", before)
}

// The tombstone can land between the scored read and the move.
type forgetBeforeMove struct {
	redis.Hook
	arm func()
}

func (h *forgetBeforeMove) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *forgetBeforeMove) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (h *forgetBeforeMove) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if args := cmd.Args(); cmd.Name() == "evalsha" && len(args) > 1 && args[1] == bm25MoveScript.Hash() && h.arm != nil {
			arm := h.arm
			h.arm = nil
			arm()
		}
		return next(ctx, cmd)
	}
}

func TestPromoteLosesToForgetBeforeTheMove(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	useConsolidation(t, func(c *ConsolidationConfig) { c.PromotionThreshold = 1000 })
	f.store(t, "race", "payload", "codex", nil, 1)
	before := f.s.rdb.HGetAll(ctx, vecKey("t1", "race")).Val()
	f.s.rdb.AddHook(&forgetBeforeMove{arm: func() { seedForgetTombstone(t, f, "race") }})
	if code, out := promoteCall(t, f, "race"); code != http.StatusNotFound || out["error"] != "memory not found" {
		t.Errorf("REST %d %v, want 404 memory not found", code, out)
	}
	assertNotArchived(t, f, "race", before)
}
