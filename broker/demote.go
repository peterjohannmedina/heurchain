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

// rankPopulation counts the distinct active-set members a ranking scan saw.
type rankPopulation struct {
	dated     int // scored, so eligible for the cut
	undated   int // stored with an unknown creation time; active but never ranked
	forgotten int // residue of a forgotten memory; a set member but not working memory
	missing   int // stale members whose hash no longer exists
}

// active is the number of members backed by a readable, non-forgotten record.
func (p rankPopulation) active() int { return p.dated + p.undated }

// scanActivations streams a tenant's live documents and returns the
// `limit` lowest-activation candidates, plus the population they came from.
// A record that exists but cannot be scored fails the scan, unless it is
// explicitly marked as having an unknown creation time. Residue of a
// forgotten memory is not working memory and takes no place in the cut.
//
// Read-only: no key is written or deleted here. Ranking is deliberately
// separated from acting on the ranking so the caller can log, dry-run, or
// bail without a partially-demoted corpus.
func scanActivations(ctx context.Context, rdb *redis.Client, tenantID string, limit int) (candidateHeap, rankPopulation, error) {
	// SSCAN the tenant's own vec set rather than SCAN-ing the keyspace by
	// pattern. SCAN's cost is O(total keys in the database), not O(matches):
	// production holds ~481k keys of which one tenant owns 737, so a pattern
	// scan took 3.25s to find them while reading the set takes ~9ms. The first
	// deployment of this function used SCAN and blew its 60s deadline after
	// only 98 documents.
	//
	// SSCAN also pages, so a large set never materialises in one reply.
	h := candidateHeap{}
	heap.Init(&h)
	// Use one instant for the entire ranking, independent of page latency.
	asOf := time.Now()
	var pop rankPopulation
	seen := seenIDs{}
	var cursor uint64
	const pageSize = int64(200)

	for {
		// The per-tenant deadline is the exit condition, checked between pages
		// so it actually takes effect.
		if err := ctx.Err(); err != nil {
			return h, pop, ctx.Err()
		}

		ids, next, err := rdb.SScan(ctx, vecSetKey(tenantID), cursor, "", pageSize).Result()
		if err != nil {
			return h, pop, fmt.Errorf("sscan tenant %s: %w", tenantID, err)
		}

		if len(ids) > 0 {
			pipe := rdb.Pipeline()
			cmds := make([]*redis.SliceCmd, len(ids))
			hasEmbedding := make([]*redis.BoolCmd, len(ids))
			tombstones := make([]*redis.IntCmd, len(ids))
			exists := make([]*redis.IntCmd, len(ids))
			for i, id := range ids {
				// Only the three fields activation needs, plus the write
				// revision the move rechecks and the unknown-time marker —
				// HGetAll would pull the embedding (~9.5 KB each) for every
				// document in the corpus. HMGet returns positional values, nil
				// when absent.
				key := vecKey(tenantID, id)
				cmds[i] = pipe.HMGet(ctx, key, "created_at", "access_count", "namespace", "index_revision", "created_at_state")
				hasEmbedding[i] = pipe.HExists(ctx, key, "embedding")
				tombstones[i] = pipe.Exists(ctx, memoryTombstoneKey(tenantID, id))
				exists[i] = pipe.Exists(ctx, key)
			}
			if _, err := pipe.Exec(ctx); err != nil {
				return h, pop, fmt.Errorf("read activation page: %w", err)
			}

			for i, id := range ids {
				if !seen.add(id) {
					continue
				}
				if tombstoneHidden(tombstones[i]) {
					// Residue of a forgotten memory. The move would refuse it,
					// so it must not take a place in the cut.
					pop.forgotten++
					continue
				}
				vals := cmds[i].Val()
				if exists[i].Val() == 0 {
					pop.missing++
					continue
				}
				// An unknown age cannot be ranked. The caller must size the cut
				// without these records: exempting them from a cut sized over
				// the whole active set would push all of it onto the dated ones.
				if asString(vals[4]) == "unknown" && hasEmbedding[i].Val() {
					pop.undated++
					continue
				}
				// Any other record without a readable created_at fails the scan
				// and the tenant's ranked sweep is skipped.
				createdAt, ok := parseCreatedAt(asString(vals[0]))
				if !ok || !hasEmbedding[i].Val() {
					return h, pop, fmt.Errorf("active record %s has missing or unreadable fields", id)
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
				pop.dated++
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
	return h, pop, nil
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

// requiredDated is the number of dated records a sweep must have scored before
// its cut can be trusted. The cut is drawn from the dated records, and a stale
// member may have been one, so the fraction applies to both. Rounding up means
// a stale member can never be what satisfies the check.
func requiredDated(pop rankPopulation, fraction float64) int {
	// The epsilon absorbs float error: 100*0.07 is slightly more than 7.
	return int(math.Ceil(float64(pop.dated+pop.missing)*fraction - 1e-9))
}

// consolidateTenantRanked demotes the lowest-activation DemoteFraction of a
// tenant's dated records. Records with an unknown creation time stay active:
// they count toward the working-set floor but not toward the cut. Returns the
// number demoted.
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
	// Use cardinality only to size the heap. The cut is resized and authorized
	// by the complete scan, and checked again at each atomic Redis move.
	want := int(float64(total) * consolidationCfg.DemoteFraction)
	if want > consolidationCfg.DemoteFloor {
		log.Printf("consolidation: tenant %s demote count %d exceeds cap %d; capping",
			tenantID, want, consolidationCfg.DemoteFloor)
		want = consolidationCfg.DemoteFloor
	}
	if want <= 0 {
		return 0, nil // corpus too small for the fraction to select anything
	}

	h, pop, err := scanActivations(ctx, rdb, tenantID, want)
	scanned := pop.active()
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
	// Every member must be accounted for: dated, undated, forgotten residue
	// and stale members. Stale members are tolerated only while enough dated
	// records were scored; forgotten residue is never working memory.
	if err != nil || int64(scanned+pop.forgotten+pop.missing) != total || current != total ||
		(pop.missing > 0 && (pop.undated == 0 || pop.dated < requiredDated(pop, consolidationCfg.DemoteFraction))) {
		consolidationMetrics.rankIncomplete.Add(1)
		return 0, fmt.Errorf("%w: expected %d active records, validated %d (%d dated, %d undated, %d forgotten), %d missing, current cardinality %d (error: %v)",
			errRankSweepSkipped, total, scanned, pop.dated, pop.undated, pop.forgotten, pop.missing, current, err)
	}
	if pop.undated > 0 {
		log.Printf("consolidation: tenant %s has %d of %d records with an unknown creation time; exempt from the rank cut (%d stale members)",
			tenantID, pop.undated, scanned, pop.missing)
	}

	// Only dated records can be cut, so the cut is a fraction of those alone.
	// Undated records stay active and count toward the working-set floor;
	// forgotten residue is not working memory at all.
	want = min(want, int(float64(pop.dated)*consolidationCfg.DemoteFraction))
	moveFloor := floor
	if floor > 0 {
		if allowed := max(scanned-floor, 0); want > allowed {
			consolidationMetrics.rankFloorHeld.Add(1)
			want = allowed
		}
		// The move rechecks the floor against the set's cardinality, which
		// still counts stale members and forgotten residue.
		moveFloor += pop.missing + pop.forgotten
	}
	for h.Len() > want {
		heap.Pop(&h)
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
		log.Printf("consolidation: promoted doc %s for tenant %s (rank-cut, A_i=%.4f, ac=%d, %d/%d of dated records)",
			c.docID, tenantID, c.activation, c.accessCnt, want, pop.dated)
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
	unlock, err := lockMemoryTenantContext(ctx, tenantID)
	if err != nil {
		return false, err
	}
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
