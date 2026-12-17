package main

import (
	"context"
	"errors"
	"testing"
)

// Use the store directly. The importer normally skips existing active IDs.
// This pins the order in the store script: the stored known time must replace
// an incoming unknown BEFORE the same-content check, or the replay is seen as
// a change and bumps the revision and history.
func TestStoreUnknownReplayKeepsKnownRevision(t *testing.T) {
	ctx := context.Background()
	rdb := newTestRedis(t)
	const known = "2024-05-06T07:08:09.123456789Z"
	var receipt memoryWriteReceipt
	sv := storedVector{ID: "known", Text: "same body", Embedding: []float32{1, 0}, CreatedAt: known, CreatedAtState: "known", Receipt: &receipt}
	if err := storeVec(ctx, rdb, "t1", sv); err != nil {
		t.Fatal(err)
	}
	key := vecKey("t1", sv.ID)
	before := rdb.HGetAll(ctx, key).Val()
	sv.CreatedAt, sv.CreatedAtState = "", "unknown"
	if err := storeVec(ctx, rdb, "t1", sv); err != nil {
		t.Fatal(err)
	}
	after := rdb.HGetAll(ctx, key).Val()
	if receipt.Changed || receipt.Revision != 1 || after["created_at"] != known || after["created_at_state"] != "" ||
		after["index_revision"] != before["index_revision"] || after["updated_at"] != before["updated_at"] ||
		rdb.LLen(ctx, memoryVersionsKey("t1", sv.ID)).Val() != 0 {
		t.Fatalf("replay changed stored version: receipt=%+v fields=%v", receipt, after)
	}
}

func TestRehydrateLegacyUndatedRetry(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	rdb := f.s.rdb
	const id = "undated"
	cold, active := memoryVaultKey("t1", id), vecKey("t1", id)
	if err := rdb.HSet(ctx, cold, "text", "legacy body", "embedding", "[1,0]").Err(); err != nil {
		t.Fatal(err)
	}
	interrupted := errors.New("interrupted after projection")
	err := rehydrateVaultDocWithAfterProjection(ctx, rdb, "t1", id, func() error { return interrupted })
	if !errors.Is(err, interrupted) {
		t.Fatalf("first restore: %v", err)
	}
	if err := rehydrateVaultDoc(ctx, rdb, "t1", id); err != nil {
		t.Fatal(err)
	}
	fields := rdb.HGetAll(ctx, active).Val()
	if value, present := fields["created_at"]; !present || value != "" || fields["created_at_state"] != "unknown" || fields["text"] != "legacy body" || rdb.Exists(ctx, cold).Val() != 0 {
		t.Fatalf("incomplete restore: %v", fields)
	}
}

func TestRehydrateDistinctUndatedRecordsConflict(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	rdb := f.s.rdb
	const id = "same-id"
	cold, active := memoryVaultKey("t1", id), vecKey("t1", id)
	for key, body := range map[string]string{cold: "old", active: "new"} {
		if err := rdb.HSet(ctx, key, "text", body, "embedding", "[1,0]", "created_at", "", "created_at_state", "unknown", "revision", "1").Err(); err != nil {
			t.Fatal(err)
		}
	}
	if err := rehydrateVaultDoc(ctx, rdb, "t1", id); !errors.Is(err, errVaultRehydrateConflict) {
		t.Fatalf("restore error = %v, want conflict", err)
	}
	if rdb.HGet(ctx, active, "text").Val() != "new" || rdb.Exists(ctx, cold).Val() != 1 {
		t.Fatal("conflict changed a record")
	}
}

// The restore guard reads a missing revision as "1"; the post-restore check
// must agree, or an admitted retry is mutated and then reported as a conflict
// on every attempt.
func TestRehydrateMissingRevisionMatchesDefault(t *testing.T) {
	for _, created := range []string{"", "2024-05-06T07:08:09Z"} {
		f := newRecallFixture(t)
		ctx := context.Background()
		rdb := f.s.rdb
		const id = "rev-default"
		cold, active := memoryVaultKey("t1", id), vecKey("t1", id)
		state := ""
		if created == "" {
			state = "unknown"
		}
		if err := rdb.HSet(ctx, cold, "text", "body", "embedding", "[1,0]", "created_at", created).Err(); err != nil {
			t.Fatal(err)
		}
		if err := rdb.HSet(ctx, active, "text", "body", "embedding", "[1,0]", "created_at", created, "created_at_state", state, "revision", "1").Err(); err != nil {
			t.Fatal(err)
		}
		if err := rehydrateVaultDoc(ctx, rdb, "t1", id); err != nil {
			t.Fatalf("created_at=%q: restore error = %v", created, err)
		}
		if rdb.Exists(ctx, cold).Val() != 0 || rdb.HGet(ctx, active, "revision").Val() != "1" {
			t.Fatalf("created_at=%q: restore incomplete: %v", created, rdb.HGetAll(ctx, active).Val())
		}
	}
}

func TestRehydrateUndatedChangedDuringProjection(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	rdb := f.s.rdb
	const id = "undated-change"
	cold, active := memoryVaultKey("t1", id), vecKey("t1", id)
	if err := rdb.HSet(ctx, cold, "text", "first", "embedding", "[1,0]", "created_at", "", "created_at_state", "unknown").Err(); err != nil {
		t.Fatal(err)
	}
	err := rehydrateVaultDocWithAfterProjection(ctx, rdb, "t1", id, func() error {
		return rdb.HSet(ctx, active, "text", "replacement").Err()
	})
	if !errors.Is(err, errVaultRehydrateConflict) || rdb.Exists(ctx, cold).Val() != 1 {
		t.Fatalf("expected conflict and retained vault copy, got %v", err)
	}
}

func TestLegacyCreationFallbackMatchesUpdateWindow(t *testing.T) {
	rec := memoryRecordFromFields("legacy", "active", map[string]string{"created_at": "1704067200"})
	const instant = "2024-01-01T00:00:00Z"
	window := memoryFilters{UpdatedAfter: instant, UpdatedBefore: instant}
	if rec.CreatedAt != instant || rec.UpdatedAt != instant || !window.matches(rec) {
		t.Fatalf("creation and update fallback disagree: created=%q updated=%q", rec.CreatedAt, rec.UpdatedAt)
	}
	undated := memoryRecordFromFields("unknown", "active", map[string]string{"created_at_state": "unknown"})
	if undated.UpdatedAt != "" || window.matches(undated) {
		t.Fatal("missing time matched dated window")
	}
}

func TestMemoryFilterDistinguishesFirstInstantFromOmittedBound(t *testing.T) {
	const first = "0001-01-01T00:00:00Z"
	const later = "0001-01-01T00:00:00.000000001Z"
	for _, window := range []memoryFilters{{CreatedAfter: later, CreatedBefore: first}, {UpdatedAfter: later, UpdatedBefore: first}} {
		if window.validate() == nil {
			t.Fatalf("accepted reversed range: %+v", window)
		}
	}
	window := memoryFilters{CreatedBefore: first}
	if window.validate() != nil || !window.matches(memoryRecord{CreatedAt: first}) || window.matches(memoryRecord{CreatedAt: later}) {
		t.Fatal("earliest supported timestamp was not an inclusive endpoint")
	}
}
