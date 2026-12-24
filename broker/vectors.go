package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"slices"
	"sort"
	"time"

	"github.com/redis/go-redis/v9"
)

type storedVector struct {
	protectExisting  bool                // Vault restore must not replace an active or archived record.
	RecordKind       string              `json:"-"`
	ExpectedRevision *int64              `json:"-"`
	ChangeReason     string              `json:"-"`
	Receipt          *memoryWriteReceipt `json:"-"`
	ID               string              `json:"id"`
	AgentID          string              `json:"agent_id"`
	Tags             []string            `json:"tags,omitempty"`
	Embedding        []float32           `json:"embedding"`
	Metadata         json.RawMessage     `json:"metadata"`
	Text             string              `json:"text,omitempty"`
	CreatedAt        string              `json:"created_at"`
	CreatedAtState   string              `json:"created_at_state,omitempty"`
	Model            string              `json:"embedding_model,omitempty"`
	Namespace        string              `json:"namespace,omitempty"`
}

type searchResult struct {
	ID             string          `json:"id"`
	Score          float32         `json:"score"`
	BM25Score      *float64        `json:"bm25_score,omitempty"`
	AgentID        string          `json:"agent_id,omitempty"`
	Tags           []string        `json:"tags,omitempty"`
	Metadata       json.RawMessage `json:"metadata"`
	Text           string          `json:"text,omitempty"`
	CreatedAt      string          `json:"created_at,omitempty"`
	CreatedAtState string          `json:"created_at_state,omitempty"`
}

// parseTags decodes the tags Redis hash field. Empty / malformed → nil.
func parseTags(raw string) []string {
	if raw == "" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

// tagsIntersect returns true if `have` contains any element of `want`.
// Empty `want` is treated as no filter (always true).
func tagsIntersect(have, want []string) bool {
	if len(want) == 0 {
		return true
	}
	if len(have) == 0 {
		return false
	}
	set := make(map[string]struct{}, len(want))
	for _, t := range want {
		set[t] = struct{}{}
	}
	for _, h := range have {
		if _, ok := set[h]; ok {
			return true
		}
	}
	return false
}

func vecKey(tenantID, vecID string) string {
	return fmt.Sprintf("tenant:%s:vec:%s", tenantID, vecID)
}

func vecSetKey(tenantID string) string {
	return fmt.Sprintf("tenant:%s:vecs", tenantID)
}

func storeVec(ctx context.Context, rdb *redis.Client, tenantID string, sv storedVector) error {
	embJSON, err := json.Marshal(sv.Embedding)
	if err != nil {
		return fmt.Errorf("marshal embedding: %w", err)
	}
	switch sv.CreatedAtState {
	case "unknown":
		if sv.CreatedAt != "" {
			return fmt.Errorf("unknown created_at_state requires an empty created_at")
		}
	case "known":
		// Input-only marker from the archive importer: an explicit timestamp
		// must not be replaced by import time. storeMemoryFields normalizes it
		// to an empty stored state.
		if sv.CreatedAt == "" {
			return fmt.Errorf("known created_at_state requires a timestamp")
		}
	case "":
		if sv.CreatedAt == "" {
			sv.CreatedAt = time.Now().UTC().Format(time.RFC3339)
		}
	default:
		return fmt.Errorf("unsupported created_at_state %q", sv.CreatedAtState)
	}

	fields := map[string]interface{}{
		"embedding":  string(embJSON),
		"metadata":   string(sv.Metadata),
		"created_at": sv.CreatedAt,
		// Seed access_count so the ACT-R activation formula
		// (log(access_count * age^-d)) is finite for freshly stored docs.
		//
		// Without it a never-retrieved doc evaluates to -Inf, and the two
		// selectors treat that differently. The absolute-threshold selector
		// vaults it on the first sweep, before it has been read once — the
		// failure this seed prevents. The rank-cut selector is already safe
		// there (activationRanked floors the count at 1 and lets age order the
		// population), but it is the same seed that keeps both paths honest, so
		// it is written for the corpus rather than for one selector's benefit.
		"access_count": 1,
	}
	if sv.AgentID != "" {
		fields["agent_id"] = sv.AgentID
	}
	if sv.Model != "" {
		// Record which embedding model produced this vector.
		//
		// Stored for future cross-model detection and for debugging: two
		// vectors from different models are not comparable by cosine distance,
		// so a mixed corpus silently returns nonsense. No retrieval path reads
		// this field yet — nothing compares it or filters on it — so recording
		// it is groundwork, not an active guard. A real guard has to compare
		// the stored value against the query's model on the read path.
		fields["embedding_model"] = sv.Model
	}
	if sv.CreatedAtState != "" {
		fields["created_at_state"] = sv.CreatedAtState
	}
	if sv.Text != "" {
		fields["text"] = sv.Text
	}
	if sv.Namespace != "" {
		fields["namespace"] = sv.Namespace
	} else {
		fields["namespace"] = "notes"
	}
	if len(sv.Tags) > 0 {
		tagsJSON, err := json.Marshal(sv.Tags)
		if err != nil {
			return fmt.Errorf("marshal tags: %w", err)
		}
		fields["tags"] = string(tagsJSON)
	}

	return storeMemoryFields(ctx, rdb, tenantID, sv, fields)
}

// vecScanCap bounds how many vectors a single /query brute-force cosine scan
// will fetch and score. 0 = unbounded. Set once at boot from
// broker.yaml `query.scan_cap`; read-only thereafter.
var vecScanCap int

// SetVecScanCap injects the operator-tuned scan bound.
func SetVecScanCap(n int) {
	if n < 0 {
		n = 0
	}
	vecScanCap = n
}

// listVecIDs returns the tenant's vector IDs for the brute-force /query scan,
// bounded by vecScanCap.
//
// Uses SSCAN rather than SMEMBERS when a cap is set: SMEMBERS materializes the
// entire set in one reply regardless of how many IDs we intend to score, so
// truncating afterwards bounds the CPU of the scan but not the network/memory
// cost of the fetch — the request path would still pay full O(corpus) for a
// large tenant, which is the thing the cap exists to prevent. SSCAN pages, so
// we can stop early and never materialize the rest.
//
// Truncation costs recall: neither SSCAN nor SMEMBERS orders by relevance, so
// the cap drops an arbitrary slice, not the worst matches. The warning below is
// deliberately actionable — an operator seeing it should move that tenant to
// the Qdrant-backed /search rather than raise the cap.
func listVecIDs(ctx context.Context, rdb *redis.Client, tenantID string) ([]string, error) {
	key := vecSetKey(tenantID)

	if vecScanCap <= 0 {
		ids, err := rdb.SMembers(ctx, key).Result()
		if err != nil {
			return nil, fmt.Errorf("list vectors: %w", err)
		}
		return ids, nil
	}

	ids := make([]string, 0, vecScanCap)
	var cursor uint64
	for {
		page, next, err := rdb.SScan(ctx, key, cursor, "", int64(vecScanCap)).Result()
		if err != nil {
			return nil, fmt.Errorf("scan vectors: %w", err)
		}
		ids = append(ids, page...)
		cursor = next
		if len(ids) >= vecScanCap || cursor == 0 {
			break
		}
	}

	if len(ids) >= vecScanCap {
		ids = ids[:vecScanCap]
		// SCARD is O(1), so reporting true corpus size costs nothing.
		total, err := rdb.SCard(ctx, key).Result()
		if err != nil {
			total = int64(len(ids))
		}
		if total > int64(vecScanCap) {
			log.Printf("query: tenant %s corpus %d exceeds scan_cap %d; scoring a partial set (recall reduced) - consider Qdrant-backed /search",
				tenantID, total, vecScanCap)
		}
	}
	return ids, nil
}

const (
	// queryReadBatch is how many records the /query scan scores per round trip,
	// and how many runners-up it keeps beyond topK.
	queryReadBatch = 256
	// queryBodyBatch is the batch size for reads that include text or metadata,
	// which can be hundreds of kilobytes per record.
	queryBodyBatch = 16
	// queryScanAttempts bounds how often a result cut short by concurrent
	// changes is scanned again.
	queryScanAttempts = 3
)

// queryScoreFields are the hash fields that decide whether a record matches and
// how it scores. Metadata is included only when a structured filter reads it.
func queryScoreFields(ctx context.Context) (fields []string, batch int) {
	fields, batch = []string{"embedding", "created_by", "visibility", "visibility_agents"}, queryReadBatch
	filters, _ := ctx.Value(memoryFilterContextKey{}).(*memoryFilters)
	for _, field := range memoryFilterFields {
		if field == "metadata" {
			if filters == nil || len(filters.Metadata) == 0 {
				continue
			}
			batch = queryBodyBatch
		}
		fields = append(fields, field)
	}
	return fields, batch
}

// queryResultFields are what a returned record needs: everything that is
// checked again, and the bodies.
var queryResultFields = append([]string{"embedding", "created_by", "visibility", "visibility_agents", "created_at_state", "text"}, memoryFilterFields...)

// readQueryRecords reads fields of each record in batches and passes them to
// visit in ids order. A missing or forgotten record has no fields.
func readQueryRecords(ctx context.Context, rdb *redis.Client, tenantID string, ids, fields []string, batchSize int, visit func(i int, data map[string]string)) error {
	for start := 0; start < len(ids); start += batchSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		batch := ids[start:min(start+batchSize, len(ids))]
		pipe := rdb.Pipeline()
		cmds := make([]*redis.SliceCmd, len(batch))
		forgotten := make([]*redis.IntCmd, len(batch))
		for i, id := range batch {
			cmds[i] = pipe.HMGet(ctx, vecKey(tenantID, id), fields...)
			forgotten[i] = pipe.Exists(ctx, memoryTombstoneKey(tenantID, id))
		}
		if _, err := pipe.Exec(ctx); err != nil {
			return fmt.Errorf("pipeline fetch: %w", err)
		}
		for i := range batch {
			// A lifecycle tombstone hides any residue under this ID.
			if tombstoneHidden(forgotten[i]) {
				visit(start+i, nil)
				continue
			}
			visit(start+i, hashFieldMap(fields, cmds[i].Val()))
		}
	}
	return nil
}

// searchResultBefore orders by score, best first. Equal scores order by ID, so
// which of them survive a top-K cut does not depend on the scan order.
func searchResultBefore(a, b searchResult) bool {
	if a.Score != b.Score {
		return a.Score > b.Score
	}
	return a.ID < b.ID
}

// searchVecs returns the topK best matches among the tenant's vectors, or every
// match when topK is not positive.
func searchVecs(ctx context.Context, rdb *redis.Client, tenantID, agentID string, tagFilter []string, query []float32, topK int, threshold float32, crossAgent bool) ([]searchResult, error) {
	var results []searchResult
	for attempt := 1; ; attempt++ {
		var short bool
		var err error
		results, short, err = scanVecs(ctx, rdb, tenantID, agentID, tagFilter, query, topK, threshold, crossAgent)
		if err != nil {
			return nil, err
		}
		if !short || attempt == queryScanAttempts {
			break
		}
	}

	// Record retrievals so the ACT-R activation model reflects real usage.
	ids := make([]string, len(results))
	for i := range results {
		ids[i] = results[i].ID
	}
	bumpAccessCounts(ctx, rdb, tenantID, ids)

	return results, nil
}

// scanVecs scores the corpus in batches on the fields that decide a match, and
// then reads the winners in full, so text is only ever held for winners.
//
// A record can change between the two reads, so the second one decides again:
// the match and the score come from the same read as the returned fields. A
// winner that no longer matches, or now ranks lower, gives way to the next best.
// short reports that so many gave way that the result is not full although
// lower-ranked matches were left out.
func scanVecs(ctx context.Context, rdb *redis.Client, tenantID, agentID string, tagFilter []string, query []float32, topK int, threshold float32, crossAgent bool) (results []searchResult, short bool, err error) {
	ids, err := listVecIDs(ctx, rdb, tenantID)
	if err != nil {
		return nil, false, err
	}
	if len(ids) == 0 {
		return []searchResult{}, false, nil
	}

	// Phase 7 (cooperative): when the flag is on and the caller declares an
	// agent, agent_id becomes "who is asking" and the result set is what that
	// agent may see (own + shared + non-isolated peers + legacy) rather than an
	// exact author match. Loaded once per scan so the per-document check is
	// a map lookup. Flag off => nil => the exact-match path below is unchanged.
	var isolated map[string]bool
	if crossAgent && agentID != "" {
		isolated = loadIsolatedAgents(ctx, rdb, tenantID)
	}

	match := func(id string, data map[string]string) (float32, bool) {
		if len(data) == 0 || !matchesMemoryContext(ctx, id, data) {
			return 0, false
		}
		// Filter by agent when requested. Flag off: legacy exact-author match.
		// Flag on: cooperative visibility (own + shared + non-isolated + legacy).
		if agentID != "" {
			if crossAgent {
				if !visibleToRequester(agentID, authorField(data), data["visibility"], data["visibility_agents"], isolated) {
					return 0, false
				}
			} else if data["agent_id"] != agentID {
				return 0, false
			}
		}
		// Filter by tag when requested. Untagged vectors are excluded when a
		// filter is supplied; surfaced normally when no filter is supplied.
		if !tagsIntersect(parseTags(data["tags"]), tagFilter) {
			return 0, false
		}
		var embedding []float32
		if err := json.Unmarshal([]byte(data["embedding"]), &embedding); err != nil {
			return 0, false
		}
		score := cosine(query, embedding)
		return score, score >= threshold
	}

	type candidate struct {
		searchResult
		read, gone bool
	}
	candidates := []candidate{}
	rank := func() {
		sort.Slice(candidates, func(i, j int) bool {
			return searchResultBefore(candidates[i].searchResult, candidates[j].searchResult)
		})
	}
	// Unread candidates are an ID and a score, so keeping a batch of runners-up
	// is cheap. Matches ranked below worstKept were left out.
	keep := topK + queryReadBatch
	var worstKept searchResult
	truncated := false
	trim := func() {
		if topK > 0 && len(candidates) > keep {
			rank()
			candidates = candidates[:keep]
			worstKept, truncated = candidates[keep-1].searchResult, true
		}
	}

	fields, batch := queryScoreFields(ctx)
	if err := readQueryRecords(ctx, rdb, tenantID, ids, fields, batch, func(i int, data map[string]string) {
		if score, ok := match(ids[i], data); ok {
			candidates = append(candidates, candidate{searchResult: searchResult{ID: ids[i], Score: score}})
			if len(candidates) == keep+queryReadBatch {
				trim()
			}
		}
	}); err != nil {
		return nil, false, err
	}
	trim()

	// Every round reads at least one more candidate, so this ends.
	for {
		rank()
		top := candidates
		if topK > 0 {
			top = top[:min(topK, len(top))]
		}
		var unread []int
		var unreadIDs []string
		for i := range top {
			if !top[i].read {
				unread, unreadIDs = append(unread, i), append(unreadIDs, top[i].ID)
			}
		}
		if len(unread) == 0 {
			results = make([]searchResult, len(top))
			for i := range top {
				results[i] = top[i].searchResult
			}
			return results, truncated && len(top) < topK, nil
		}
		if err := readQueryRecords(ctx, rdb, tenantID, unreadIDs, queryResultFields, queryBodyBatch, func(i int, data map[string]string) {
			c := &top[unread[i]]
			score, ok := match(c.ID, data)
			fresh := searchResult{ID: c.ID, Score: score}
			if !ok || (truncated && searchResultBefore(worstKept, fresh)) {
				c.gone = true
				return
			}
			meta := json.RawMessage(data["metadata"])
			if len(meta) == 0 || !json.Valid(meta) {
				meta = json.RawMessage(`{}`)
			}
			fresh.AgentID = data["agent_id"]
			fresh.Tags = parseTags(data["tags"])
			fresh.Metadata = meta
			fresh.Text = data["text"]
			fresh.CreatedAt = displayCreatedAt(data["created_at"])
			fresh.CreatedAtState = data["created_at_state"]
			c.searchResult, c.read = fresh, true
		}); err != nil {
			return nil, false, err
		}
		candidates = slices.DeleteFunc(candidates, func(c candidate) bool { return c.gone })
	}
}

// bumpAccessCounts increments the access_count field for each retrieved
// document so the consolidation activation model can distinguish frequently
// recalled memories from cold ones. Best-effort: errors are non-fatal to the
// read path.
func bumpAccessCounts(ctx context.Context, rdb *redis.Client, tenantID string, ids []string) {
	if len(ids) == 0 {
		return
	}
	pipe := rdb.Pipeline()
	for _, id := range ids {
		pipe.Eval(ctx, `if redis.call('EXISTS', KEYS[1]) == 1 then return redis.call('HINCRBY', KEYS[1], 'access_count', 1) end return 0`, []string{vecKey(tenantID, id)})
	}
	_, _ = pipe.Exec(ctx)
}

// cosine returns the cosine similarity between two float32 slices.
// Returns 0 if slices are empty or of different length.
func cosine(a, b []float32) float32 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, normA, normB float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		normA += float64(a[i]) * float64(a[i])
		normB += float64(b[i]) * float64(b[i])
	}
	if normA == 0 || normB == 0 {
		return 0
	}
	return float32(dot / (math.Sqrt(normA) * math.Sqrt(normB)))
}
