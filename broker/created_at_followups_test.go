package main

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

// Known archive instants keep sub-second precision and lowercase RFC3339
// separators; zone-less shapes keep the historical UTC reading.
func TestNormalizeKnownCreatedAtKeepsFullPrecision(t *testing.T) {
	for raw, want := range map[string]string{
		"2024-01-01T00:00:00.123456789Z": "2024-01-01T00:00:00.123456789Z",
		"2024-01-01T02:00:00.5+02:00":    "2024-01-01T00:00:00.5Z",
		"2024-01-01t00:00:00.25z":        "2024-01-01T00:00:00.25Z",
		"  2024-01-01T00:00:00Z ":        "2024-01-01T00:00:00Z",
		"1704067200":                     "2024-01-01T00:00:00Z",
		"2024-01-01 00:00:00":            "2024-01-01T00:00:00Z",
		"2024-01-01T00:00:00":            "2024-01-01T00:00:00Z",
		"2024-01-01":                     "2024-01-01T00:00:00Z",
		"9999-12-31T23:59:59.999999999Z": "9999-12-31T23:59:59.999999999Z",
		"0001-01-01T00:00:00Z":           "0001-01-01T00:00:00Z",
	} {
		got, ok := normalizeKnownCreatedAt(raw)
		if !ok || got != want {
			t.Errorf("normalizeKnownCreatedAt(%q) = %q, %v; want %q", raw, got, ok, want)
		}
	}
}

// A value whose UTC year cannot be written as a four-digit RFC3339 year is
// malformed, whether it comes from a huge Unix second count or offset rollover.
func TestNormalizeKnownCreatedAtRejectsOutOfRangeYears(t *testing.T) {
	for _, raw := range []string{
		"253402300800",              // 10000-01-01 in Unix seconds
		"-62135596801",              // one second before 0001-01-01
		"0001-01-01T00:00:00+01:00", // rolls back to year 0 in UTC
		"9999-12-31T23:00:00-05:00", // rolls forward to year 10000 in UTC
		"not-a-date",
		"unknown",
		"",
	} {
		if got, ok := normalizeKnownCreatedAt(raw); ok {
			t.Errorf("normalizeKnownCreatedAt(%q) = %q, want rejection", raw, got)
		}
	}
	if got := displayCreatedAt("253402300800"); got != "253402300800" {
		t.Fatalf("out-of-range legacy seconds displayed as %q", got)
	}
}

// Import preflight rejects a malformed or out-of-range declared date rather
// than storing it or replacing it with import time. Nothing is written.
func TestVaultImportRejectsMalformedAndOutOfRangeCreatedAt(t *testing.T) {
	for _, raw := range []string{"yesterday", "253402300800", "9999-12-31T23:00:00-05:00"} {
		for _, state := range []string{"", "known"} {
			f := newRecallFixture(t)
			ctx := context.Background()
			doc := unknownTestDoc(vaultMarkdownDoc{ID: "bad-date", CreatedAt: raw, CreatedAtState: state, Text: "body"})
			status, resp := importArchiveRaw(t, f.s, "t1", map[string]string{"bad.md": doc})
			if status != http.StatusBadRequest || resp["stored"] != float64(0) {
				t.Fatalf("created_at=%q state=%q: status=%d response=%v", raw, state, status, resp)
			}
			if n := f.s.rdb.Exists(ctx, vecKey("t1", "bad-date")).Val(); n != 0 {
				t.Fatalf("created_at=%q state=%q: rejected record was stored", raw, state)
			}
		}
	}
}

// A restored archive keeps the exact sub-second instant it carried.
func TestVaultImportPreservesSubsecondCreatedAt(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	doc := unknownTestDoc(vaultMarkdownDoc{ID: "nano", CreatedAt: "2024-03-04T05:06:07.123456789Z", Text: "precise"})
	status, resp := importArchiveRaw(t, f.s, "t1", map[string]string{"nano.md": doc})
	if status != http.StatusOK || resp["stored"] != float64(1) {
		t.Fatalf("status=%d response=%v", status, resp)
	}
	fields := f.s.rdb.HGetAll(ctx, vecKey("t1", "nano")).Val()
	if fields["created_at"] != "2024-03-04T05:06:07.123456789Z" || fields["created_at_state"] != "" {
		t.Fatalf("restored fields = %+v", fields)
	}
}

// Ordering is by instant, not by string: fractions of different widths,
// offsets and legacy Unix seconds interleave correctly, and unknown or
// malformed values sort before every known date.
func TestCompareMemoryCreatedAtOrdersByInstant(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"2024-01-01T00:00:00.5Z", "2024-01-01T00:00:00Z", 1},     // "." sorts below "Z" as a string
		{"2024-01-01T00:00:00.10Z", "2024-01-01T00:00:00.9Z", -1}, // width differs
		{"2024-01-01T02:00:00+02:00", "2024-01-01T00:00:00Z", 0},  // same instant
		{"1704067200", "2023-12-31T23:59:59Z", 1},                 // legacy seconds
		{"", "1970-01-01T00:00:00Z", -1},
		{"garbage", "", 0},
	}
	for _, c := range cases {
		if got := compareMemoryCreatedAt(c.a, c.b); got != c.want {
			t.Errorf("compare(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
		if got := compareMemoryCreatedAt(c.b, c.a); got != -c.want {
			t.Errorf("compare(%q, %q) = %d, want %d", c.b, c.a, got, -c.want)
		}
	}
}

// Agent memory listings sort newest first by instant and break ties on ID,
// so unknown-time records and identical instants list deterministically.
func TestRecentAgentMemoriesOrderByInstantThenID(t *testing.T) {
	ctx := context.Background()
	rdb := newTestRedis(t)
	for _, rec := range []struct{ id, at, state string }{
		{"b-unknown", "", "unknown"},
		{"a-unknown", "", "unknown"},
		{"whole", "2024-01-01T00:00:00Z", "known"},
		{"half", "2024-01-01T00:00:00.5Z", "known"},
		{"same-z", "2024-01-01T00:00:00.5Z", "known"},
		{"seconds", "1704067201", "known"},
	} {
		if err := storeVec(ctx, rdb, "t1", storedVector{
			ID: rec.id, AgentID: "agent-1", Text: rec.id, Embedding: []float32{1, 0},
			Metadata: json.RawMessage(`{}`), CreatedAt: rec.at, CreatedAtState: rec.state,
		}); err != nil {
			t.Fatal(err)
		}
	}
	items, err := recentAgentMemories(ctx, rdb, "t1", "agent-1", 10)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, it := range items {
		got = append(got, it.ID)
	}
	want := []string{"seconds", "half", "same-z", "whole", "a-unknown", "b-unknown"}
	if len(got) != len(want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order = %v, want %v", got, want)
		}
	}
}

// The manifest's recent list uses the same instant-then-ID order.
func TestManifestRecentSortMatchesComparator(t *testing.T) {
	recent := []manifestRecentItem{
		{ID: "b", CreatedAt: "2024-01-01T00:00:00Z"},
		{ID: "z", CreatedAt: ""},
		{ID: "a", CreatedAt: "2024-01-01T00:00:00Z"},
		{ID: "c", CreatedAt: "2024-01-01T00:00:00.1Z"},
	}
	sortManifestRecent(recent)
	got := []string{recent[0].ID, recent[1].ID, recent[2].ID, recent[3].ID}
	if got[0] != "c" || got[1] != "a" || got[2] != "b" || got[3] != "z" {
		t.Fatalf("manifest recent order = %v, want [c a b z]", got)
	}
}

// An ordinary update of a legacy record that predates created_at must not
// date it at the write time. The record becomes explicitly unknown, which is
// how export already represents it.
func TestLegacyRecordUpdateDoesNotInventCreatedAt(t *testing.T) {
	ctx := context.Background()
	rdb := newTestRedis(t)
	const tenant, id = "t1", "legacy-no-time"
	if err := rdb.HSet(ctx, vecKey(tenant, id), "text", "old body", "embedding", "[1,0]",
		"metadata", "{}", "revision", "1", "access_count", "1").Err(); err != nil {
		t.Fatal(err)
	}
	if err := rdb.SAdd(ctx, vecSetKey(tenant), id).Err(); err != nil {
		t.Fatal(err)
	}
	if err := storeVec(ctx, rdb, tenant, storedVector{
		ID: id, Text: "new body", Embedding: []float32{1, 0}, Metadata: json.RawMessage(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	fields := rdb.HGetAll(ctx, vecKey(tenant, id)).Val()
	if fields["text"] != "new body" {
		t.Fatalf("update not applied: %+v", fields)
	}
	if fields["created_at"] != "" || fields["created_at_state"] != "unknown" {
		t.Fatalf("legacy update invented a creation time: created_at=%q state=%q",
			fields["created_at"], fields["created_at_state"])
	}

	// A record with a known time keeps it across an ordinary update.
	const known = "known-time"
	if err := storeVec(ctx, rdb, tenant, storedVector{
		ID: known, Text: "v1", Embedding: []float32{1, 0}, Metadata: json.RawMessage(`{}`),
		CreatedAt: "2020-05-06T07:08:09.5Z", CreatedAtState: "known",
	}); err != nil {
		t.Fatal(err)
	}
	if err := storeVec(ctx, rdb, tenant, storedVector{
		ID: known, Text: "v2", Embedding: []float32{1, 0}, Metadata: json.RawMessage(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	kf := rdb.HGetAll(ctx, vecKey(tenant, known)).Val()
	if kf["text"] != "v2" || kf["created_at"] != "2020-05-06T07:08:09.5Z" || kf["created_at_state"] != "" {
		t.Fatalf("known-time update fields = %+v", kf)
	}
}
