package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// ---------------------------------------------------------------------------
// Key helpers
// ---------------------------------------------------------------------------

func sessMetaKey(tenantID, sessionID string) string {
	return fmt.Sprintf("tenant:%s:sess:%s:meta", tenantID, sessionID)
}

func sessCtxKey(tenantID, sessionID string) string {
	return fmt.Sprintf("tenant:%s:sess:%s:ctx", tenantID, sessionID)
}

func sessMemoryCtxKey(tenantID, sessionID string) string {
	return fmt.Sprintf("tenant:%s:sess:%s:memory-ctx", tenantID, sessionID)
}

func agentSessSetKey(tenantID, agentID string) string {
	return fmt.Sprintf("tenant:%s:agent:%s:sessions", tenantID, agentID)
}

// ---------------------------------------------------------------------------
// Session lifecycle
// ---------------------------------------------------------------------------

const defaultSessionTTLSeconds = 3600

// maxSessionTTLSeconds caps a session's lifetime (30 days). Clamping happens
// on the integer, before the time.Duration conversion: a large ttl_seconds
// would otherwise overflow to a negative TTL, and a negative EXPIRE deletes
// the session meta key in the same transaction that created it.
const maxSessionTTLSeconds = 30 * 24 * 3600

func startSession(ctx context.Context, rdb *redis.Client, tenantID, agentID string, ttlSeconds int) (string, error) {
	if ttlSeconds <= 0 {
		ttlSeconds = defaultSessionTTLSeconds
	}
	if ttlSeconds > maxSessionTTLSeconds {
		ttlSeconds = maxSessionTTLSeconds
	}

	sessionID := uuid.New().String()
	now := time.Now().UTC().Format(time.RFC3339)

	metaKey := sessMetaKey(tenantID, sessionID)
	agentSetKey := agentSessSetKey(tenantID, agentID)
	ttl := time.Duration(ttlSeconds) * time.Second

	pipe := rdb.TxPipeline()
	pipe.HSet(ctx, metaKey, "agent_id", agentID, "created_at", now, "last_seen", now, "ttl_s", ttlSeconds)
	pipe.SAdd(ctx, agentSetKey, sessionID)
	pipe.Expire(ctx, metaKey, ttl)
	// Adding a short session must not shorten the life of the agent index.
	agentSetTTL := max(ttl, 24*time.Hour)
	pipe.ExpireNX(ctx, agentSetKey, agentSetTTL)
	pipe.ExpireGT(ctx, agentSetKey, agentSetTTL)
	_, err := pipe.Exec(ctx)
	if err != nil {
		return "", err
	}
	return sessionID, nil
}

// memoryContextLinked reports whether id is already in the session's context
// list, so an unchanged replay of a store can leave the list untouched.
func memoryContextLinked(ctx context.Context, rdb *redis.Client, tenantID, sessionID, id string) (bool, error) {
	_, err := rdb.LPos(ctx, sessMemoryCtxKey(tenantID, sessionID), id, redis.LPosArgs{}).Result()
	if err == redis.Nil {
		return false, nil
	}
	return err == nil, err
}

func endSession(ctx context.Context, rdb *redis.Client, tenantID, sessionID string) error {
	metaKey := sessMetaKey(tenantID, sessionID)

	agentID, err := rdb.HGet(ctx, metaKey, "agent_id").Result()
	if err == redis.Nil {
		return nil
	}
	if err != nil {
		return err
	}

	agentSetKey := agentSessSetKey(tenantID, agentID)
	ctxKey := sessCtxKey(tenantID, sessionID)

	pipe := rdb.TxPipeline()
	pipe.SRem(ctx, agentSetKey, sessionID)
	pipe.Del(ctx, metaKey, ctxKey, sessMemoryCtxKey(tenantID, sessionID))
	_, err = pipe.Exec(ctx)
	return err
}

// ---------------------------------------------------------------------------
// Context list
// ---------------------------------------------------------------------------

// appendMemoryContext links a stored memory to an existing session. Context
// reads resolve canonical records so corrections and forgetting apply on resume.
func appendMemoryContext(ctx context.Context, rdb *redis.Client, tenantID, sessionID, id string) error {
	// References retain no extra body copy: correction and forget must also
	// apply when a caller resumes a session. The existence check and sliding
	// expiry are atomic so an expired session cannot be recreated by a store.
	const script = `
if redis.call('EXISTS', KEYS[1]) == 0 then return 0 end
local ttl = tonumber(redis.call('HGET', KEYS[1], 'ttl_s'))
if not ttl or ttl <= 0 then ttl = tonumber(ARGV[3]) end
redis.call('LREM', KEYS[2], 0, ARGV[1])
redis.call('LPUSH', KEYS[2], ARGV[1])
redis.call('LTRIM', KEYS[2], 0, 49)
redis.call('HSET', KEYS[1], 'last_seen', ARGV[2])
redis.call('EXPIRE', KEYS[1], ttl)
redis.call('EXPIRE', KEYS[2], ttl)
local agent = redis.call('HGET', KEYS[1], 'agent_id')
if agent then
  local sessions = ARGV[4] .. agent .. ':sessions'
  redis.call('SADD', sessions, ARGV[5])
  if redis.call('TTL', sessions) < ttl then redis.call('EXPIRE', sessions, ttl) end
end
return 1`
	return redis.NewScript(script).Run(ctx, rdb,
		[]string{sessMetaKey(tenantID, sessionID), sessMemoryCtxKey(tenantID, sessionID)},
		id, time.Now().UTC().Format(time.RFC3339), defaultSessionTTLSeconds, "tenant:"+tenantID+":agent:", sessionID).Err()
}

func getContext(ctx context.Context, rdb *redis.Client, tenantID, sessionID string, n int) ([]string, error) {
	if n <= 0 {
		return []string{}, nil
	}
	const script = `
if redis.call('EXISTS', KEYS[1]) == 0 then return {} end
return redis.call('LRANGE', KEYS[2], 0, 49)`
	ids, err := redis.NewScript(script).Run(ctx, rdb,
		[]string{sessMetaKey(tenantID, sessionID), sessMemoryCtxKey(tenantID, sessionID)}).StringSlice()
	if err != nil {
		return nil, err
	}
	items := make([]string, 0, n)
	for _, id := range ids {
		fields, status, err := readMemoryFields(ctx, rdb, tenantID, id)
		if errors.Is(err, errMemoryForgotten) || errors.Is(err, errMemoryNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if text := memoryRecordFromFields(id, status, fields).Text; text != "" {
			items = append(items, text)
		}
		if len(items) == n {
			break
		}
	}
	return items, nil
}

// ---------------------------------------------------------------------------
// Agent sessions
// ---------------------------------------------------------------------------

func agentSessions(ctx context.Context, rdb *redis.Client, tenantID, agentID string) ([]string, error) {
	agentSetKey := agentSessSetKey(tenantID, agentID)
	ids, err := rdb.SMembers(ctx, agentSetKey).Result()
	if err != nil || len(ids) == 0 {
		return ids, err
	}
	pipe := rdb.Pipeline()
	exists := make([]*redis.IntCmd, len(ids))
	for i, id := range ids {
		exists[i] = pipe.Exists(ctx, sessMetaKey(tenantID, id))
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, err
	}
	active := make([]string, 0, len(ids))
	var expired []interface{}
	for i, id := range ids {
		if exists[i].Val() == 0 {
			expired = append(expired, id)
		} else {
			active = append(active, id)
		}
	}
	if len(expired) > 0 {
		if err := rdb.SRem(ctx, agentSetKey, expired...).Err(); err != nil {
			return nil, err
		}
	}
	return active, nil
}

type agentMemoryItem struct {
	ID             string                 `json:"id"`
	Text           string                 `json:"text"`
	Tags           []string               `json:"tags,omitempty"`
	Metadata       map[string]interface{} `json:"metadata,omitempty"`
	CreatedAt      string                 `json:"created_at,omitempty"`
	CreatedAtState string                 `json:"created_at_state,omitempty"`
}

// agentMemoryFields adds the bodies, read only for the memories returned.
var agentMemoryFields = append([]string{"text", "metadata"}, manifestFields...)

// agentListAttempts bounds how often a listing cut short by concurrent forgets
// is ranked again.
const agentListAttempts = 3

// recentAgentMemories lists an agent's newest memories, at most limit.
func recentAgentMemories(ctx context.Context, rdb *redis.Client, tenantID, agentID string, limit int) ([]agentMemoryItem, error) {
	for attempt := 1; ; attempt++ {
		items, short, err := scanAgentMemories(ctx, rdb, tenantID, agentID, limit)
		if err != nil || !short || attempt == agentListAttempts {
			return items, err
		}
	}
}

// scanAgentMemories ranks the corpus on small fields and then reads the newest
// in full. short reports that so many of them disappeared in between that the
// list is not full although older memories were left out.
func scanAgentMemories(ctx context.Context, rdb *redis.Client, tenantID, agentID string, limit int) (items []agentMemoryItem, short bool, err error) {
	ids, err := rdb.SMembers(ctx, vecSetKey(tenantID)).Result()
	if err != nil {
		return nil, false, fmt.Errorf("list vectors: %w", err)
	}

	// Keep runners-up as well, so a memory forgotten or moved before its body is
	// read is replaced by the next newest.
	keep, truncated := limit+vecReadBatch, false
	ranked := make([]manifestRecentItem, 0, keep+vecReadBatch)
	if _, err := readVecFields(ctx, rdb, tenantID, ids, manifestFields, func(id string, data map[string]string) {
		if data["agent_id"] == agentID {
			ranked = append(ranked, manifestRecentItem{ID: id, CreatedAt: displayCreatedAt(data["created_at"])})
		}
	}, func() {
		if len(ranked) > keep {
			sortManifestRecent(ranked)
			ranked, truncated = ranked[:keep], true
		}
	}); err != nil {
		return nil, false, err
	}
	sortManifestRecent(ranked)

	items = make([]agentMemoryItem, 0, limit)
	for len(ranked) > 0 && len(items) < limit {
		next := make([]string, min(len(ranked), limit-len(items)))
		for i := range next {
			next[i] = ranked[i].ID
		}
		ranked = ranked[len(next):]
		// Every field comes from this read, so a memory corrected since it was
		// ranked is returned whole, never as a mix of two revisions.
		if _, err := readVecFields(ctx, rdb, tenantID, next, agentMemoryFields, func(id string, data map[string]string) {
			if data["agent_id"] != agentID {
				return
			}
			item := agentMemoryItem{
				ID:             id,
				Text:           data["text"],
				Tags:           parseTags(data["tags"]),
				CreatedAt:      displayCreatedAt(data["created_at"]),
				CreatedAtState: data["created_at_state"],
			}
			if raw := data["metadata"]; raw != "" {
				_ = json.Unmarshal([]byte(raw), &item.Metadata)
			}
			items = append(items, item)
		}, func() {}); err != nil {
			return nil, false, err
		}
	}

	sort.Slice(items, func(i, j int) bool {
		if cmp := compareMemoryCreatedAt(items[i].CreatedAt, items[j].CreatedAt); cmp != 0 {
			return cmp > 0
		}
		return items[i].ID < items[j].ID
	})
	return items, truncated && len(items) < limit, nil
}

func parseAgentPath(path string) (agentID string, recall bool, ok bool) {
	trimmed := strings.TrimPrefix(path, "/agent/")
	parts := strings.Split(trimmed, "/")
	if len(parts) == 1 && validID.MatchString(parts[0]) {
		return parts[0], false, true
	}
	if len(parts) == 2 && validID.MatchString(parts[0]) && parts[1] == "recall" {
		return parts[0], true, true
	}
	return "", false, false
}

// ---------------------------------------------------------------------------
// HTTP handlers
// ---------------------------------------------------------------------------

func (s *Server) handleSessionStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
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

	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	var req struct {
		AgentID    string `json:"agent_id"`
		TTLSeconds int    `json:"ttl_seconds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, "invalid json body", http.StatusBadRequest)
		return
	}
	// agent_id becomes part of the agent's session-index key; hold it to the
	// same shape every other write path enforces.
	if req.AgentID != "" && !validID.MatchString(req.AgentID) {
		jsonError(w, "invalid agent_id (alphanumeric, dash, dot, underscore only)", http.StatusBadRequest)
		return
	}

	sessionID, err := startSession(ctx, s.rdb, tenantID, req.AgentID, req.TTLSeconds)
	if err != nil {
		log.Printf("session start error tenant=%s: %v", tenantID, err)
		jsonError(w, "session start failed", http.StatusInternalServerError)
		return
	}

	respondJSON(w, map[string]interface{}{"session_id": sessionID})
}

func (s *Server) handleSessionEnd(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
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

	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	var req struct {
		SessionID string `json:"session_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, "invalid json body", http.StatusBadRequest)
		return
	}

	if err := endSession(ctx, s.rdb, tenantID, req.SessionID); err != nil {
		log.Printf("session end error tenant=%s: %v", tenantID, err)
		jsonError(w, "session end failed", http.StatusInternalServerError)
		return
	}

	respondJSON(w, map[string]interface{}{
		"ok": true,
	})
}

func (s *Server) handleSessionCtx(w http.ResponseWriter, r *http.Request) {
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

	path := strings.TrimPrefix(r.URL.Path, "/session/")
	parts := strings.Split(path, "/")
	if len(parts) < 2 || parts[1] != "context" {
		jsonError(w, "invalid path", http.StatusBadRequest)
		return
	}
	sessionID := parts[0]

	n := 20
	if nStr := r.URL.Query().Get("n"); nStr != "" {
		if parsed, err := strconv.Atoi(nStr); err == nil {
			n = parsed
		}
	}
	if n > 50 {
		n = 50
	}
	if n <= 0 {
		n = 20
	}

	items, err := getContext(ctx, s.rdb, tenantID, sessionID, n)
	if err != nil {
		log.Printf("session context error tenant=%s: %v", tenantID, err)
		jsonError(w, "get context failed", http.StatusInternalServerError)
		return
	}

	respondJSON(w, map[string]interface{}{
		"items": items,
	})
}

func (s *Server) handleAgentRecall(w http.ResponseWriter, r *http.Request) {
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

	agentName, recall, ok := parseAgentPath(r.URL.Path)
	if !ok {
		jsonError(w, "invalid path", http.StatusBadRequest)
		return
	}

	if !recall {
		limit := 10
		if raw := r.URL.Query().Get("limit"); raw != "" {
			if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
				limit = parsed
			}
		}
		if limit > 50 {
			limit = 50
		}
		items, err := recentAgentMemories(ctx, s.rdb, tenantID, agentName, limit)
		if err != nil {
			log.Printf("agent memories error tenant=%s agent=%s: %v", tenantID, agentName, err)
			jsonError(w, "agent memories failed", http.StatusInternalServerError)
			return
		}
		respondJSONItems(w, map[string]interface{}{
			"agent_id": agentName,
			"count":    len(items),
		}, "items", items)
		return
	}

	sessionIDs, err := agentSessions(ctx, s.rdb, tenantID, agentName)
	if err != nil {
		log.Printf("agent recall error tenant=%s: %v", tenantID, err)
		jsonError(w, "agent recall failed", http.StatusInternalServerError)
		return
	}

	respondJSON(w, map[string]interface{}{
		"session_ids": sessionIDs,
	})
}
