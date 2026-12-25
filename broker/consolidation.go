package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// ConsolidationConfig holds operator-tunable parameters for the ACT-R
// memory-consolidation worker. Wire from main.go via SetConsolidationConfig
// at startup; defaults below match the historical hardcoded values so a
// missing config block produces unchanged behavior.
type ConsolidationConfig struct {
	Interval           time.Duration
	PromotionThreshold float64
	DecayRates         map[string]float64

	// PromoteLive arms the destructive half of consolidation. False = dry-run:
	// log what would be vaulted, change no memory. Sweep progress is still saved.
	PromoteLive bool

	// DecayDefault is the decay rate for namespaces absent from DecayRates.
	DecayDefault float64

	// DemoteFraction > 0 switches consolidation to a relative cut (demote the
	// lowest-activation N of each tenant's corpus) instead of comparing A_i to
	// PromotionThreshold. 0 keeps the legacy absolute-threshold behaviour.
	// See demote.go for the rank-based selector.
	DemoteFraction float64

	// DemoteFloor caps documents demoted per sweep when DemoteFraction > 0.
	DemoteFloor int

	// DemoteMinWorkingSet is the smallest active set the rank cut may leave
	// behind, undated records included. 0 disables the floor.
	DemoteMinWorkingSet int
}

// defaultDemoteMinWorkingSet is the floor applied when the operator sets none.
const defaultDemoteMinWorkingSet = 100

// consolidationCfg is read by decayRate / activation / consolidateTenant.
// Package-level state matches the pre-existing pattern in this file
// (workers run as goroutines outside the Server struct) and keeps the
// activation() signature stable for callers in promoteSingleDoc.
var consolidationCfg = &ConsolidationConfig{
	Interval:           time.Hour,
	PromotionThreshold: -2.0,
	DecayRates: map[string]float64{
		"ops":   3.0,
		"notes": 1.0,
		"self":  0.1,
	},
	// Dry-run unless an operator arms it in broker.yaml.
	PromoteLive:  false,
	DecayDefault: 1.0,
	// Protective by default, so a rank cut switched on without a floor being
	// chosen cannot drain a small or idle tenant.
	DemoteMinWorkingSet: defaultDemoteMinWorkingSet,
}

// SetConsolidationConfig injects operator-tunable parameters loaded from
// broker.yaml. Safe to call once at startup; later calls overwrite.
func SetConsolidationConfig(cfg *ConsolidationConfig) {
	if cfg == nil {
		return
	}
	if cfg.Interval <= 0 {
		cfg.Interval = consolidationCfg.Interval
	}
	if cfg.PromotionThreshold == 0 {
		cfg.PromotionThreshold = consolidationCfg.PromotionThreshold
	}
	if cfg.DecayRates == nil {
		cfg.DecayRates = consolidationCfg.DecayRates
	}
	if cfg.DecayDefault <= 0 {
		cfg.DecayDefault = consolidationCfg.DecayDefault
	}
	if cfg.DemoteFloor <= 0 {
		cfg.DemoteFloor = 1000
	}
	// DemoteMinWorkingSet is taken as given: 0 is a deliberate "no floor", and
	// loadConfig has already turned an absent value into the default.
	if cfg.DemoteMinWorkingSet < 0 {
		cfg.DemoteMinWorkingSet = defaultDemoteMinWorkingSet
	}
	consolidationCfg = cfg
}

// decayRate returns the per-namespace decay rate, falling back to the
// configured default for unknown namespaces.
//
// The empty namespace hits this fallback, and that is the common case for any
// document written before namespace persistence landed — so DecayDefault
// effectively governs the whole legacy corpus, not an edge case.
func decayRate(namespace string) float64 {
	if r, ok := consolidationCfg.DecayRates[namespace]; ok {
		return r
	}
	return consolidationCfg.DecayDefault
}

// activationAccessCount reads a document's access_count for the
// absolute-threshold selector.
//
// An absent field means 1, not 0. The two are different facts and only one of
// them justifies -Inf: 0 is "recorded as never read", while absent is "this
// record predates the field", which is what every vector written before the
// seed in storeVec looks like. Reading both as 0 made activation return -Inf
// for the whole pre-existing corpus, and because -Inf is below every finite
// threshold the first sweep — or the first press of "Flush working memory",
// which runs this selector directly — would vault that entire corpus in one
// pass. Treating absent as the seed value gives those records the same footing
// as a freshly stored one; an explicit 0 keeps its deliberate -Inf.
func activationAccessCount(data map[string]string) int {
	acStr := data["access_count"]
	if acStr == "" {
		return 1
	}
	ac, err := strconv.Atoi(acStr)
	if err != nil {
		return 1
	}
	return ac
}

// activation computes ACT-R A_i = log(access_count × (age_seconds+1)^-d)
// for a single document. Never-accessed items return -Inf so they sort
// below any finite threshold.
func activation(accessCount int, ageSeconds float64, namespace string) float64 {
	if accessCount <= 0 {
		return math.Inf(-1)
	}
	d := decayRate(namespace)
	base := ageSeconds + 1.0
	if base <= 0 {
		base = 1.0
	}
	return math.Log(float64(accessCount) * math.Pow(base, -d))
}

// consolidateTenant is sweepThreshold in the worker's scope, returning only the
// count. The worker itself goes through consolidateOne; tests use this form.
func consolidateTenant(ctx context.Context, rdb *redis.Client, tenantID string) (int, error) {
	res, err := sweepThreshold(ctx, rdb, tenantID, sweepWorker)
	return res.promoted, err
}

// thresholdFields are the stored fields the threshold selector reads: the ones
// activation needs, the unknown-time marker, and the write revision the move
// rechecks. The rest of the record, including its embedding, is not fetched.
var thresholdFields = []string{"created_at", "created_at_state", "access_count", "namespace", "index_revision"}

// sweepThreshold scores a tenant's active records and promotes any whose
// activation A_i falls below the configured promotion threshold into the cold
// vault.
//
// ACT-R FORGETTING SEMANTICS — this is intentional, not a bug:
// once a document is vaulted it is REMOVED from the active retrieval
// set. /query, /search, BM25, and RRF will not surface it. The data is
// preserved at `tenant:%s:vault:%s` and can be recovered out-of-band
// via /vault/export, but does NOT participate in normal retrieval ranking.
//
// Rationale: in a working-memory model, low-activation items should stop
// competing for ranking slots so high-activation items dominate. If
// recoverable-but-rankable behavior is needed, the vault must be wired
// into the retrieval pool explicitly as a low-prior pool fused via RRF.
//
// It pages through the tenant's own vec set, as scanActivations does. A hash
// that is not a member of that set is not an active record and is left alone. A
// keyspace SCAN costs O(every tenant's keys), so in a large database the
// deadline expired before the scan reached some of this tenant's records, and
// starting over each time meant it never did.
//
// The deadline bounds one call, not the pass. A call that is cut short returns
// errSweepIncomplete, and the next one in the same scope continues from the
// last page that was fully handled. A page is repeated rather than skipped
// when in doubt, and SSCAN may return a member twice. Both are safe: a moved
// record is not moved again, and a record that stayed is scored again.
//
// A nil error means the pass handled every record that was active from
// res.started until now. If Redis denies INFO, a restart during the call goes
// unseen, so a pass of more than one page then never returns nil.
func sweepThreshold(ctx context.Context, rdb *redis.Client, tenantID string, scope sweepScope) (res sweepResult, err error) {
	asOf := time.Now()
	const scanCount = int64(100)

	pass, err := resumeSweep(ctx, rdb, tenantID, scope)
	if err != nil {
		consolidationMetrics.sweepIncomplete.Add(1)
		return res, sweepIncomplete(err)
	}
	res.started = pass.Started
	defer func() {
		if errors.Is(err, errSweepIncomplete) {
			consolidationMetrics.sweepIncomplete.Add(1)
			if pass.RunID == "" {
				err = fmt.Errorf("%w (progress not kept because Redis INFO is unavailable; the next pass starts over)", err)
			}
		}
	}()

	for {
		if err := ctx.Err(); err != nil {
			return res, sweepIncomplete(err)
		}

		ids, next, err := rdb.SScan(ctx, vecSetKey(tenantID), pass.Cursor, "", scanCount).Result()
		if err != nil {
			return res, sweepIncomplete(fmt.Errorf("scan tenant %s: %w", tenantID, err))
		}

		// Pipeline the reads for this page — one round-trip instead of N.
		pipe := rdb.Pipeline()
		cmds := make([]*redis.SliceCmd, len(ids))
		for i, id := range ids {
			cmds[i] = pipe.HMGet(ctx, vecKey(tenantID, id), thresholdFields...)
		}
		// A key of another type is not a record and never will be, so it must
		// not hold the pass here. Any other error means the page was not read.
		// Exec alone reports a pipeline that never got a connection.
		_, readErr := pipe.Exec(ctx)
		for i := 0; i < len(cmds) && (readErr == nil || redis.HasErrorPrefix(readErr, "WRONGTYPE")); i++ {
			readErr = cmds[i].Err()
		}
		if readErr != nil && !redis.HasErrorPrefix(readErr, "WRONGTYPE") {
			return res, sweepIncomplete(fmt.Errorf("read tenant %s: %w", tenantID, readErr))
		}

		for i, docID := range ids {
			key := vecKey(tenantID, docID)
			if err := cmds[i].Err(); err != nil {
				log.Printf("consolidation: skipped %s: %v", key, err)
				continue
			}
			data := make(map[string]string, len(thresholdFields))
			for j, field := range thresholdFields {
				data[field] = asString(cmds[i].Val()[j])
			}

			if data["created_at_state"] == "unknown" {
				// Skipped here, like an empty created_at below: an unknown
				// age cannot be scored against the threshold. How undated
				// records should decay or demote is pending an owner decision.
				continue
			}
			createdAtStr := data["created_at"]
			if createdAtStr == "" {
				continue
			}

			var createdAt time.Time
			if t, err := time.Parse(time.RFC3339, createdAtStr); err == nil {
				createdAt = t
			} else if unixSec, err := strconv.ParseInt(createdAtStr, 10, 64); err == nil {
				createdAt = time.Unix(unixSec, 0)
			} else {
				log.Printf("consolidation: invalid created_at %s: %v", key, err)
				continue
			}

			ageSeconds := activationAgeSeconds(asOf, createdAt)

			accessCount := activationAccessCount(data)

			namespace := data["namespace"]

			ai := activation(accessCount, ageSeconds, namespace)
			if ai < consolidationCfg.PromotionThreshold {
				// Dry-run: report the decision, touch nothing. Lets an
				// operator retune promotion_threshold against real activation
				// values before arming an irreversible-from-retrieval move.
				if !consolidationCfg.PromoteLive {
					log.Printf("consolidation: DRY-RUN would vault doc %s for tenant %s (A_i=%.4f, ns=%q, ac=%d)",
						docID, tenantID, ai, namespace, accessCount)
					continue
				}

				if err := ctx.Err(); err != nil {
					return res, sweepIncomplete(err)
				}
				selected := activationFields(data)
				moved, err := vaultSelectedDoc(ctx, rdb, tenantID, docID, 0, &selected)
				if err != nil {
					log.Printf("consolidation: promotion failed %s: %v", key, err)
					if ctx.Err() != nil {
						return res, sweepIncomplete(ctx.Err())
					}
					// Carry on, so one record that cannot be moved does not
					// hold back the rest. The pass will not report completion.
					pass.Failed++
					continue
				}
				if !moved {
					// Read, replaced or moved since it was scored.
					continue
				}
				log.Printf("consolidation: promoted doc %s for tenant %s (A_i=%.4f)", docID, tenantID, ai)
				res.promoted++
			}
		}

		if next == 0 {
			return res, finishSweep(ctx, rdb, tenantID, scope, pass)
		}
		pass.Cursor = next
		saveSweep(ctx, rdb, tenantID, scope, pass)
		// Yield between pages so the worker doesn't monopolise the pool.
		time.Sleep(50 * time.Millisecond)
	}
}

// runConsolidation sweeps every active tenant once.
//
// A panic here would kill the whole process — this runs on a bare goroutine
// with no http handler recover() above it — so the sweep is wrapped. Note the
// panic surface is identical in dry-run mode:
// PromoteLive gates only the destructive write, while the scan, hash parsing
// and activation math run either way.
func runConsolidation(ctx context.Context, rdb *redis.Client, db *sql.DB) {
	defer func() {
		if rec := recover(); rec != nil {
			log.Printf("consolidation: PANIC recovered in worker sweep: %v", rec)
		}
	}()

	rows, err := db.QueryContext(ctx, "SELECT id FROM tenants WHERE status = 'active'")
	if err != nil {
		log.Printf("consolidation: query tenants failed: %v", err)
		return
	}
	defer rows.Close()

	var tenants []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			continue
		}
		tenants = append(tenants, id)
	}
	if err := rows.Err(); err != nil {
		log.Printf("consolidation: tenant list incomplete: %v", err)
	}

	for _, tenantID := range tenantsAfterLast(ctx, rdb, tenants) {
		if err := ctx.Err(); err != nil {
			log.Printf("consolidation: stopped before tenant %s: %v", tenantID, err)
			return
		}
		if err := rdb.Set(ctx, consolidationLastTenantKey, tenantID, 0).Err(); err != nil {
			log.Printf("consolidation: save last tenant: %v", err)
		}
		// Per-tenant timeout prevents one stuck tenant from blocking the rest.
		// Ranked mode makes two passes over the corpus, so it gets longer.
		timeout := 30 * time.Second
		if consolidationCfg.DemoteFraction > 0 {
			timeout = 60 * time.Second
		}
		tCtx, cancel := context.WithTimeout(ctx, timeout)
		res, err := consolidateOne(tCtx, rdb, tenantID, sweepWorker)
		cancel()
		n := res.promoted
		if errors.Is(err, errSweepIncomplete) {
			log.Printf("consolidation: tenant %s promoted %d documents, work remains: %v", tenantID, n, err)
		} else if err != nil {
			log.Printf("consolidation: tenant %s error: %v", tenantID, err)
		} else if n > 0 {
			log.Printf("consolidation: tenant %s promoted %d documents", tenantID, n)
		}
	}
}

// consolidateOne runs one consolidation pass for a single tenant using the
// selector the configuration is set to.
//
// Both the worker and /vault/flush-working-memory go through here. The flush
// used to call consolidateTenant directly, which meant that with any
// DemoteFraction configured — the shipped setting — pressing "Flush working
// memory to vault" ran the absolute-threshold selector while the background
// worker ran the rank-cut one. The button therefore applied a different, and
// considerably more aggressive, policy than the one the operator had
// configured: it vaulted every document below promotion_threshold, a value
// which the rank-cut configuration never consults. The two paths now agree, and
// under an absolute configuration this is still the threshold selector.
func consolidateOne(ctx context.Context, rdb *redis.Client, tenantID string, scope sweepScope) (sweepResult, error) {
	if consolidationCfg.DemoteFraction > 0 {
		started := time.Now().UTC()
		n, err := consolidateTenantRanked(ctx, rdb, tenantID)
		return sweepResult{promoted: n, started: started}, err
	}
	return sweepThreshold(ctx, rdb, tenantID, scope)
}

// RunConsolidationWorker starts a goroutine that runs consolidateTenant
// for all tenants every interval. Stops when ctx is cancelled.
// Initial run is delayed 2 min so the broker reaches steady state first.
func RunConsolidationWorker(ctx context.Context, rdb *redis.Client, db *sql.DB, interval time.Duration) {
	if interval <= 0 {
		interval = time.Hour
	}

	go func() {
		// Delay initial run — let the HTTP server stabilise before hammering Redis.
		select {
		case <-time.After(2 * time.Minute):
		case <-ctx.Done():
			return
		}

		runConsolidation(ctx, rdb, db)

		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				log.Println("consolidation worker stopped")
				return
			case <-ticker.C:
				runConsolidation(ctx, rdb, db)
			}
		}
	}()
}

// errPromoteUndated reports an explicit promotion of a record whose creation
// time is unknown. It has no age, so it cannot be scored.
var errPromoteUndated = errors.New("memory has no known creation time; promotion not evaluated")

// promoteSingleDoc reads a doc, computes activation, promotes if below threshold,
// and returns (promoted, activation, err).
//
// The move is conditional on the fields the score was computed from. If the
// record is read or replaced in between, it is re-read and decided again, so
// a record that just became hot is never archived on its old score.
func promoteSingleDoc(ctx context.Context, rdb *redis.Client, tenantID, docID string) (bool, float64, error) {
	for attempt := 0; attempt < 3; attempt++ {
		moved, ai, decided, err := promoteSingleDocOnce(ctx, rdb, tenantID, docID)
		if err != nil || decided {
			return moved, ai, err
		}
	}
	return false, 0, fmt.Errorf("%w: activation changed during promotion", errMemoryConflict)
}

// promoteSingleDocOnce makes one scored decision. decided is false only when
// the conditional move found the record changed since it was read.
func promoteSingleDocOnce(ctx context.Context, rdb *redis.Client, tenantID, docID string) (moved bool, ai float64, decided bool, err error) {
	data, tier, err := readMemoryFields(ctx, rdb, tenantID, docID)
	if err != nil {
		return false, 0, true, err
	}
	if tier != "active" {
		return false, 0, true, fmt.Errorf("active document not found")
	}

	if data["created_at_state"] == "unknown" {
		return false, 0, true, errPromoteUndated
	}
	createdAtStr := data["created_at"]
	if createdAtStr == "" {
		return false, 0, true, fmt.Errorf("missing created_at")
	}

	var createdAt time.Time
	if t, err := time.Parse(time.RFC3339, createdAtStr); err == nil {
		createdAt = t
	} else if unixSec, err := strconv.ParseInt(createdAtStr, 10, 64); err == nil {
		createdAt = time.Unix(unixSec, 0)
	} else {
		return false, 0, true, fmt.Errorf("invalid created_at: %s", createdAtStr)
	}

	ageSeconds := activationAgeSeconds(time.Now(), createdAt)

	accessCount := activationAccessCount(data)

	namespace := data["namespace"]
	ai = activation(accessCount, ageSeconds, namespace)

	// Deliberately NOT gated on PromoteLive: this is the single-document
	// /promote endpoint, an explicit operator action on a named doc. The
	// dry-run flag governs the unattended sweep, which acts on the whole
	// corpus without anyone asking.
	if ai < consolidationCfg.PromotionThreshold {
		selected := activationFields(data)
		moved, err := vaultSelectedDoc(ctx, rdb, tenantID, docID, 0, &selected)
		if err != nil {
			return false, ai, true, err
		}
		return moved, ai, moved, nil
	}

	return false, ai, true, nil
}

// handlePromote POST /promote body: {doc_id, tenant_id}
// Manually triggers promotion of a single document.
func (s *Server) handlePromote(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)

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

	var req struct {
		DocID    string `json:"doc_id"`
		TenantID string `json:"tenant_id"`
	}
	if !decodeJSONBody(w, r, &req, 0) {
		return
	}
	if req.DocID == "" {
		jsonError(w, "doc_id is required", http.StatusBadRequest)
		return
	}
	// doc_id was the one identifier reaching a Redis key without the charset
	// and length check every other id field gets.
	if !validID.MatchString(req.DocID) {
		jsonError(w, "invalid doc_id", http.StatusBadRequest)
		return
	}
	if req.TenantID == "" {
		jsonError(w, "tenant_id is required", http.StatusBadRequest)
		return
	}
	if tenantID != req.TenantID {
		jsonError(w, "tenant mismatch", http.StatusForbidden)
		return
	}

	promoted, activationScore, err := promoteSingleDoc(ctx, s.rdb, tenantID, req.DocID)
	if err != nil {
		// The record may be missing, forgotten or archived, including by another
		// writer after this request read it. That is not a server failure.
		if writePromoteInactive(ctx, w, s.rdb, tenantID, req.DocID) {
			return
		}
		// Still active, but it changed on every attempt. Nothing moved.
		if errors.Is(err, errMemoryConflict) {
			jsonError(w, "memory changed during promotion; retry the request", http.StatusConflict)
			return
		}
		if errors.Is(err, errPromoteUndated) {
			jsonError(w, err.Error(), http.StatusConflict)
			return
		}
		log.Printf("promote error tenant=%s doc=%s: %v", tenantID, req.DocID, err)
		jsonError(w, "promotion failed", http.StatusInternalServerError)
		return
	}

	// A never-accessed record scores -Inf. Keep the completed move visible
	// in the JSON receipt without changing the score used for comparison.
	var reported any = activationScore
	if math.IsInf(activationScore, 0) || math.IsNaN(activationScore) {
		reported = nil
	}
	respondJSON(w, map[string]interface{}{
		"promoted":   promoted,
		"activation": reported,
	})
}

// activationAgeSeconds covers the full archive date range. time.Duration
// saturates at about 292 years. Subtract the integral and fractional parts
// separately so nearby times retain sub-second differences.
func activationAgeSeconds(asOf, created time.Time) float64 {
	seconds := float64(asOf.Unix()) - float64(created.Unix())
	fraction := float64(asOf.Nanosecond()-created.Nanosecond()) / 1e9
	return max(0, seconds+fraction)
}

// writePromoteInactive answers a failed promotion from the same tier-aware
// read as memory get. A missing or forgotten ID is 404. An archived ID is an
// idempotent retry: nothing moved and no score applies. It returns false, so
// the caller reports the original failure, while the record is still active
// or the read itself fails.
func writePromoteInactive(ctx context.Context, w http.ResponseWriter, rdb *redis.Client, tenantID, docID string) bool {
	_, tier, err := readMemoryFields(ctx, rdb, tenantID, docID)
	switch {
	case errors.Is(err, errMemoryNotFound), errors.Is(err, errMemoryForgotten):
		jsonError(w, "memory not found", http.StatusNotFound)
	case err == nil && tier == "archived":
		respondJSON(w, map[string]any{"promoted": false, "reason": "already_vaulted", "activation": nil})
	default:
		return false
	}
	return true
}
