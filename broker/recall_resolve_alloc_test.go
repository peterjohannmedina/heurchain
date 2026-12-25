package main

import (
	"fmt"
	"runtime"
	"testing"
)

// resolveRecallCost reports what one resolveRecallHits call allocates.
func resolveRecallCost(hits []QdrantSearchResult, active, eligible []string) (allocs float64, bytes uint64, out []QdrantSearchResult, unresolved int) {
	allocs = testing.AllocsPerRun(1, func() { out, unresolved = resolveRecallHits(hits, active, eligible) })
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	out, unresolved = resolveRecallHits(hits, active, eligible)
	runtime.ReadMemStats(&after)
	return allocs, after.TotalAlloc - before.TotalAlloc, out, unresolved
}

func resolveRecallCorpus(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("doc-%d", i)
	}
	return ids
}

// A dense hit that carries source_id names its record, so resolving it must
// not cost anything per record in the tenant.
func TestResolveRecallHitsSourceIDHitCostIndependentOfActiveSet(t *testing.T) {
	const small, large = 1_000, 200_000
	const maxAllocs, maxBytes = 1_000, 1 << 20
	point := "doc-7"
	ensureUUID(&point)
	hits := []QdrantSearchResult{{ID: point, Score: 0.9, Payload: map[string]interface{}{"source_id": "doc-7"}}}
	measured := map[int]float64{}
	for _, n := range []int{small, large} {
		ids := resolveRecallCorpus(n)
		allocs, bytes, out, unresolved := resolveRecallCost(hits, ids, ids)
		t.Logf("active IDs=%d hits=1 (source_id): %.0f allocations, %d bytes (%.1f MiB) per call", n, allocs, bytes, float64(bytes)/(1<<20))
		if len(out) != 1 || out[0].ID != "doc-7" || out[0].Score != 0.9 || unresolved != 0 {
			t.Fatalf("active IDs=%d: resolved=%+v unresolved=%d; want doc-7 and 0", n, out, unresolved)
		}
		measured[n] = allocs
		if n != large {
			continue
		}
		if allocs > maxAllocs {
			t.Errorf("%.0f allocations for one source_id hit over %d active IDs; want at most %d", allocs, n, maxAllocs)
		}
		if bytes > maxBytes {
			t.Errorf("%d bytes allocated for one source_id hit over %d active IDs; want at most %d", bytes, n, maxBytes)
		}
	}
	if measured[large] > measured[small]+8 {
		t.Errorf("allocations grew from %.0f at %d active IDs to %.0f at %d; want no growth", measured[small], small, measured[large], large)
	}
}

// A hit without source_id can only be mapped back by hashing every active ID,
// so its cost is reported here, not bounded. It must still resolve.
func TestResolveRecallHitsLegacyHitResolvesAtScale(t *testing.T) {
	const n = 200_000
	ids := resolveRecallCorpus(n)
	point := "doc-7"
	ensureUUID(&point)
	allocs, bytes, out, unresolved := resolveRecallCost([]QdrantSearchResult{{ID: point, Score: 0.9}}, ids, ids)
	t.Logf("active IDs=%d hits=1 (no source_id): %.0f allocations, %d bytes (%.1f MiB) per call", n, allocs, bytes, float64(bytes)/(1<<20))
	if len(out) != 1 || out[0].ID != "doc-7" || unresolved != 0 {
		t.Fatalf("resolved=%+v unresolved=%d; want doc-7 and 0", out, unresolved)
	}
	unknown := "not-in-this-tenant"
	ensureUUID(&unknown)
	out, unresolved = resolveRecallHits([]QdrantSearchResult{{ID: unknown}}, ids, ids)
	if len(out) != 0 || unresolved != 1 {
		t.Fatalf("unknown point: resolved=%+v unresolved=%d; want none and 1", out, unresolved)
	}
}
