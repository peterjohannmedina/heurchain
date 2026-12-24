package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"time"

	"github.com/redis/go-redis/v9"
)

// ---------------------------------------------------------------------------
// GET /memory/manifest
//
// Auth: same as /store, /query — X-HeurChain-API-Key + X-HeurChain-Tenant.
//
// Returns a structured summary of what's stored for the tenant. An agent
// should call this BEFORE asking the user for information that might already
// be stored. Single round-trip; do not poll.
//
// Response shape:
//   {
//     "total":      <int>,
//     "tags":       [{"tag": "credential", "count": 3}, ...],
//     "agents":     [{"agent_id": "kimi", "count": 17}, ...],
//     "recent":     [{"id": "...", "tags": [...], "agent_id": "...", "created_at": "..."}, ...],
//     "tag_taxonomy": ["credential", "decision", "fact", "project-context", "system-config"]
//   }
//
// Suggested-tag taxonomy is published here so agents converge on consistent
// tag names. The server does not enforce it — any validateTags()-passing tag
// is accepted.
// ---------------------------------------------------------------------------

const manifestRecentLimit = 10

// suggestedTagTaxonomy is the published list of conventional tag names agents
// should prefer when applicable. Server-side enforcement is not on; this is
// guidance only.
var suggestedTagTaxonomy = []string{
	"credential",
	"decision",
	"fact",
	"project-context",
	"system-config",
	"conversation",
	"code",
}

type manifestTagCount struct {
	Tag   string `json:"tag"`
	Count int    `json:"count"`
}

type manifestAgentCount struct {
	AgentID string `json:"agent_id"`
	Count   int    `json:"count"`
}

type manifestRecentItem struct {
	ID             string   `json:"id"`
	AgentID        string   `json:"agent_id,omitempty"`
	Tags           []string `json:"tags,omitempty"`
	CreatedAt      string   `json:"created_at,omitempty"`
	CreatedAtState string   `json:"created_at_state,omitempty"`
}

// sortManifestRecent orders by created_at instant, newest first, with unknown
// dates last and ties broken by ID so the listing is deterministic.
func sortManifestRecent(recent []manifestRecentItem) {
	sort.Slice(recent, func(i, j int) bool {
		if cmp := compareMemoryCreatedAt(recent[i].CreatedAt, recent[j].CreatedAt); cmp != 0 {
			return cmp > 0
		}
		return recent[i].ID < recent[j].ID
	})
}

func (s *Server) handleMemoryManifest(w http.ResponseWriter, r *http.Request) {
	if handleCORSPreflight(w, r) {
		return
	}
	setCORSHeaders(w)
	if r.Method != http.MethodGet {
		jsonError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	apiKey := r.Header.Get(s.config.Auth.APIKeyHeader)
	tenantID := r.Header.Get(s.config.Auth.TenantHeader)
	if apiKey == "" {
		jsonError(w, "missing api key", http.StatusUnauthorized)
		return
	}
	if tenantID == "" || !validID.MatchString(tenantID) {
		jsonError(w, "missing or invalid tenant id", http.StatusBadRequest)
		return
	}

	ctx := r.Context()
	if _, err := validateAPIKey(ctx, s.rdb, s.db, tenantID, apiKey); err != nil {
		if writeAuthThrottled(w, err) {
			return
		}
		jsonError(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	summary, err := buildManifest(ctx, s.rdb, tenantID)
	if err != nil {
		log.Printf("manifest error tenant=%s: %v", tenantID, err)
		jsonError(w, "manifest failed", http.StatusInternalServerError)
		return
	}

	respondJSON(w, summary)
}

// vecReadBatch is how many records a whole-corpus listing reads per
// transaction.
const vecReadBatch = 256

// manifestFields are the hash fields the manifest and the agent listing rank
// on. The embedding, text and metadata stay in Redis: together they are nearly
// all of a record, and a large corpus of them does not fit in broker memory.
var manifestFields = []string{"agent_id", "tags", "created_at", "created_at_state"}

// readVecFields reads the named fields of each record, one batch at a time, and
// passes every record that exists and is not forgotten to visit, in ids order.
// After each batch it calls batchDone so the caller can trim what it keeps. It
// returns how many IDs a lifecycle tombstone hides, and stops between batches
// once ctx is done.
func readVecFields(ctx context.Context, rdb *redis.Client, tenantID string, ids, fields []string, visit func(id string, data map[string]string), batchDone func()) (int, error) {
	hidden := 0
	for start := 0; start < len(ids); start += vecReadBatch {
		if err := ctx.Err(); err != nil {
			return hidden, err
		}
		batch := ids[start:min(start+vecReadBatch, len(ids))]
		// One transaction per batch: a record deleted and stored again between
		// the reads below must not look like a record without fields.
		pipe := rdb.TxPipeline()
		values := make([]*redis.SliceCmd, len(batch))
		exists := make([]*redis.IntCmd, len(batch))
		forgotten := make([]*redis.IntCmd, len(batch))
		for i, id := range batch {
			key := vecKey(tenantID, id)
			values[i] = pipe.HMGet(ctx, key, fields...)
			// HMGET answers all nils both for a missing hash and for one that
			// has none of these fields. Only the second is a record.
			exists[i] = pipe.Exists(ctx, key)
			forgotten[i] = pipe.Exists(ctx, memoryTombstoneKey(tenantID, id))
		}
		// Any failed command fails the read, so a listing is never silently short.
		if _, err := pipe.Exec(ctx); err != nil {
			return hidden, fmt.Errorf("pipeline fetch: %w", err)
		}
		for i, id := range batch {
			// Lifecycle tombstone: not counted, not listed.
			if tombstoneHidden(forgotten[i]) {
				hidden++
				continue
			}
			if exists[i].Val() > 0 {
				visit(id, hashFieldMap(fields, values[i].Val()))
			}
		}
		batchDone()
	}
	return hidden, nil
}

// buildManifest scans the tenant's vector set and produces aggregate counts.
// Shared by /memory/manifest and the tenant-aware discovery augmentation.
// SMEMBERS keeps the total and the listing on one duplicate-free set of IDs;
// only the records behind them are read in batches.
func buildManifest(ctx context.Context, rdb *redis.Client, tenantID string) (map[string]interface{}, error) {
	ids, err := rdb.SMembers(ctx, vecSetKey(tenantID)).Result()
	if err != nil {
		return nil, fmt.Errorf("list vectors: %w", err)
	}

	out := map[string]interface{}{
		"total":              len(ids),
		"tags":               []manifestTagCount{},
		"agents":             []manifestAgentCount{},
		"recent":             []manifestRecentItem{},
		"tag_taxonomy":       suggestedTagTaxonomy,
		"generated_at":       time.Now().UTC().Format(time.RFC3339),
		"unknown_created_at": 0,
	}

	if len(ids) == 0 {
		return out, nil
	}

	tagCounts := make(map[string]int)
	agentCounts := make(map[string]int)
	recent := make([]manifestRecentItem, 0, manifestRecentLimit+vecReadBatch)
	unknownCreatedAt := 0

	hidden, err := readVecFields(ctx, rdb, tenantID, ids, manifestFields, func(id string, data map[string]string) {
		tags := parseTags(data["tags"])
		for _, t := range tags {
			tagCounts[t]++
		}
		if a := data["agent_id"]; a != "" {
			agentCounts[a]++
		}
		if data["created_at_state"] == "unknown" {
			unknownCreatedAt++
		}
		recent = append(recent, manifestRecentItem{
			ID:             id,
			AgentID:        data["agent_id"],
			Tags:           tags,
			CreatedAt:      displayCreatedAt(data["created_at"]),
			CreatedAtState: data["created_at_state"],
		})
	}, func() {
		sortManifestRecent(recent)
		recent = recent[:min(len(recent), manifestRecentLimit)]
	})
	if err != nil {
		return nil, err
	}

	// Sort tag/agent counts: highest count first, stable name tiebreak.
	tagList := make([]manifestTagCount, 0, len(tagCounts))
	for t, c := range tagCounts {
		tagList = append(tagList, manifestTagCount{Tag: t, Count: c})
	}
	sort.Slice(tagList, func(i, j int) bool {
		if tagList[i].Count != tagList[j].Count {
			return tagList[i].Count > tagList[j].Count
		}
		return tagList[i].Tag < tagList[j].Tag
	})

	agentList := make([]manifestAgentCount, 0, len(agentCounts))
	for a, c := range agentCounts {
		agentList = append(agentList, manifestAgentCount{AgentID: a, Count: c})
	}
	sort.Slice(agentList, func(i, j int) bool {
		if agentList[i].Count != agentList[j].Count {
			return agentList[i].Count > agentList[j].Count
		}
		return agentList[i].AgentID < agentList[j].AgentID
	})

	out["total"] = len(ids) - hidden
	out["tags"] = tagList
	out["agents"] = agentList
	out["recent"] = recent
	out["unknown_created_at"] = unknownCreatedAt
	return out, nil
}

// manifestSummaryLine renders a one-line natural-language summary suitable for
// embedding in the discovery markdown response. Returns "" when the tenant has
// no stored memories.
func manifestSummaryLine(m map[string]interface{}) string {
	total, _ := m["total"].(int)
	if total == 0 {
		return ""
	}
	tags, _ := m["tags"].([]manifestTagCount)
	pieces := make([]string, 0, len(tags))
	for i, tc := range tags {
		if i >= 5 {
			break
		}
		pieces = append(pieces, fmt.Sprintf("%s (%d)", tc.Tag, tc.Count))
	}
	if len(pieces) == 0 {
		return fmt.Sprintf("You have %d stored memories for this tenant (untagged). Query before asking the human.", total)
	}
	tagList, _ := json.Marshal(pieces)
	_ = tagList
	joined := ""
	for i, p := range pieces {
		if i > 0 {
			joined += ", "
		}
		joined += p
	}
	return fmt.Sprintf("You have %d stored memories across these tags: %s. Query the relevant tag before asking the human.", total, joined)
}
