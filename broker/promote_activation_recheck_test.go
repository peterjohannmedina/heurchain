package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// readBeforeVaultMove interleaves an ordinary read of one record after its
// activation was scored and immediately before the atomic vault move. It
// fires once, inside the Redis client, so the order is deterministic.
type readBeforeVaultMove struct {
	rdb   *redis.Client
	docID string
	fired bool
}

func (h *readBeforeVaultMove) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *readBeforeVaultMove) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (h *readBeforeVaultMove) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		args := cmd.Args()
		if !h.fired && cmd.Name() == "evalsha" && len(args) > 3 &&
			args[1] == bm25MoveScript.Hash() && args[3] == vecKey("t1", h.docID) {
			h.fired = true
			// A burst of reads makes the record clearly hot.
			if err := h.rdb.HSet(ctx, vecKey("t1", h.docID), "access_count", "1000000000").Err(); err != nil {
				return err
			}
		}
		return next(ctx, cmd)
	}
}

// seedColdRecord writes a synthetic record last read once, 30 days ago, which
// scores far below the default promotion threshold.
func seedColdRecord(t *testing.T, rdb *redis.Client, id string) {
	t.Helper()
	ctx := context.Background()
	created := time.Now().UTC().Add(-30 * 24 * time.Hour).Format(time.RFC3339)
	if err := rdb.HSet(ctx, vecKey("t1", id), "created_at", created, "access_count", "1",
		"text", "synthetic body", "embedding", "[1,0]", "metadata", "{}", "index_revision", "r1").Err(); err != nil {
		t.Fatal(err)
	}
	if err := rdb.SAdd(ctx, vecSetKey("t1"), id).Err(); err != nil {
		t.Fatal(err)
	}
}

func requireTier(t *testing.T, rdb *redis.Client, id string, active bool) {
	t.Helper()
	ctx := context.Background()
	member, err := rdb.SIsMember(ctx, vecSetKey("t1"), id).Result()
	if err != nil {
		t.Fatal(err)
	}
	live, _ := rdb.Exists(ctx, vecKey("t1", id)).Result()
	vaulted, _ := rdb.Exists(ctx, memoryVaultKey("t1", id)).Result()
	if active && (!member || live != 1 || vaulted != 0) {
		t.Fatalf("%s should stay active: member=%v live=%d vaulted=%d", id, member, live, vaulted)
	}
	if !active && (member || live != 0 || vaulted != 1) {
		t.Fatalf("%s should be vaulted: member=%v live=%d vaulted=%d", id, member, live, vaulted)
	}
}

// A record read after it was scored must not be archived on the stale score,
// on any path that moves records to the vault. Unchanged cold records still move.
func TestPromotionRechecksActivationBeforeMove(t *testing.T) {
	for _, path := range []string{"promote", "threshold", "rank"} {
		t.Run(path, func(t *testing.T) {
			f := newRecallFixture(t)
			rdb := f.s.rdb
			orig := consolidationCfg
			cp := *orig
			cp.PromotionThreshold, cp.DecayDefault, cp.PromoteLive = -2.0, 1.0, true
			cp.DemoteFraction, cp.DemoteFloor, cp.DemoteMinWorkingSet = 0.7, 1000, 0
			consolidationCfg = &cp
			t.Cleanup(func() { consolidationCfg = orig })

			seedColdRecord(t, rdb, "hot")
			if path != "promote" {
				// The rank cut selects the two cold records, not the warm one.
				seedColdRecord(t, rdb, "control")
				seedColdRecord(t, rdb, "warm")
				if err := rdb.HSet(context.Background(), vecKey("t1", "warm"), "access_count", "1000000000").Err(); err != nil {
					t.Fatal(err)
				}
			}
			hook := &readBeforeVaultMove{rdb: rdb, docID: "hot"}
			rdb.AddHook(hook)

			ctx := context.Background()
			switch path {
			case "promote":
				req := httptest.NewRequest(http.MethodPost, "/promote", strings.NewReader(`{"tenant_id":"t1","doc_id":"hot"}`))
				req.Header.Set(f.s.config.Auth.APIKeyHeader, "test-key")
				req.Header.Set(f.s.config.Auth.TenantHeader, "t1")
				w := httptest.NewRecorder()
				f.s.handlePromote(w, req)
				var receipt map[string]any
				if err := json.Unmarshal(w.Body.Bytes(), &receipt); err != nil || w.Code != http.StatusOK {
					t.Fatalf("promote: HTTP %d %q: %v", w.Code, w.Body, err)
				}
				score, numeric := receipt["activation"].(float64)
				if receipt["promoted"] != false || !numeric || score < consolidationCfg.PromotionThreshold {
					t.Fatalf("promoted on a stale score: %s", w.Body)
				}
			case "threshold", "rank":
				sweep := consolidateTenant
				if path == "rank" {
					sweep = consolidateTenantRanked
				}
				moved, err := sweep(ctx, rdb, "t1")
				if err != nil || moved != 1 {
					t.Fatalf("sweep moved %d (%v), want only the unchanged control", moved, err)
				}
				requireTier(t, rdb, "control", false)
				requireTier(t, rdb, "warm", true)
			}
			if !hook.fired {
				t.Fatal("no vault move was attempted for the hot record")
			}
			requireTier(t, rdb, "hot", true)
			if got, _ := rdb.HGet(ctx, vecKey("t1", "hot"), "access_count").Result(); got != "1000000000" {
				t.Fatalf("read count lost: %q", got)
			}
		})
	}
}

// Without an intervening read, explicit promotion still archives a cold record.
func TestPromotionMovesUnchangedColdRecord(t *testing.T) {
	f := newRecallFixture(t)
	seedColdRecord(t, f.s.rdb, "cold")
	moved, score, err := promoteSingleDoc(context.Background(), f.s.rdb, "t1", "cold")
	if err != nil || !moved || score >= consolidationCfg.PromotionThreshold {
		t.Fatalf("cold record: moved=%v score=%v err=%v", moved, score, err)
	}
	requireTier(t, f.s.rdb, "cold", false)
	if _, _, err := promoteSingleDoc(context.Background(), f.s.rdb, "t1", "cold"); err == nil || !strings.Contains(fmt.Sprint(err), "not found") {
		t.Fatalf("second promotion of a vaulted record: %v", err)
	}
}
