package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/redis/go-redis/v9"
)

// seedMixedTenant fills tenant t1 with dated records (a higher index is older),
// records stored with an unknown creation time, and active-set members whose
// hash is gone.
func seedMixedTenant(t *testing.T, rdb *redis.Client, dated, undated, stale int) {
	t.Helper()
	ctx := context.Background()
	seedRankCutTenant(t, rdb, dated)
	for i := 0; i < undated; i++ {
		id := fmt.Sprintf("undated-%03d", i)
		if err := storeVec(ctx, rdb, "t1", storedVector{
			ID: id, Text: "undated body " + id, Embedding: []float32{1, 0},
			Metadata: []byte(`{}`), CreatedAtState: "unknown",
		}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < stale; i++ {
		if err := rdb.SAdd(ctx, vecSetKey("t1"), fmt.Sprintf("stale-%03d", i)).Err(); err != nil {
			t.Fatal(err)
		}
	}
}

func archivedIDs(t *testing.T, rdb *redis.Client) map[string]bool {
	t.Helper()
	prefix := memoryVaultKey("t1", "")
	keys, err := rdb.Keys(context.Background(), prefix+"*").Result()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, key := range keys {
		out[strings.TrimPrefix(key, prefix)] = true
	}
	return out
}

// The cut is the configured fraction of the dated records, takes the oldest of
// them, and never takes an undated one, whatever share of the tenant they are.
func TestRankCutMixedDatedAndUndated(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		dated, undated, stale       int
		fraction                    float64
		floor, sweepCap, want, held int
	}{
		{"one undated", 10, 1, 0, 0.2, 0, 1000, 2, 0},
		{"undated majority", 10, 90, 0, 0.5, 0, 1000, 5, 0},
		{"too few dated for the fraction", 3, 7, 0, 0.3, 0, 1000, 0, 0},
		{"all undated", 0, 20, 0, 0.5, 0, 1000, 0, 0},
		{"one stale member", 39, 60, 1, 0.5, 0, 1000, 19, 0},
		// 0.07 of 100 is just above 7 in floating point.
		{"required count reached exactly", 7, 20, 93, 0.07, 0, 1000, 0, 0},
		{"sweep cap", 40, 10, 0, 0.5, 0, 3, 3, 0},
		{"undated count toward the floor", 10, 10, 0, 0.5, 17, 1000, 3, 1},
		{"stale does not count toward the floor", 10, 10, 1, 0.5, 17, 1000, 3, 1},
		{"at the floor without the stale member", 10, 10, 1, 0.5, 20, 1000, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rdb := newTestRedis(t)
			rankCutConfig(t, tc.floor)
			consolidationCfg.DemoteFraction, consolidationCfg.DemoteFloor = tc.fraction, tc.sweepCap
			seedMixedTenant(t, rdb, tc.dated, tc.undated, tc.stale)
			held := consolidationMetrics.rankFloorHeld.Load()
			incomplete := consolidationMetrics.rankIncomplete.Load()

			moved, err := consolidateTenantRanked(context.Background(), rdb, "t1")
			if err != nil || moved != tc.want {
				t.Fatalf("moved %d (%v), want %d", moved, err, tc.want)
			}
			archived := archivedIDs(t, rdb)
			if len(archived) != tc.want {
				t.Fatalf("archived %v, want %d records", archived, tc.want)
			}
			for i := tc.dated - tc.want; i < tc.dated; i++ {
				if id := fmt.Sprintf("doc-%03d", i); !archived[id] {
					t.Errorf("%s is among the oldest dated records but stayed active", id)
				}
			}
			if got := consolidationMetrics.rankFloorHeld.Load() - held; got != uint64(tc.held) {
				t.Errorf("rank_floor_held rose by %d, want %d", got, tc.held)
			}
			if got := consolidationMetrics.rankIncomplete.Load() - incomplete; got != 0 {
				t.Errorf("rank_incomplete rose by %d, want 0", got)
			}
		})
	}
}

// Undated records must not vouch for members that could not be read, and a
// record that exists but cannot be scored always stops the sweep.
func TestRankCutUndatedDoesNotHideGaps(t *testing.T) {
	ctx := context.Background()
	key := vecKey("t1", "undated-000")
	for _, tc := range []struct {
		name                  string
		dated, undated, stale int
		damage                func(*redis.Client) error
	}{
		{"mostly stale", 5, 60, 35, nil},
		// Five members are dated or gone. Half is 2.5, so two dated are too few.
		{"rounds up", 2, 1, 3, nil},
		{"stale without undated", 39, 0, 1, nil},
		{"wrong type", 39, 61, 0, func(rdb *redis.Client) error {
			if err := rdb.Del(ctx, key).Err(); err != nil {
				return err
			}
			return rdb.Set(ctx, key, "broken", 0).Err()
		}},
		{"malformed date", 39, 61, 0, func(rdb *redis.Client) error {
			return rdb.HSet(ctx, key, "created_at", "broken", "created_at_state", "").Err()
		}},
		{"no date and no state", 39, 61, 0, func(rdb *redis.Client) error {
			return rdb.HDel(ctx, key, "created_at", "created_at_state").Err()
		}},
		{"no embedding", 39, 61, 0, func(rdb *redis.Client) error {
			return rdb.HDel(ctx, key, "embedding").Err()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rdb := newTestRedis(t)
			rankCutConfig(t, 0)
			consolidationCfg.DemoteFraction = 0.5
			seedMixedTenant(t, rdb, tc.dated, tc.undated, tc.stale)
			if tc.damage != nil {
				if err := tc.damage(rdb); err != nil {
					t.Fatal(err)
				}
			}
			incomplete := consolidationMetrics.rankIncomplete.Load()
			moved, err := consolidateTenantRanked(ctx, rdb, "t1")
			if moved != 0 || !errors.Is(err, errRankSweepSkipped) {
				t.Fatalf("moved %d (%v), want the sweep skipped", moved, err)
			}
			if archived := archivedIDs(t, rdb); len(archived) != 0 {
				t.Fatalf("skipped sweep archived %v", archived)
			}
			if got := consolidationMetrics.rankIncomplete.Load() - incomplete; got != 1 {
				t.Errorf("rank_incomplete rose by %d, want 1", got)
			}
		})
	}
}

// Undated records from an archive import do not block the flush endpoint.
func TestFlushRanksTenantWithImportedUndatedRecords(t *testing.T) {
	f := newRecallFixture(t)
	rankCutConfig(t, 0)
	consolidationCfg.DemoteFraction = 0.5
	f.store(t, "new", "ordinary synthetic store", "writer", nil, 1)
	archive := map[string]string{"old.md": unknownTestDoc(vaultMarkdownDoc{
		ID: "old", AgentID: "agent-1", CreatedAt: "2001-01-01T00:00:00Z", Text: "dated body"})}
	for i := 0; i < 4; i++ {
		id := fmt.Sprintf("undated-%d", i)
		archive[id+".md"] = unknownTestDoc(vaultMarkdownDoc{
			ID: id, AgentID: "agent-1", CreatedAtState: "unknown", Text: "undated body " + id})
	}
	if status, resp := importArchiveRaw(t, f.s, "t1", archive); status != http.StatusOK {
		t.Fatalf("import: %d %v", status, resp)
	}
	r := httptest.NewRequest(http.MethodPost, "/vault/flush-working-memory", strings.NewReader(`{"tenant_id":"t1"}`))
	r.Header.Set(f.s.config.Auth.APIKeyHeader, "test-key")
	r.Header.Set(f.s.config.Auth.TenantHeader, "t1")
	w := httptest.NewRecorder()
	f.s.handleVaultFlush(w, r)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"promoted":1`) {
		t.Fatalf("flush: %d %s", w.Code, w.Body)
	}
	if archived := archivedIDs(t, f.s.rdb); len(archived) != 1 || !archived["old"] {
		t.Fatalf("archived %v, want only the oldest dated record", archived)
	}
}

// vaultBeforeFirstMove archives other records just before the sweep's first
// move, as a concurrent sweep would.
type vaultBeforeFirstMove struct {
	rdb   *redis.Client
	ids   []string
	fired bool
}

func (h *vaultBeforeFirstMove) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *vaultBeforeFirstMove) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (h *vaultBeforeFirstMove) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if args := cmd.Args(); !h.fired && cmd.Name() == "evalsha" && args[1] == bm25MoveScript.Hash() {
			h.fired = true
			for _, id := range h.ids {
				if _, err := moveActiveToVault(ctx, h.rdb, "t1", id); err != nil {
					return err
				}
			}
		}
		return next(ctx, cmd)
	}
}

// Each move rechecks the floor against the set's cardinality, which also counts
// stale members. Those must not stand in for active records.
func TestRankCutFloorAtMoveIgnoresStaleMembers(t *testing.T) {
	rdb := newTestRedis(t)
	rankCutConfig(t, 17)
	consolidationCfg.DemoteFraction = 0.5
	seedMixedTenant(t, rdb, 10, 10, 2)
	hook := &vaultBeforeFirstMove{rdb: rdb, ids: []string{"doc-000", "doc-001"}}
	rdb.AddHook(hook)
	moved, err := consolidateTenantRanked(context.Background(), rdb, "t1")
	if err != nil || !hook.fired {
		t.Fatalf("fired=%v err=%v", hook.fired, err)
	}
	if live := 20 - len(archivedIDs(t, rdb)); live != 17 || moved != 1 {
		t.Fatalf("%d records left active after %d moves, want 17 after 1", live, moved)
	}
}

// A dated record read after it was ranked stays active in a mixed tenant too.
func TestRankCutMixedTenantRechecksActivation(t *testing.T) {
	rdb := newTestRedis(t)
	rankCutConfig(t, 0)
	seedMixedTenant(t, rdb, 10, 5, 0)
	hook := &readBeforeVaultMove{rdb: rdb, docID: "doc-009"}
	rdb.AddHook(hook)
	moved, err := consolidateTenantRanked(context.Background(), rdb, "t1")
	if err != nil || moved != 1 || !hook.fired {
		t.Fatalf("moved %d fired=%v (%v), want only the unread record", moved, hook.fired, err)
	}
	requireTier(t, rdb, "doc-009", true)
	requireTier(t, rdb, "doc-008", false)
}
