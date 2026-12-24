package main

import (
	"container/heap"
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// ---------------------------------------------------------------------------
// Rank-based demotion.
//
// The absolute-threshold model (activation() vs PromotionThreshold) has no
// stable operating point: A_i = log(access_count) - d*log(age+1) is unbounded
// downward, so as a corpus ages every document eventually crosses any fixed
// threshold. Measured on the production corpus, 64% of documents have never
// been re-read; for those log(access_count) = 0, so A_i is strictly negative
// and falling, and every (decay_rate, threshold) pair converges on vaulting
// that same 64% — differing only in how long it takes.
//
// A relative cut — "demote the lowest-activation 20% of this tenant" — is
// scale- and age-invariant by construction. Decay then does what its name
// implies: it weights age against use in a *ranking*, rather than setting a
// global offset that the threshold turns into an on/off switch.
//
// ---------------------------------------------------------------------------

// errRankSweepSkipped reports a rank-cut pass that aborted without evaluating
// the tenant: a Redis error mid-rank, or a vecs set that has drifted from its
// hashes. The background worker only logs it; /vault/flush-working-memory must
// not report such a pass as completed.
var errRankSweepSkipped = errors.New("rank-cut sweep skipped")

// demoteCandidate is one document's activation, carried through ranking.
type demoteCandidate struct {
	docID      string
	activation float64
	namespace  string
	accessCnt  int
	selected   activationSnapshot
}

// activationSnapshot holds the exact stored fields an activation was scored
// from, with absent fields as "". The vault move rechecks them atomically.
type activationSnapshot struct {
	created, access, namespace, revision string
}

func activationFields(data map[string]string) activationSnapshot {
	return activationSnapshot{data["created_at"], data["access_count"], data["namespace"], data["index_revision"]}
}

// candidateHeap is a MAX-heap on activation, used to retain the K *lowest*
// activations while streaming: push everything, and once the heap exceeds K,
// pop the largest. What remains is the bottom K.
//
// Bounded by K rather than by corpus size on purpose — the 2M-vector ceiling
// under a 1.5 GB MemoryMax makes materialising every document's activation an
// OOM risk, which is the same reasoning vault.go uses to avoid a docID set.
type candidateHeap []demoteCandidate

func (h candidateHeap) Len() int      { return len(h) }
func (h candidateHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h candidateHeap) Less(i, j int) bool {
	// Max-heap: "less" means higher activation sorts first.
	if h[i].activation != h[j].activation {
		return h[i].activation > h[j].activation
	}
	// Deterministic tie-break so a sweep is reproducible when many documents
	// share an activation — common, since 64% share access_count = 1.
	return h[i].docID > h[j].docID
}

func (h *candidateHeap) Push(x any) { *h = append(*h, x.(demoteCandidate)) }

func (h *candidateHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

// keepLowest pushes a candidate and evicts the highest activation once the
// heap exceeds limit, leaving the `limit` lowest-activation candidates.
func keepLowest(h *candidateHeap, c demoteCandidate, limit int) {
	if limit <= 0 {
		return
	}
	heap.Push(h, c)
	if h.Len() > limit {
		heap.Pop(h)
	}
}

// scanActivations streams a tenant's live documents and returns the
// `limit` lowest-activation candidates, plus the number of live
// documents scanned and of set members hidden by a lifecycle tombstone.
//
// Read-only: no key is written or deleted here. Ranking is deliberately
// separated from acting on the ranking so the caller can log, dry-run, or
// bail without a partially-demoted corpus.
func scanActivations(ctx context.Context, rdb *redis.Client, tenantID string, limit int) (h candidateHeap, scanned, forgotten int, err error) {
	// SSCAN the tenant's own vec set rather than SCAN-ing the keyspace by
	// pattern. SCAN's cost is O(total keys in the database), not O(matches):
	// production holds ~481k keys of which one tenant owns 737, so a pattern
	// scan took 3.25s to find them while reading the set takes ~9ms. The first
	// deployment of this function used SCAN and blew its 60s deadline after
	// only 98 documents.
	//
	// SSCAN also pages, so a large set never materialises in one reply.
	h = candidateHeap{}
	heap.Init(&h)
	// Use one instant for the entire ranking, independent of page latency.
	asOf := time.Now()
	seen := seenIDs{}
	var cursor uint64
	const pageSize = int64(200)

	for {
		// The per-tenant deadline is the exit condition, checked between pages
		// so it actually takes effect.
		if err := ctx.Err(); err != nil {
			return h, scanned, forgotten, ctx.Err()
		}

		ids, next, err := rdb.SScan(ctx, vecSetKey(tenantID), cursor, "", pageSize).Result()
		if err != nil {
			return h, scanned, forgotten, fmt.Errorf("sscan tenant %s: %w", tenantID, err)
		}

		if len(ids) > 0 {
			pipe := rdb.Pipeline()
			cmds := make([]*redis.SliceCmd, len(ids))
			hasEmbedding := make([]*redis.BoolCmd, len(ids))
			tombstones := make([]*redis.IntCmd, len(ids))
			for i, id := range ids {
				// Only the three fields activation needs, plus the write
				// revision the move rechecks — HGetAll would pull the embedding
				// (~9.5 KB each) for every document in the corpus. HMGet
				// returns positional values, nil when absent.
				key := vecKey(tenantID, id)
				cmds[i] = pipe.HMGet(ctx, key, "created_at", "access_count", "namespace", "index_revision")
				hasEmbedding[i] = pipe.HExists(ctx, key, "embedding")
				tombstones[i] = pipe.Exists(ctx, memoryTombstoneKey(tenantID, id))
			}
			if _, err := pipe.Exec(ctx); err != nil {
				return h, scanned, forgotten, fmt.Errorf("read activation page: %w", err)
			}

			for i, id := range ids {
				if !seen.add(id) {
					continue
				}
				if tombstoneHidden(tombstones[i]) {
					// Residue of a forgotten memory. The move would refuse it,
					// so it must not take a place in the cut.
					forgotten++
					continue
				}
				vals := cmds[i].Val()
				// A record with no readable created_at, including one stored
				// with created_at_state: unknown, fails the scan and the
				// tenant's ranked sweep is skipped. How undated records should
				// take part in the relative cut is not decided yet; exempting
				// them while the cut is still sized over the whole active set
				// would push the entire cut onto the dated records.
				createdAt, ok := parseCreatedAt(asString(vals[0]))
				if !ok || !hasEmbedding[i].Val() {
					return h, scanned, forgotten, fmt.Errorf("active record %s has missing or unreadable fields", id)
				}
				age := activationAgeSeconds(asOf, createdAt)
				ac := 0
				if s := asString(vals[1]); s != "" {
					if n, err := strconv.Atoi(s); err == nil {
						ac = n
					}
				}
				ns := asString(vals[2])

				// activationRanked, not activation(): the latter returns -Inf
				// for access_count = 0, which collapses every never-read
				// document to one indistinguishable value and makes the
				// ranking arbitrary across 64% of the corpus.
				scanned++
				keepLowest(&h, demoteCandidate{
					docID:      id,
					activation: activationRanked(ac, age, ns),
					namespace:  ns,
					accessCnt:  ac,
					selected:   activationSnapshot{asString(vals[0]), asString(vals[1]), ns, asString(vals[3])},
				}, limit)
			}
		}

		cursor = next
		if cursor == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond) // yield, as consolidateTenant does
	}
	return h, scanned, forgotten, nil
}

// activationRanked is activation() with the -Inf special case removed.
//
// activation() returns -Inf when access_count <= 0 so that never-read
// documents sort below any finite threshold. Under a *ranking* that is
// actively harmful: 64% of the production corpus has access_count <= 1, and
// collapsing them all to -Inf makes their relative order meaningless — age
// would stop discriminating exactly where it matters most. Flooring the count
// at 1 keeps age as the tie-breaker within that population.
func activationRanked(accessCount int, ageSeconds float64, namespace string) float64 {
	if accessCount < 1 {
		accessCount = 1
	}
	d := decayRate(namespace)
	base := ageSeconds + 1.0
	if base <= 0 {
		base = 1.0
	}
	return math.Log(float64(accessCount)) - d*math.Log(base)
}

// asString renders one HMGet element. Absent fields come back as nil, which
// must read as "" rather than panicking a whole sweep.
func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// parseCreatedAt accepts both formats the corpus contains: RFC3339 (current)
// and a bare Unix second count (legacy).
func parseCreatedAt(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, true
	}
	if unix, err := strconv.ParseInt(s, 10, 64); err == nil {
		return time.Unix(unix, 0), true
	}
	return time.Time{}, false
}

// compareMemoryCreatedAt orders stored creation timestamps by instant. Whole
// seconds, fractions of different widths, offsets and legacy Unix seconds do
// not compare correctly as strings. Unknown or unparseable values precede
// every known date in ascending order and compare equal to each other, so
// callers break ties on the record ID.
func compareMemoryCreatedAt(left, right string) int {
	a, aKnown := parseCreatedAt(left)
	b, bKnown := parseCreatedAt(right)
	switch {
	case aKnown && bKnown:
		return a.Compare(b)
	case aKnown:
		return 1
	case bKnown:
		return -1
	default:
		return 0
	}
}

// consolidateTenantRanked demotes the lowest-activation DemoteFraction of a
// tenant's corpus. Returns the number demoted.
//
// Two passes: rank read-only, then act. Slower than the single-pass absolute
// threshold, but a relative cut cannot be evaluated until the corpus size is
// known, and acting mid-scan would let earlier pages be judged against a
// different population than later ones.
func consolidateTenantRanked(ctx context.Context, rdb *redis.Client, tenantID string) (int, error) {
	total, err := rdb.SCard(ctx, vecSetKey(tenantID)).Result()
	if err != nil {
		return 0, fmt.Errorf("scard %s: %w", tenantID, err)
	}
	if total == 0 {
		return 0, nil
	}

	floor := consolidationCfg.DemoteMinWorkingSet
	if floor > 0 && total <= int64(floor) {
		consolidationMetrics.rankFloorHeld.Add(1)
		return 0, nil
	}
	// Use cardinality only to size the heap. The cut is authorized by the
	// complete scan and checked again at each atomic Redis move.
	want := int(float64(total) * consolidationCfg.DemoteFraction)
	if want > consolidationCfg.DemoteFloor {
		log.Printf("consolidation: tenant %s demote count %d exceeds cap %d; capping",
			tenantID, want, consolidationCfg.DemoteFloor)
		want = consolidationCfg.DemoteFloor
	}
	if want <= 0 {
		return 0, nil // corpus too small for the fraction to select anything
	}

	h, scanned, forgotten, err := scanActivations(ctx, rdb, tenantID, want)
	consolidationMetrics.rankScanned.Add(uint64(scanned))
	if err != nil {
		consolidationMetrics.rankIncomplete.Add(1)
		// A timeout mid-rank yields a partial, unrepresentative ranking.
		// Demoting from it would pick "lowest among what we happened to see".
		log.Printf("consolidation: tenant %s ranking incomplete (%d scanned): %v — skipping sweep",
			tenantID, scanned, err)
		if ctx.Err() != nil {
			// Deadline or cancellation: callers already treat a cut-short
			// pass by inspecting ctx (the worker as partial, flush as failed).
			return 0, nil
		}
		return 0, fmt.Errorf("%w: ranking incomplete: %v", errRankSweepSkipped, err)
	}
	current, err := rdb.SCard(ctx, vecSetKey(tenantID)).Result()
	if ctx.Err() != nil {
		return 0, nil
	}
	if err != nil || int64(scanned+forgotten) != total || current != total {
		consolidationMetrics.rankIncomplete.Add(1)
		return 0, fmt.Errorf("%w: expected %d active records, validated %d, current cardinality %d (error: %v)",
			errRankSweepSkipped, total, scanned+forgotten, current, err)
	}

	// Leftovers of forgotten memories are set members but not working memory:
	// size the cut and the floor on the live records alone.
	want = min(want, int(float64(scanned)*consolidationCfg.DemoteFraction))
	moveFloor := floor
	if floor > 0 {
		moveFloor += forgotten // the move compares with the whole set
		if want > scanned-floor {
			consolidationMetrics.rankFloorHeld.Add(1)
			want = max(scanned-floor, 0)
		}
	}
	for h.Len() > want {
		heap.Pop(&h)
	}

	demoted := 0
	for _, c := range h {
		if err := ctx.Err(); err != nil {
			return demoted, nil
		}
		if !consolidationCfg.PromoteLive {
			consolidationMetrics.dryRunSelected.Add(1)
			log.Printf("consolidation: DRY-RUN would vault doc %s for tenant %s (rank-cut, A_i=%.4f, ns=%q, ac=%d)",
				c.docID, tenantID, c.activation, c.namespace, c.accessCnt)
			continue
		}
		moved, err := vaultSelectedDoc(ctx, rdb, tenantID, c.docID, moveFloor, &c.selected)
		if err != nil {
			log.Printf("consolidation: promotion failed %s/%s: %v", tenantID, c.docID, err)
			continue
		}
		if !moved {
			continue
		}
		log.Printf("consolidation: promoted doc %s for tenant %s (rank-cut, A_i=%.4f, ac=%d, %d/%d of corpus)",
			c.docID, tenantID, c.activation, c.accessCnt, want, total)
		demoted++
	}
	return demoted, nil
}

// vaultDoc moves one document from the active set into the cold vault.
//
// The Redis Lua move reads the complete hash server-side rather than reusing
// the fields ranking fetched: ranking pulls three fields, and writing only
// those to the vault would silently discard the embedding, text, tags, and
// metadata — the entire document.
func vaultDoc(ctx context.Context, rdb *redis.Client, tenantID, docID string) error {
	_, err := vaultDocWithFloor(ctx, rdb, tenantID, docID, 0)
	return err
}

func vaultDocWithFloor(ctx context.Context, rdb *redis.Client, tenantID, docID string, floor int) (moved bool, err error) {
	return vaultSelectedDoc(ctx, rdb, tenantID, docID, floor, nil)
}

// vaultSelectedDoc is vaultDocWithFloor for a decision made from selected.
// It reports moved=false, without error, when the record changed since.
func vaultSelectedDoc(ctx context.Context, rdb *redis.Client, tenantID, docID string, floor int, selected *activationSnapshot) (moved bool, err error) {
	unlock := lockMemoryTenant(tenantID)
	defer unlock()
	defer func() {
		if err != nil {
			consolidationMetrics.promotionFailures.Add(1)
		}
	}()
	moved, err = moveSelectedToVault(ctx, rdb, tenantID, docID, floor, selected)
	if err != nil || !moved {
		return moved, err
	}
	consolidationMetrics.promotions.Add(1)

	// Best-effort, matching consolidateTenant: the document has already moved,
	// so a semantic-index reconciliation failure is logged rather than fatal.
	// Observe the current source under the semantic writer lease. A fresh
	// store after the vault move must be indexed, not deleted by this cleanup.
	if err := indexSemanticDocument(ctx, rdb, defaultQdrantClient, tenantID, docID); err != nil {
		consolidationMetrics.qdrantDeleteFailures.Add(1)
		log.Printf("consolidation: semantic index reconciliation failed tenant=%s doc=%s: %v", tenantID, docID, err)
	}
	return true, nil
}
