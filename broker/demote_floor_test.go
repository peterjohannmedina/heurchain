package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// seedRankCutTenant writes n active records for tenant t1. Record i is i+1 days
// old, so a higher index is always a lower activation.
func seedRankCutTenant(t *testing.T, rdb *redis.Client, n int) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("doc-%03d", i)
		created := time.Now().UTC().Add(-time.Duration(i+1) * 24 * time.Hour).Format(time.RFC3339)
		if err := rdb.HSet(ctx, vecKey("t1", id), "created_at", created, "access_count", "1", "text", "body", "embedding", "[1,0]", "metadata", "{}").Err(); err != nil {
			t.Fatal(err)
		}
		if err := rdb.SAdd(ctx, vecSetKey("t1"), id).Err(); err != nil {
			t.Fatal(err)
		}
	}
}

func rankCutConfig(t *testing.T, floor int) {
	t.Helper()
	orig := consolidationCfg
	cp := *orig
	cp.PromoteLive, cp.DemoteFraction, cp.DemoteFloor, cp.DemoteMinWorkingSet = true, 0.20, 1000, floor
	consolidationCfg = &cp
	t.Cleanup(func() { consolidationCfg = orig })
}

func sweepTenant(t *testing.T, rdb *redis.Client, times int) (active int64, lastMoved int) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < times; i++ {
		n, err := consolidateTenantRanked(ctx, rdb, "t1")
		if err != nil {
			t.Fatal(err)
		}
		lastMoved = n
	}
	active, err := rdb.SCard(ctx, vecSetKey("t1")).Result()
	if err != nil {
		t.Fatal(err)
	}
	return active, lastMoved
}

// The defect: with no floor, each sweep takes a fifth of what the last one
// left, and a tenant that writes nothing new is drained.
func TestRankCutWithoutFloorDrainsAnIdleTenant(t *testing.T) {
	rdb := newTestRedis(t)
	seedRankCutTenant(t, rdb, 100)
	rankCutConfig(t, 0)
	if active, _ := sweepTenant(t, rdb, 24); active != 4 {
		t.Fatalf("floor off: %d active after 24 sweeps, want the unbounded behaviour (4)", active)
	}
}

func TestRankCutStopsAtTheWorkingSetFloor(t *testing.T) {
	rdb := newTestRedis(t)
	ctx := context.Background()
	seedRankCutTenant(t, rdb, 100)
	rankCutConfig(t, 90)
	held := consolidationMetrics.rankFloorHeld.Load()

	// 20% of 100 is 20, but only 10 may go.
	active, moved := sweepTenant(t, rdb, 1)
	if active != 90 || moved != 10 {
		t.Fatalf("first sweep: moved %d, %d active; want 10 moved, 90 active", moved, active)
	}
	// The clamp must still take the lowest activations: the ten oldest.
	for i := 0; i < 100; i++ {
		id := fmt.Sprintf("doc-%03d", i)
		archived, _ := rdb.Exists(ctx, memoryVaultKey("t1", id)).Result()
		if want := i >= 90; (archived == 1) != want {
			t.Errorf("%s archived=%v, want %v", id, archived == 1, want)
		}
	}
	// At the floor nothing more moves, however many sweeps run.
	if active, moved := sweepTenant(t, rdb, 24); active != 90 || moved != 0 {
		t.Fatalf("at the floor: moved %d, %d active; want 0 moved, 90 active", moved, active)
	}
	if consolidationMetrics.rankFloorHeld.Load() != held+25 {
		t.Errorf("rank_floor_held rose by %d, want 25 (one per sweep the floor limited)", consolidationMetrics.rankFloorHeld.Load()-held)
	}
}

// A tenant at or under the floor is left alone, and so is one the fraction
// would not have touched anyway.
func TestRankCutLeavesATenantUnderTheFloorAlone(t *testing.T) {
	rdb := newTestRedis(t)
	seedRankCutTenant(t, rdb, 60)
	rankCutConfig(t, defaultDemoteMinWorkingSet)
	if active, moved := sweepTenant(t, rdb, 5); active != 60 || moved != 0 {
		t.Fatalf("under the floor: moved %d, %d active; want untouched", moved, active)
	}
}

// The floor is on unless an operator turns it off.
func TestDemoteMinWorkingSetDefaultsOn(t *testing.T) {
	for body, want := range map[string]int{
		"": defaultDemoteMinWorkingSet,
		"consolidation:\n  demote_fraction: 0.2\n":        defaultDemoteMinWorkingSet,
		"consolidation:\n  demote_min_working_set: 250\n": 250,
		"consolidation:\n  demote_min_working_set: 0\n":   0,
		"consolidation:\n  demote_min_working_set: -5\n":  defaultDemoteMinWorkingSet,
	} {
		cfg, err := loadConfig(writeCfg(t, body))
		if err != nil {
			t.Fatalf("%q: %v", body, err)
		}
		if cfg.Consolidation.DemoteMinWorkingSet == nil || *cfg.Consolidation.DemoteMinWorkingSet != want {
			t.Errorf("%q: demote_min_working_set = %v, want %d", body, cfg.Consolidation.DemoteMinWorkingSet, want)
		}
	}
	if consolidationCfg.DemoteMinWorkingSet != defaultDemoteMinWorkingSet {
		t.Errorf("built-in consolidation config has floor %d, want %d", consolidationCfg.DemoteMinWorkingSet, defaultDemoteMinWorkingSet)
	}
}

func TestRankCutSkipsDriftedActiveSet(t *testing.T) {
	rdb := newTestRedis(t)
	ctx := context.Background()
	seedRankCutTenant(t, rdb, 10)
	rankCutConfig(t, 10)
	if err := rdb.SAdd(ctx, vecSetKey("t1"), "stale-a", "stale-b", "stale-c").Err(); err != nil {
		t.Fatal(err)
	}
	n, err := consolidateTenantRanked(ctx, rdb, "t1")
	if n != 0 || !errors.Is(err, errRankSweepSkipped) {
		t.Fatalf("moved=%d error=%v", n, err)
	}
	for i := 0; i < 10; i++ {
		id := fmt.Sprintf("doc-%03d", i)
		if rdb.Exists(ctx, vecKey("t1", id)).Val() != 1 {
			t.Fatalf("live record %s was demoted", id)
		}
	}
}

func TestConcurrentRankCutsPreserveWorkingSetFloor(t *testing.T) {
	rdb := newTestRedis(t)
	ctx := context.Background()
	const total, floor = 40, 33
	seedRankCutTenant(t, rdb, total)
	rankCutConfig(t, floor)
	var wg sync.WaitGroup
	counts := make(chan int, 8)
	for i := 0; i < cap(counts); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := consolidateTenantRanked(ctx, rdb, "t1")
			if err != nil && !errors.Is(err, errRankSweepSkipped) {
				t.Errorf("sweep: %v", err)
			}
			counts <- n
		}()
	}
	wg.Wait()
	close(counts)
	moved := 0
	for n := range counts {
		moved += n
	}
	if active := rdb.SCard(ctx, vecSetKey("t1")).Val(); active != floor || moved != total-floor {
		t.Fatalf("active=%d reported moved=%d", active, moved)
	}
}

func TestConcurrentDistinctVaultMovesHonorFloor(t *testing.T) {
	rdb := newTestRedis(t)
	ctx := context.Background()
	seedRankCutTenant(t, rdb, 3)
	var wg sync.WaitGroup
	moves := make(chan bool, 2)
	for _, id := range []string{"doc-000", "doc-001"} {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			moved, err := moveActiveToVaultWithFloor(ctx, rdb, "t1", id, 2)
			if err != nil {
				t.Errorf("vault move for %s: %v", id, err)
			}
			moves <- moved
		}(id)
	}
	wg.Wait()
	a, b := <-moves, <-moves
	if active := rdb.SCard(ctx, vecSetKey("t1")).Val(); active != 2 || a == b {
		t.Fatalf("active=%d moved=(%t,%t)", active, a, b)
	}
}
