package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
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

// The sub-nanosecond check reads only the fraction's own digit run, never the
// zone offset after it. Digits beyond the ninth must be zero.
func TestNormalizeKnownCreatedAtFractionWidths(t *testing.T) {
	zones := map[string]int{"Z": 0, "+05:30": 5*3600 + 30*60, "-08:00": -8 * 3600, "+05:45": 5*3600 + 45*60}
	for n := 1; n <= 12; n++ {
		kept := n
		if kept > 9 {
			kept = 9
		}
		frac := "123456789"[:kept] + strings.Repeat("0", n-kept)
		nanos, _ := strconv.Atoi("123456789"[:kept] + strings.Repeat("0", 9-kept))
		for zone, offset := range zones {
			raw := "2024-03-04T05:06:07." + frac + zone
			want := time.Date(2024, 3, 4, 5, 6, 7, nanos, time.FixedZone("", offset)).UTC().Format(time.RFC3339Nano)
			if got, ok := normalizeKnownCreatedAt(raw); !ok || got != want {
				t.Errorf("normalizeKnownCreatedAt(%q) = %q, %v; want %q", raw, got, ok, want)
			}
			if n < 10 {
				continue
			}
			for _, bad := range []string{
				"123456789" + strings.Repeat("0", n-10) + "1", // last digit nonzero
				"1234567891" + strings.Repeat("0", n-10),      // tenth digit nonzero
			} {
				raw := "2024-03-04T05:06:07." + bad + zone
				if got, ok := normalizeKnownCreatedAt(raw); ok {
					t.Errorf("normalizeKnownCreatedAt(%q) = %q, want rejection", raw, got)
				}
			}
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

// The digit count selects the form of an integer date; every other integer is
// refused, not guessed.
func TestNormalizeKnownCreatedAtIntegerContract(t *testing.T) {
	for _, tc := range importIntegerVectors {
		got, ok := normalizeKnownCreatedAt(tc.in)
		if got != tc.want || ok != (tc.want != "") {
			t.Errorf("normalizeKnownCreatedAt(%q) = %q, %v; want %q", tc.in, got, ok, tc.want)
		}
	}
	// Reading stored data is unchanged: only the import normalizer is strict.
	for raw, want := range map[string]int64{"999999999": 999999999, "2024": 2024, "20240115": 20240115, "-1": -1} {
		if got, ok := parseCreatedAt(raw); !ok || got.Unix() != want {
			t.Errorf("parseCreatedAt(%q) = %v, %v", raw, got, ok)
		}
	}
}

// Every vector through the import endpoint. One refused date fails preflight
// with the value and the accepted forms named, and the valid record beside it
// is not written either.
func TestVaultImportIntegerCreatedAtContract(t *testing.T) {
	ctx := context.Background()
	f := newRecallFixture(t)
	for i, tc := range importIntegerVectors {
		for _, state := range []string{"", "known"} {
			good, id := fmt.Sprintf("good-%d%s", i, state), fmt.Sprintf("tested-%d%s", i, state)
			status, resp := importArchiveRaw(t, f.s, "t1", map[string]string{
				"good.md":   unknownTestDoc(vaultMarkdownDoc{ID: good, CreatedAt: "2024-01-01", Text: "body"}),
				"tested.md": unknownTestDoc(vaultMarkdownDoc{ID: id, CreatedAt: tc.in, CreatedAtState: state, Text: "body"}),
			})
			if tc.want != "" {
				fields := f.s.rdb.HGetAll(ctx, vecKey("t1", id)).Val()
				if status != http.StatusOK || resp["stored"] != float64(2) || fields["created_at"] != tc.want || fields["created_at_state"] != "" {
					t.Errorf("created_at=%q state=%q: status=%d response=%v fields=%v; want %q", tc.in, state, status, resp, fields, tc.want)
				}
				continue
			}
			reason, _ := resp["reason"].(string)
			if status != http.StatusBadRequest || resp["stored"] != float64(0) || resp["failed"] != float64(1) {
				t.Errorf("created_at=%q state=%q: status=%d response=%v", tc.in, state, status, resp)
			}
			for _, part := range []string{
				"tested.md", strconv.Quote(strings.TrimSpace(tc.in)), "8-digit YYYYMMDD",
				"10-digit Unix seconds", "13-digit Unix milliseconds", "created_at_state: unknown",
			} {
				if !strings.Contains(reason, part) {
					t.Errorf("created_at=%q state=%q: reason %q does not name %q", tc.in, state, reason, part)
				}
			}
			if n := f.s.rdb.Exists(ctx, vecKey("t1", good), vecKey("t1", id)).Val(); n != 0 {
				t.Errorf("created_at=%q state=%q: %d records were stored", tc.in, state, n)
			}
		}
	}
}

// An archive this broker writes always restores: a stored integer keeps the
// instant it stands for, from either tier, through export and import.
func TestVaultRoundTripKeepsStoredIntegerCreatedAt(t *testing.T) {
	ctx := context.Background()
	src, dst := newRecallFixture(t), newRecallFixture(t)
	for i, tc := range exportIntegerVectors {
		id := fmt.Sprintf("legacy-%d", i)
		key := memoryVaultKey("t1", id)
		if i%2 == 0 {
			key = vecKey("t1", id)
			src.s.rdb.SAdd(ctx, vecSetKey("t1"), id)
		}
		if err := src.s.rdb.HSet(ctx, key, "text", "legacy body", "metadata", "{}", "embedding", "[1,0]", "created_at", tc.stored).Err(); err != nil {
			t.Fatal(err)
		}
	}
	archive := exportVault(t, src.s, "t1")
	all := ""
	for _, md := range archive {
		all += md
	}
	for i, tc := range exportIntegerVectors {
		want := fmt.Sprintf("id: legacy-%d\ntenant: t1\nagent_id: unspecified\ncreated_at: %s\n", i, tc.archived)
		if tc.archived == "" {
			want += "created_at_state: unknown\n"
		}
		if !strings.Contains(all, want) {
			t.Errorf("stored %q: archive does not contain %q", tc.stored, want)
		}
	}
	status, resp := importArchiveRaw(t, dst.s, "t1", archive)
	if status != http.StatusOK || resp["stored"] != float64(len(exportIntegerVectors)) {
		t.Fatalf("own archive refused: status=%d response=%v", status, resp)
	}
	for i, tc := range exportIntegerVectors {
		fields := dst.s.rdb.HGetAll(ctx, vecKey("t1", fmt.Sprintf("legacy-%d", i))).Val()
		if fields["created_at"] != tc.restored || (fields["created_at_state"] == "unknown") != (tc.restored == "") {
			t.Errorf("stored %q restored as %q state %q; want %q", tc.stored, fields["created_at"], fields["created_at_state"], tc.restored)
		}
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

// A tenant holding both dated and undated active records must not have the
// relative cut decided for it. With 3 dated and 7 undated records and a 0.3
// fraction, exempting the undated records would vault all 3 dated ones. Until
// undated demotion is decided, the ranked sweep skips the tenant instead, as
// it does for any record without a readable creation time.
func TestRankCutSkipsTenantWithUndatedRecords(t *testing.T) {
	ctx := context.Background()
	rdb := newTestRedis(t)
	const tenant = "t1"
	var ids []string
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("dated-%d", i)
		ids = append(ids, id)
		created := time.Now().UTC().Add(-time.Duration(i+1) * 24 * time.Hour).Format(time.RFC3339)
		if err := storeVec(ctx, rdb, tenant, storedVector{
			ID: id, Text: "dated body " + id, Embedding: []float32{1, 0},
			Metadata: json.RawMessage(`{}`), CreatedAt: created,
		}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 7; i++ {
		id := fmt.Sprintf("undated-%d", i)
		ids = append(ids, id)
		if err := storeVec(ctx, rdb, tenant, storedVector{
			ID: id, Text: "undated body " + id, Embedding: []float32{1, 0},
			Metadata: json.RawMessage(`{}`), CreatedAtState: "unknown",
		}); err != nil {
			t.Fatal(err)
		}
	}

	orig := consolidationCfg
	cp := *orig
	cp.PromoteLive, cp.DemoteFraction, cp.DemoteFloor, cp.DemoteMinWorkingSet = true, 0.3, 1000, 0
	consolidationCfg = &cp
	t.Cleanup(func() { consolidationCfg = orig })

	incomplete := consolidationMetrics.rankIncomplete.Load()
	promotions := consolidationMetrics.promotions.Load()
	n, err := consolidateTenantRanked(ctx, rdb, tenant)
	if n != 0 || !errors.Is(err, errRankSweepSkipped) {
		t.Fatalf("moved=%d error=%v; want the sweep skipped with nothing moved", n, err)
	}
	if got := consolidationMetrics.rankIncomplete.Load() - incomplete; got != 1 {
		t.Errorf("rank_incomplete rose by %d, want 1", got)
	}
	if got := consolidationMetrics.promotions.Load() - promotions; got != 0 {
		t.Errorf("promotions rose by %d, want 0", got)
	}
	if active := rdb.SCard(ctx, vecSetKey(tenant)).Val(); active != 10 {
		t.Fatalf("active records = %d, want all 10", active)
	}
	for _, id := range ids {
		if rdb.Exists(ctx, memoryVaultKey(tenant, id)).Val() != 0 || rdb.Exists(ctx, vecKey(tenant, id)).Val() != 1 {
			t.Errorf("%s was moved out of the active set", id)
		}
	}
}

// Importing an archive entry that says its creation time is unknown must not
// erase a known time the stored record already holds, whether it is active or
// in the cold vault. (An active record with the same ID is skipped by the
// importer before it reaches the store.)
func TestVaultUnknownImportKeepsKnownTimeOfVaultedRecord(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	const tenant, id, known = "t1", "cold-known", "2020-01-01T00:00:00Z"
	if err := storeVec(ctx, f.s.rdb, tenant, storedVector{
		ID: id, Text: "cold body", Embedding: []float32{1, 0},
		Metadata: json.RawMessage(`{}`), CreatedAt: known, CreatedAtState: "known",
	}); err != nil {
		t.Fatal(err)
	}
	moved, err := moveActiveToVault(ctx, f.s.rdb, tenant, id)
	if err != nil || !moved {
		t.Fatalf("vault move moved=%v err=%v", moved, err)
	}
	if f.s.rdb.Exists(ctx, memoryVaultKey(tenant, id)).Val() != 1 {
		t.Fatal("record is not in the cold vault")
	}

	status, resp := importArchiveRaw(t, f.s, tenant, map[string]string{
		"cold-known.md": unknownTestDoc(vaultMarkdownDoc{
			ID: id, AgentID: "agent-1", CreatedAtState: "unknown", Text: "cold body",
		}),
	})
	if status != http.StatusOK {
		t.Fatalf("import status = %d: %v", status, resp)
	}

	fields := f.s.rdb.HGetAll(ctx, vecKey(tenant, id)).Val()
	if len(fields) == 0 {
		fields = f.s.rdb.HGetAll(ctx, memoryVaultKey(tenant, id)).Val()
	}
	if len(fields) == 0 {
		t.Fatal("record missing after import")
	}
	if fields["created_at"] != known || fields["created_at_state"] != "" {
		t.Fatalf("unknown import erased the stored time: created_at=%q state=%q",
			fields["created_at"], fields["created_at_state"])
	}
	if record := memoryRecordFromFields(id, "active", fields); record.CreatedAt != known || record.CreatedAtState != "" {
		t.Fatalf("record view created_at=%q state=%q", record.CreatedAt, record.CreatedAtState)
	}
}
