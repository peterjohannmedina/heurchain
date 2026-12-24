package main

import (
	"context"
	"net/http"
	"testing"

	"github.com/redis/go-redis/v9"
)

// readBeforeEveryVaultMove counts one more read before each vault move, so
// the scored snapshot is stale on every attempt.
type readBeforeEveryVaultMove struct {
	rdb   *redis.Client
	docID string
	moves int
}

func (h *readBeforeEveryVaultMove) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *readBeforeEveryVaultMove) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (h *readBeforeEveryVaultMove) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if args := cmd.Args(); cmd.Name() == "evalsha" && len(args) > 1 && args[1] == bm25MoveScript.Hash() {
			h.moves++
			if err := h.rdb.HIncrBy(ctx, vecKey("t1", h.docID), "access_count", 1).Err(); err != nil {
				return err
			}
		}
		return next(ctx, cmd)
	}
}

// A record that changes on every attempt stays active and is a retryable
// conflict, not a server failure.
func TestPromoteContendedRecordIsConflict(t *testing.T) {
	f := newRecallFixture(t)
	seedColdRecord(t, f.s.rdb, "busy")
	hook := &readBeforeEveryVaultMove{rdb: f.s.rdb, docID: "busy"}
	f.s.rdb.AddHook(hook)

	const want = "memory changed during promotion; retry the request"
	if code, out := promoteCall(t, f, "busy"); code != http.StatusConflict || out["error"] != want {
		t.Errorf("REST %d %v, want 409 %q", code, out, want)
	}
	if got := callVaultMCP(t, f.s, "heurchain_promote", map[string]any{"id": "busy"}, true); got != want {
		t.Errorf("MCP error %q, want %q", got, want)
	}
	if hook.moves != 6 {
		t.Errorf("vault moves attempted: %d, want 3 per call", hook.moves)
	}
	requireTier(t, f.s.rdb, "busy", true)
}

// An active copy that came back after a forget (an older broker or a Redis
// restore) must read as forgotten, and must not be copied to the vault.
func TestPromoteForgottenResidueIsNotFound(t *testing.T) {
	f := newRecallFixture(t)
	seedColdRecord(t, f.s.rdb, "residue")
	if err := f.s.rdb.Set(context.Background(), memoryTombstoneKey("t1", "residue"), "{}", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if code, out := promoteCall(t, f, "residue"); code != http.StatusNotFound || out["error"] != "memory not found" {
		t.Errorf("REST %d %v, want 404 memory not found", code, out)
	}
	requireMemoryKey(t, f.s, memoryVaultKey("t1", "residue"), 0)
}
