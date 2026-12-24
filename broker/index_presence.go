package main

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// A single observation must cover the whole active set, including residue.
// This limit applies only to the diagnostic. There is no continuation or apply.
const maxPresenceMembers = 64

// Each WATCH pins a request-pool connection across the Qdrant lookup.
// Bound these observations across all tenants and Server instances.
const maxConcurrentPresence = 2

var presenceSlots = make(chan struct{}, maxConcurrentPresence)

var (
	errPresenceBusy       = errors.New("diagnostic busy")
	errPresenceBudget     = errors.New("active set exceeds diagnostic budget")
	errPresenceIncomplete = errors.New("incomplete active set")
	errPresenceEmpty      = errors.New("no eligible records")
	errPresenceAmbiguous  = errors.New("ambiguous point ownership")
	errPresenceUnknown    = errors.New("unverified point response")
)

// GET /admin/index/presence uses admin auth and exactly one tenant header.
// Never include document IDs, dependency errors or partial counts in a refusal.
func (s *Server) handleAdminIndexPresence(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	reject := func(code int, status, reason string) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(code)
		respondJSON(w, map[string]any{"advisory": true, "status": status, "error": reason})
	}
	keyHeader := s.config.Auth.APIKeyHeader
	if len(r.Header.Values("Authorization")) != 1 || !s.checkAdminAuth(r) ||
		len(r.Header.Values(apiKeyHeaderName)) != 0 ||
		(!strings.EqualFold(keyHeader, "Authorization") && len(r.Header.Values(keyHeader)) != 0) {
		reject(http.StatusUnauthorized, "unknown", "unauthorized")
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		reject(http.StatusMethodNotAllowed, "unknown", "method_not_allowed")
		return
	}
	header := s.config.Auth.TenantHeader
	tenant := r.Header.Get(header)
	if len(r.Header.Values(header)) != 1 || !validID.MatchString(tenant) || tenant == "." || tenant == ".." ||
		(!strings.EqualFold(header, tenantHeaderName) && len(r.Header.Values(tenantHeaderName)) != 0) ||
		r.URL.RawQuery != "" || r.URL.ForceQuery || r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
		reject(http.StatusBadRequest, "unknown", "expected_one_tenant_header_only")
		return
	}
	// HTTP/2 can wrap an empty body. Confirm EOF with at most one byte.
	if r.Body != nil {
		var first [1]byte
		if n, err := r.Body.Read(first[:]); n != 0 || err != io.EOF {
			reject(http.StatusBadRequest, "unknown", "unexpected_body")
			return
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	checkTenant := func() bool {
		var active int
		err := s.db.QueryRowContext(ctx, `SELECT 1 FROM tenants WHERE id = ? AND status = 'active'`, tenant).Scan(&active)
		if errors.Is(err, sql.ErrNoRows) {
			reject(http.StatusNotFound, "unknown", "no_active_tenant")
			return false
		}
		if err != nil || ctx.Err() != nil {
			reject(http.StatusServiceUnavailable, "unknown", "tenant_unavailable")
			return false
		}
		return true
	}
	if !checkTenant() {
		return
	}
	checked, present, err := observeIndexPresence(ctx, s.rdb, defaultQdrantClient, tenant)
	if (err == nil || err == errPresenceAmbiguous) && !checkTenant() {
		return
	}
	switch err {
	case nil:
		respondJSON(w, map[string]any{
			"advisory": true, "status": "observed", "tenant_id": tenant,
			"checked": checked, "present": present, "missing": checked - present,
		})
	case errPresenceAmbiguous:
		reject(http.StatusConflict, "ambiguous", "owner_conflict")
	case errPresenceBudget:
		reject(http.StatusConflict, "unknown", "over_budget")
	case errPresenceIncomplete:
		reject(http.StatusConflict, "unknown", "incomplete_snapshot")
	case errPresenceEmpty:
		reject(http.StatusConflict, "unknown", "no_eligible_records")
	case redis.TxFailedErr:
		reject(http.StatusConflict, "unknown", "snapshot_changed")
	case errPresenceBusy:
		reject(http.StatusServiceUnavailable, "unknown", "diagnostic_busy")
	case errPresenceUnknown:
		reject(http.StatusServiceUnavailable, "unknown", "unverified_point_response")
	default:
		reject(http.StatusServiceUnavailable, "unknown", "observation_unavailable")
	}
}

// Keep admission and enumeration atomic. SSCAN COUNT is only a hint. Check
// lengths here too so malformed members never expand the reply sent to Go.
const presenceMembers = `
local n = redis.call('SCARD', KEYS[1])
if n > tonumber(ARGV[1]) then return {tostring(n)} end
local members = redis.call('SMEMBERS', KEYS[1])
for _, id in ipairs(members) do
  if #id > tonumber(ARGV[2]) then return {} end
end
return {tostring(n), unpack(members)}
`

// The set may have changed before WATCH. Equal size and membership of every
// distinct ID prove equality at this read. Check exclusion markers before
// touching an active hash. Never fetch a vector, memory body or vault content.
const presenceEligibility = `
if redis.call('SCARD', KEYS[1]) ~= #ARGV then return {-1} end
local eligible = {}
for i, id in ipairs(ARGV) do
  if redis.call('SISMEMBER', KEYS[1], id) ~= 1 then return {-1} end
  local k = 3 * i - 1
  if redis.call('EXISTS', KEYS[k+1], KEYS[k+2]) > 0 then
    eligible[i] = 0
  elseif redis.call('HSTRLEN', KEYS[k], 'embedding') == 0 then
    return {-2}
  else
    eligible[i] = 1
  end
end
return eligible
`

func readPresenceMembers(ctx context.Context, rdb *redis.Client, set string) ([]string, error) {
	rows, err := rdb.EvalRO(ctx, presenceMembers, []string{set}, maxPresenceMembers, maxIdentifierLength).StringSlice()
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, errPresenceIncomplete
	}
	n, err := strconv.Atoi(rows[0])
	if err != nil || n < 0 {
		return nil, errPresenceIncomplete
	}
	if n > maxPresenceMembers {
		return nil, errPresenceBudget
	}
	ids := rows[1:]
	if n != len(ids) {
		return nil, errPresenceIncomplete
	}
	if n == 0 {
		return nil, errPresenceEmpty
	}
	slices.Sort(ids)
	for i, id := range ids {
		if !validID.MatchString(id) || (i > 0 && id == ids[i-1]) {
			return nil, errPresenceIncomplete
		}
	}
	return ids, nil
}

func observeIndexPresence(ctx context.Context, rdb *redis.Client, q *QdrantClient, tenant string) (int, int, error) {
	// Acquire before the first Redis command. Keep the slot until Watch
	// has closed its transaction, including on cancellation or failure.
	select {
	case presenceSlots <- struct{}{}:
		defer func() { <-presenceSlots }()
	default:
		return 0, 0, errPresenceBusy
	}

	set := vecSetKey(tenant)
	ids, err := readPresenceMembers(ctx, rdb, set)
	if err != nil {
		return 0, 0, err
	}

	// Even an excluded raw member can alias the wire ID of a live record.
	// Only conflicts involving an eligible record affect the observation.
	wires := slices.Clone(ids)
	ownerCount := make(map[string]int, len(ids))
	keys := []string{set}
	for i, id := range ids {
		ensureUUID(&wires[i])
		ownerCount[wires[i]]++
		keys = append(keys, vecKey(tenant, id), memoryTombstoneKey(tenant, id), memoryVaultKey(tenant, id))
	}

	var checked, present int
	err = rdb.Watch(ctx, func(tx *redis.Tx) error {
		states, err := tx.EvalRO(ctx, presenceEligibility, keys, ids).Int64Slice()
		if err != nil {
			return err
		}
		if len(states) == 1 && states[0] == -1 {
			return redis.TxFailedErr
		}
		if len(states) != len(ids) {
			return errPresenceIncomplete
		}
		owners := make(map[string]string, len(ids))
		for i, state := range states {
			switch state {
			case 0:
				continue
			case 1:
				if ownerCount[wires[i]] != 1 {
					return errPresenceAmbiguous
				}
				owners[wires[i]] = ids[i]
			default:
				return errPresenceIncomplete
			}
		}
		checked = len(owners)
		if checked == 0 {
			return errPresenceEmpty
		}
		var probeErr error
		present, probeErr = q.probePointOwners(ctx, tenant, owners)
		if probeErr != nil && probeErr != errPresenceAmbiguous {
			return probeErr
		}

		// EXEC contains a single read. WATCH detects even a swap that was
		// undone, a lifecycle change or an acknowledgement during the probe.
		// Discard the observation on conflict. Never retry against a new set.
		var size *redis.IntCmd
		_, err = tx.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
			size = pipe.SCard(ctx, set)
			return nil
		})
		if err != nil {
			return err
		}
		if size.Val() != int64(len(ids)) {
			return redis.TxFailedErr
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return probeErr
	}, keys...)
	if err != nil {
		return 0, 0, err
	}
	return checked, present, nil
}
