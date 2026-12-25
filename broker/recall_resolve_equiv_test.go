package main

import (
	"math/rand"
	"reflect"
	"strings"
	"testing"
)

// resolveRecallHitsBase is resolveRecallHits as it stood at 3793f5ab, kept
// only so the tests below can compare the two on the same input.
func resolveRecallHitsBase(hits []QdrantSearchResult, active, eligible []string) ([]QdrantSearchResult, int) {
	aliases := make(map[string]string, len(active))
	allowed := make(map[string]bool, len(eligible))
	for _, id := range eligible {
		allowed[id] = true
	}
	for _, id := range active {
		point := id
		ensureUUID(&point)
		if old, ok := aliases[point]; ok && old != id {
			aliases[point] = ""
		} else if !ok {
			aliases[point] = id
		}
	}
	out := make([]QdrantSearchResult, 0, len(hits))
	seen := map[string]bool{}
	unresolved := 0
	for _, hit := range hits {
		point := hit.ID
		ensureUUID(&point)
		id, _ := hit.Payload["source_id"].(string)
		if id != "" {
			check := id
			ensureUUID(&check)
			if check != point {
				unresolved++
				continue
			}
		} else {
			id = aliases[point]
		}
		if id == "" || !allowed[id] {
			unresolved++
			continue
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		hit.ID = id
		out = append(out, hit)
	}
	return out, unresolved
}

func recallTestPoint(id string) string {
	ensureUUID(&id)
	return id
}

func recallTestHit(point string, source interface{}) QdrantSearchResult {
	hit := QdrantSearchResult{ID: point, Score: 0.5}
	if source != nil {
		hit.Payload = map[string]interface{}{"source_id": source}
	}
	return hit
}

func recallTestIDs(hits []QdrantSearchResult) []string {
	ids := make([]string, len(hits))
	for i, hit := range hits {
		ids[i] = hit.ID
	}
	return ids
}

func TestRecallPointUUIDMatchesEnsureUUID(t *testing.T) {
	const canonical = "550e8400-e29b-41d4-a716-446655440000"
	for _, id := range []string{
		"", "doc-7", "legacy-document", "ünïcode/路径", strings.Repeat("x", 300),
		canonical, strings.ToUpper(canonical), strings.ReplaceAll(canonical, "-", ""),
		"{" + canonical + "}", "urn:uuid:" + canonical, "URN:UUID:" + canonical,
		"550e8400-e29b-41d4-a716-44665544000g", "550e8400_e29b_41d4_a716_446655440000",
		recallTestPoint("doc-7"),
	} {
		if got, want := recallPointUUID(id).String(), recallTestPoint(id); got != want {
			t.Errorf("recallPointUUID(%q) = %s; ensureUUID gives %s", id, got, want)
		}
	}
}

func TestResolveRecallHitsBehaviourControls(t *testing.T) {
	const upper = "550E8400-E29B-41D4-A716-446655440000"
	legacy := recallTestPoint("legacy-document")
	for _, tc := range []struct {
		name             string
		hits             []QdrantSearchResult
		active, eligible []string
		want             []string
		unresolved       int
	}{
		{"source_id resolves directly",
			[]QdrantSearchResult{recallTestHit(recallTestPoint("a"), "a")}, []string{"a", "b"}, []string{"a", "b"}, []string{"a"}, 0},
		{"source_id does not consult the active list",
			[]QdrantSearchResult{recallTestHit(recallTestPoint("a"), "a")}, nil, []string{"a"}, []string{"a"}, 0},
		{"source_id active but not eligible is rejected",
			[]QdrantSearchResult{recallTestHit(recallTestPoint("a"), "a")}, []string{"a", "b"}, []string{"b"}, []string{}, 1},
		{"source_id foreign to the tenant is rejected",
			[]QdrantSearchResult{recallTestHit(recallTestPoint("foreign-document"), "foreign-document")}, []string{"legacy-document"}, []string{"legacy-document"}, []string{}, 1},
		{"source_id that does not hash to the point is rejected",
			[]QdrantSearchResult{recallTestHit(recallTestPoint("a"), "b")}, []string{"a", "b"}, []string{"a", "b"}, []string{}, 1},
		{"source_id wins over an ambiguous alias",
			[]QdrantSearchResult{recallTestHit(legacy, "legacy-document")}, []string{"legacy-document", legacy}, []string{"legacy-document", legacy}, []string{"legacy-document"}, 0},
		{"absent source_id falls back to the alias",
			[]QdrantSearchResult{recallTestHit(legacy, nil)}, []string{"other", "legacy-document"}, []string{"other", "legacy-document"}, []string{"legacy-document"}, 0},
		{"empty source_id falls back to the alias",
			[]QdrantSearchResult{recallTestHit(legacy, "")}, []string{"legacy-document"}, []string{"legacy-document"}, []string{"legacy-document"}, 0},
		{"non-string source_id falls back to the alias",
			[]QdrantSearchResult{recallTestHit(legacy, 42)}, []string{"legacy-document"}, []string{"legacy-document"}, []string{"legacy-document"}, 0},
		{"alias for an unknown point is rejected",
			[]QdrantSearchResult{recallTestHit(recallTestPoint("gone"), nil)}, []string{"a", "b"}, []string{"a", "b"}, []string{}, 1},
		{"alias that is eligible but not active is rejected",
			[]QdrantSearchResult{recallTestHit(recallTestPoint("a"), nil)}, []string{"b"}, []string{"a", "b"}, []string{}, 1},
		{"alias that is active but not eligible is rejected",
			[]QdrantSearchResult{recallTestHit(recallTestPoint("a"), nil)}, []string{"a", "b"}, []string{"b"}, []string{}, 1},
		{"ambiguous alias is rejected",
			[]QdrantSearchResult{recallTestHit(legacy, nil)}, []string{"legacy-document", legacy}, []string{"legacy-document", legacy}, []string{}, 1},
		{"ambiguous alias is rejected in either order",
			[]QdrantSearchResult{recallTestHit(legacy, nil)}, []string{legacy, "legacy-document"}, []string{"legacy-document", legacy}, []string{}, 1},
		{"ambiguous alias stays rejected after a third member",
			[]QdrantSearchResult{recallTestHit(legacy, nil)}, []string{"legacy-document", legacy, "legacy-document"}, []string{"legacy-document", legacy}, []string{}, 1},
		{"repeated active ID is not an ambiguity",
			[]QdrantSearchResult{recallTestHit(legacy, nil)}, []string{"legacy-document", "legacy-document"}, []string{"legacy-document"}, []string{"legacy-document"}, 0},
		{"alias restores the stored spelling of a UUID",
			[]QdrantSearchResult{recallTestHit(strings.ToLower(upper), nil)}, []string{upper}, []string{upper}, []string{upper}, 0},
		{"two spellings of one UUID are ambiguous",
			[]QdrantSearchResult{recallTestHit(strings.ToLower(upper), nil)}, []string{upper, strings.ToLower(upper)}, []string{upper, strings.ToLower(upper)}, []string{}, 1},
		{"point ID that is not a UUID is hashed like a logical ID",
			[]QdrantSearchResult{recallTestHit("a", nil)}, []string{"a"}, []string{"a"}, []string{"a"}, 0},
		{"duplicate hits keep the first and are not counted unresolved",
			[]QdrantSearchResult{recallTestHit(recallTestPoint("a"), "a"), recallTestHit(recallTestPoint("a"), nil), recallTestHit(strings.ToUpper(recallTestPoint("a")), "a")},
			[]string{"a"}, []string{"a"}, []string{"a"}, 0},
		{"mixed hits keep their order and count every rejection",
			[]QdrantSearchResult{
				recallTestHit(recallTestPoint("gone"), nil),
				recallTestHit(recallTestPoint("b"), "b"),
				recallTestHit(recallTestPoint("a"), "b"),
				recallTestHit(recallTestPoint("a"), nil),
				recallTestHit(recallTestPoint("c"), "c"),
			},
			[]string{"a", "b", "c"}, []string{"a", "b"}, []string{"b", "a"}, 3},
		{"no hits", []QdrantSearchResult{}, []string{"a"}, []string{"a"}, []string{}, 0},
		{"empty tenant",
			[]QdrantSearchResult{recallTestHit(recallTestPoint("a"), "a"), recallTestHit(recallTestPoint("a"), nil)}, nil, nil, []string{}, 2},
	} {
		got, unresolved := resolveRecallHits(tc.hits, tc.active, tc.eligible)
		if !reflect.DeepEqual(recallTestIDs(got), tc.want) || unresolved != tc.unresolved {
			t.Errorf("%s: resolved %q unresolved %d; want %q and %d", tc.name, recallTestIDs(got), unresolved, tc.want, tc.unresolved)
		}
		base, baseUnresolved := resolveRecallHitsBase(tc.hits, tc.active, tc.eligible)
		if !reflect.DeepEqual(got, base) || unresolved != baseUnresolved {
			t.Errorf("%s: differs from 3793f5ab: got %+v/%d, base %+v/%d", tc.name, got, unresolved, base, baseUnresolved)
		}
	}
	hit := QdrantSearchResult{ID: recallTestPoint("a"), Score: 0.25, Payload: map[string]interface{}{"source_id": "a", "agent_id": "codex"}}
	got, _ := resolveRecallHits([]QdrantSearchResult{hit}, []string{"a"}, []string{"a"})
	if len(got) != 1 || got[0].Score != 0.25 || got[0].Payload["agent_id"] != "codex" || hit.ID != recallTestPoint("a") {
		t.Errorf("score, payload or the caller's hit changed: got %+v, input %+v", got, hit)
	}
}

// Every generated case draws from a few IDs that collide on purpose (a name,
// the UUID it hashes to, and that UUID in upper case), so aliases, ambiguity,
// duplicates and mismatched source_id all occur often.
func TestResolveRecallHitsMatchesBaseOnGeneratedInputs(t *testing.T) {
	rng := rand.New(rand.NewSource(20261224))
	universe := []string{"", "550e8400-e29b-41d4-a716-446655440000", "550E8400-E29B-41D4-A716-446655440000"}
	for _, name := range []string{"a", "b", "c", "d", "e", "f"} {
		universe = append(universe, name, recallTestPoint(name), strings.ToUpper(recallTestPoint(name)))
	}
	pick := func() string { return universe[rng.Intn(len(universe))] }
	subset := func(from []string, keep, repeat float64) []string {
		var out []string
		for _, id := range from {
			if rng.Float64() < keep {
				out = append(out, id)
				if rng.Float64() < repeat {
					out = append(out, id)
				}
			}
		}
		rng.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
		return out
	}
	var bySource, byAlias, rejected, deduplicated int
	for n := 0; n < 5000; n++ {
		active := subset(universe, 0.5, 0.125)
		eligible := subset(active, 0.75, 0)
		if rng.Intn(4) == 0 {
			eligible = subset(universe, 0.5, 0.125)
		}
		hits := make([]QdrantSearchResult, rng.Intn(7))
		for i := range hits {
			id := pick()
			hits[i] = QdrantSearchResult{ID: recallTestPoint(id), Score: float32(i)}
			switch rng.Intn(5) {
			case 0:
				hits[i].ID = strings.ToUpper(hits[i].ID)
			case 1:
				hits[i].ID = id
			}
			switch r := rng.Intn(20); {
			case r < 7:
				hits[i].Payload = map[string]interface{}{"source_id": id}
			case r < 10:
				hits[i].Payload = map[string]interface{}{"source_id": pick()}
			case r < 11:
				hits[i].Payload = map[string]interface{}{"source_id": ""}
			case r < 12:
				hits[i].Payload = map[string]interface{}{"source_id": 7}
			case r < 13:
				hits[i].Payload = map[string]interface{}{"agent_id": "codex"}
			}
		}
		got, unresolved := resolveRecallHits(hits, active, eligible)
		base, baseUnresolved := resolveRecallHitsBase(hits, active, eligible)
		if !reflect.DeepEqual(got, base) || unresolved != baseUnresolved {
			t.Fatalf("case %d differs from 3793f5ab\nhits=%+v\nactive=%q\neligible=%q\ngot  %+v/%d\nbase %+v/%d", n, hits, active, eligible, got, unresolved, base, baseUnresolved)
		}
		for _, hit := range got {
			if source, _ := hit.Payload["source_id"].(string); source != "" {
				bySource++
			} else {
				byAlias++
			}
		}
		rejected += unresolved
		deduplicated += len(hits) - len(got) - unresolved
	}
	t.Logf("5000 cases: %d resolved by source_id, %d by alias, %d rejected, %d duplicates dropped", bySource, byAlias, rejected, deduplicated)
	if bySource == 0 || byAlias == 0 || rejected == 0 || deduplicated == 0 {
		t.Fatal("generated inputs did not exercise every path")
	}
}
