package main

import (
	"archive/zip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// ---------------------------------------------------------------------------
// POST /vault/flush-working-memory
// Auth: machine API key or admin basic auth.
// Body: {"tenant_id": "..."}
// Immediately runs one consolidation pass for a single tenant, using the
// configured selector (see consolidateOne).
// ---------------------------------------------------------------------------

// seenIDs is a bounded-memory membership set for a single SCAN pass.
//
// SCAN's contract is that every element present for the whole iteration is
// returned at least once — it explicitly does NOT promise exactly once, because
// rehashing can hand the same key back on two successive cursors. Both the
// export and the stats handler stream a page at a time precisely so the
// keyspace is never materialised, so a "collect into a map first" fix is not
// available: the set has to be populated as the scan proceeds, and it therefore
// has to be small per entry.
//
// A map[string]struct{} over docIDs would hold the full ID text for up to 2M
// vectors — ~100+ MB of string headers and backing arrays, right at the
// LimitRSS=1G ceiling the handlers are written around. A 128-bit FNV-1a digest
// per ID is a fixed 16 bytes plus map overhead, ~20x smaller, and collisions
// only matter between two IDs that both appear in the same single pass of one
// tenant's keys. A collision there would drop one duplicate entry from an
// export (or miss its contribution to a size estimate) — it cannot leak,
// cross tenants, or corrupt stored data, which is the trade this set takes for
// staying inside the memory budget.
type seenIDs map[[16]byte]struct{}

// add records id and reports whether it had not been seen in this pass.
func (s seenIDs) add(id string) bool {
	var h [16]byte
	fnv128a := fnv.New128a()
	_, _ = fnv128a.Write([]byte(id))
	copy(h[:], fnv128a.Sum(nil))
	if _, dup := s[h]; dup {
		return false
	}
	s[h] = struct{}{}
	return true
}

// resolveVaultCaller resolves the two auth paths shared by the vault and
// agents handlers — machine API key (header or Bearer) and admin basic auth —
// and returns the audit actor to record for the request. When the caller may
// not proceed, the response has already been written and ok is false.
//
// The API-key path exists because the MCP tool surface calls these handlers
// directly: invokeMCPTool sets the API-key and tenant headers (mcp.go).
//
// Scope: validateAPIKey is handed the requested tenant_id and validates the key
// against it, so a key for another tenant cannot authorise this one.
func (s *Server) resolveVaultCaller(w http.ResponseWriter, r *http.Request, tenantID string) (string, bool) {
	if key := s.requestAPIKey(r); key != "" {
		if _, err := validateAPIKey(r.Context(), s.rdb, s.db, tenantID, key); err != nil {
			if writeAuthThrottled(w, err) {
				return "", false
			}
			jsonError(w, "unauthorized", http.StatusUnauthorized)
			return "", false
		}
		setCORSHeaders(w)
		return "apikey:" + tenantID, true
	}
	if !s.checkAdminAuth(r) {
		w.Header().Set("WWW-Authenticate", `Basic realm="heurchain-admin"`)
		jsonError(w, "unauthorized", http.StatusUnauthorized)
		return "", false
	}
	setCORSHeaders(w)
	return "admin", true
}

// adminAuditDetail names the admin path in the audit row, so a basic-auth
// action is distinguishable from an API-key one.
func adminAuditDetail(actor string) string {
	if actor == "admin" {
		return "admin basic auth"
	}
	return ""
}

func (s *Server) handleVaultFlush(w http.ResponseWriter, r *http.Request) {
	if handleCORSPreflight(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		jsonError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Parse body first so we have tenant_id available for the ownership check
	// regardless of which auth path we take.
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	var req struct {
		TenantID string `json:"tenant_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, "invalid json body", http.StatusBadRequest)
		return
	}
	if req.TenantID == "" || !validID.MatchString(req.TenantID) {
		jsonError(w, "missing or invalid tenant_id", http.StatusBadRequest)
		return
	}

	actor, ok := s.resolveVaultCaller(w, r, req.TenantID)
	if !ok {
		return
	}
	// Destructive and irreversible for the working set — audit the attempt on
	// every auth path, so the trail does not depend on how the caller got in.
	s.auditAction(r, req.TenantID, actor, "vault.flush_working_memory", "", true, adminAuditDetail(actor))

	ctx := r.Context()
	sweepCtx := ctx
	if consolidationCfg.DemoteFraction <= 0 {
		// Stop before the server's write timeout (or the MCP call budget) drops
		// the reply, so the caller is told the flush is unfinished. A retry
		// continues it. The ranked selector cannot continue, so it is not cut.
		// A move waiting for the tenant's write lock does not see this limit,
		// and saving progress may add up to 2 seconds when Redis stalls.
		budget := 25 * time.Second
		if s.config != nil && s.config.Server.Timeout > 0 {
			if limit := time.Duration(s.config.Server.Timeout) * time.Second * 4 / 5; limit < budget {
				budget = limit
			}
		}
		var cancel context.CancelFunc
		sweepCtx, cancel = context.WithTimeout(ctx, budget)
		defer cancel()
	}
	promoted := 0
	var res sweepResult
	var err error
	for {
		res, err = consolidateOne(sweepCtx, s.rdb, req.TenantID, sweepFlush)
		promoted += res.promoted
		if err != nil || time.Since(res.started) < flushMaxPassAge {
			break
		}
		// That finished a pass an old flush left behind. Run one of our own.
	}
	if errors.Is(err, errSweepIncomplete) {
		// Never 200: part of the working set may not have been evaluated yet.
		log.Printf("vault flush incomplete tenant=%s promoted=%d: %v", req.TenantID, promoted, err)
		reply := map[string]interface{}{
			"error":      fmt.Sprintf("flush incomplete, %d archived by this request; retry the flush: %v", promoted, err),
			"flushed":    false,
			"incomplete": true,
			"promoted":   promoted,
		}
		if !res.started.IsZero() {
			reply["pass_started_at"] = res.started
		}
		writeJSONStatus(w, http.StatusServiceUnavailable, reply)
		return
	}
	if err == nil && ctx.Err() != nil {
		// A ranked pass ends early when its context ends and reports the partial count
		// with a nil error, because the background worker treats a per-tenant
		// timeout as an ordinary partial sweep. A request caller has no such
		// licence: answering 200 {"flushed": true} for a pass the deadline cut
		// short tells the caller the working set was flushed when part of it is
		// still in active memory.
		err = fmt.Errorf("flush aborted before completion: %w", ctx.Err())
	}
	if err != nil {
		log.Printf("vault flush error tenant=%s: %v", req.TenantID, err)
		status := http.StatusInternalServerError
		if errors.Is(err, errRankSweepSkipped) {
			status = http.StatusServiceUnavailable // transient; retry the flush
		}
		jsonError(w, "flush failed: "+err.Error(), status)
		return
	}

	// Record usage event so the audit trail reflects the manual flush.
	if _, dbErr := s.db.ExecContext(ctx,
		`INSERT INTO usage_events (tenant_id, event_type, vectors_stored) VALUES (?, 'flush', 0)`,
		req.TenantID); dbErr != nil {
		log.Printf("usage_events write failed tenant=%s: %v", req.TenantID, dbErr)
	}

	respondJSON(w, map[string]interface{}{
		"flushed":         true,
		"promoted":        promoted,
		"pass_started_at": res.started,
	})
}

// ---------------------------------------------------------------------------
// GET /vault/export?tenant_id=...
// Auth: machine API key or admin basic auth.
// Streams a zip archive; one Markdown file per stored vector.
// Embeddings are excluded — only human-readable fields are exported.
// ---------------------------------------------------------------------------

func (s *Server) handleVaultExport(w http.ResponseWriter, r *http.Request) {
	if handleCORSPreflight(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		jsonError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	tenantID := r.URL.Query().Get("tenant_id")
	if tenantID == "" || !validID.MatchString(tenantID) {
		jsonError(w, "missing or invalid tenant_id", http.StatusBadRequest)
		return
	}

	// A full-corpus export is the highest-value response this API emits, and the
	// second link in the tenant-takeover chain. Audit before streaming: once the
	// ZIP starts the status code is committed and a late failure can no longer
	// be reported.
	actor, ok := s.resolveVaultCaller(w, r, tenantID)
	if !ok {
		return
	}
	s.auditAction(r, tenantID, actor, "vault.export", "", true, adminAuditDetail(actor))

	// net/http applies its absolute WriteTimeout to the entire response. A
	// progressing export can exceed the ordinary API budget. Bound both
	// socket writes and Redis work to the export window after authorization.
	deadline := time.Now().Add(s.config.vaultExportWindow())
	controller := http.NewResponseController(w)
	deadlineErr := controller.SetWriteDeadline(deadline)
	if deadlineErr != nil && !errors.Is(deadlineErr, http.ErrNotSupported) {
		jsonError(w, "could not start vault export", http.StatusInternalServerError)
		return
	}
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()

	manifest, err := newVaultManifest()
	if err != nil {
		log.Printf("vault export scratch error tenant=%s: %v", tenantID, err)
		jsonError(w, "could not start vault export", http.StatusInternalServerError)
		return
	}
	defer manifest.discard()

	filename := fmt.Sprintf("%s-vault-%d.zip", tenantID, time.Now().Unix())
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.Header().Set("Cache-Control", "private, no-store")

	// Send the headers before the first Redis scan so a sparse keyspace
	// cannot consume the reverse proxy's response-header timeout.
	if deadlineErr == nil {
		w.WriteHeader(http.StatusOK)
		if err := controller.Flush(); err != nil {
			panic(http.ErrAbortHandler)
		}
	}
	if err := s.streamVaultZIP(ctx, w, tenantID, manifest); err != nil {
		if !errors.Is(err, errMCPVaultExportLimit) {
			log.Printf("vault export interrupted: request=%q error=%v", w.Header().Get("X-Request-ID"), err)
		}
		// A response that already started cannot change status. Abort its
		// HTTP stream so clients also see a transport error.
		panic(http.ErrAbortHandler)
	}
}

// Compose supplies the writable parent on its data volume. On Unix, unlink
// the scratch entry immediately so an abrupt stop cannot strand its contents.
func createVaultScratch(pattern string) (*os.File, error) {
	dir, err := os.MkdirTemp(os.Getenv("HEURCHAIN_VAULT_SCRATCH_DIR"), "heurchain-vault-*")
	if err != nil {
		return nil, err
	}
	file, err := os.CreateTemp(dir, pattern)
	if err != nil {
		removeVaultScratchPath(dir)
		return nil, err
	}
	if runtime.GOOS != "windows" {
		if err := os.Remove(file.Name()); err != nil {
			_ = file.Close()
			removeVaultScratchPath(file.Name())
			removeVaultScratchPath(dir)
			return nil, fmt.Errorf("unlink vault scratch: %w", err)
		}
		removeVaultScratchPath(dir)
	}
	return file, nil
}

func removeVaultScratchPath(path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("vault scratch removal failed path=%q: %v", path, err)
	}
}

func discardVaultScratch(file *os.File) {
	if err := file.Close(); err != nil {
		log.Printf("vault scratch close failed: %v", err)
	}
	// Unix removes the directory during creation. Avoid revisiting its name
	// after use, since another process could have created a new directory there.
	if runtime.GOOS == "windows" {
		removeVaultScratchPath(file.Name())
		removeVaultScratchPath(filepath.Dir(file.Name()))
	}
}

func (s *Server) streamVaultZIP(ctx context.Context, out io.Writer, tenantID string, manifest *vaultManifest) error {
	archive := zip.NewWriter(out)

	seen := seenIDs{}
	names := vaultEntryNames{}
	vaultPrefix, activePrefix := memoryVaultKey(tenantID, ""), vecKey(tenantID, "")

	// Three listing passes: archived, active, archived again.
	//
	// A record lives under exactly one of the two prefixes and a sweep moves it
	// from active to archived. With two passes, a record demoted after the
	// archived keys were listed and before the active scan reached it was under
	// neither listing, and the export left it out of a ZIP that still closed
	// cleanly with HTTP 200 (an export audit found this). Listing the archived
	// keys once more afterwards picks those records up; seen keeps a record
	// that was already written from being written twice.
	//
	// The tenant write lock would give a true snapshot, but the export runs at
	// the pace of the client's download, and holding that lock for it would
	// stall every store, forget and sweep for the tenant behind a slow reader.
	// What remains uncovered is a record that moves in both directions during
	// one export; manifest.json says so (vaultExportConsistency).
	for _, prefix := range []string{vaultPrefix, activePrefix, vaultPrefix} {
		var cursor uint64
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			keys, next, err := s.rdb.Scan(ctx, cursor, prefix+"*", 200).Result()
			if err != nil {
				return err
			}
			for _, key := range keys {
				if err := ctx.Err(); err != nil {
					return err
				}
				id := strings.TrimPrefix(key, prefix)
				if !seen.add(id) {
					continue
				}
				data, status, err := s.exportFields(ctx, tenantID, id)
				if err != nil {
					return err
				}
				if data == nil {
					continue
				}
				entry, err := writeVaultEntry(archive, tenantID, id, names.nameFor(id), status, data)
				if err != nil {
					return err
				}
				if err := manifest.add(entry); err != nil {
					return err
				}
			}
			if next == 0 {
				break
			}
			cursor = next
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// The manifest is the last entry, written only after a complete scan, and
	// closing writes the central directory. An interrupted export therefore
	// has neither, and cannot be mistaken for a finished one.
	if err := manifest.writeTo(archive, tenantID); err != nil {
		return err
	}
	return archive.Close()
}

// vaultExportFieldNames are the hash fields the export reads for every record,
// in the order vaultExportFields returns them.
var vaultExportFieldNames = []string{
	"metadata", "text", "agent_id", "created_at", "tags",
	"namespace", "revision", "record_kind", "updated_at", "embedding_model",
	"created_at_state",
}

// Atomically resolve the current location of each observed ID. A promotion
// between SCAN and this read must not lose the record. Fetch only Markdown
// fields, and check the tombstone in the same snapshot.
//
// The reply is the tier the record was read from, then one entry per field
// above, then the embedding -- but only for a record whose text field is
// empty. The embedding is ~10 KB per record and every record with text is
// re-embedded from that text on import, so it is transferred only where it is
// the sole thing a restore could rebuild the record from. Absent values are
// sent as empty strings: a Lua table stops at its first nil, so a missing
// field must not be left as one.
var vaultExportFields = redis.NewScript(`
if redis.call('EXISTS', KEYS[3]) == 1 then return {} end
local key, status = KEYS[1], 'archived'
if redis.call('EXISTS', key) == 0 then key = KEYS[2]; status = 'active' end
if redis.call('EXISTS', key) == 0 then return {} end
local values = redis.call('HMGET', key, unpack(ARGV))
local out = {status}
for i = 1, #ARGV do out[i + 1] = values[i] or '' end
local embedding = ''
if out[3] == '' then embedding = redis.call('HGET', key, 'embedding') or '' end
out[#ARGV + 2] = embedding
return out`)

func (s *Server) exportFields(ctx context.Context, tenantID, id string) (map[string]string, string, error) {
	keys := []string{memoryVaultKey(tenantID, id), vecKey(tenantID, id), memoryTombstoneKey(tenantID, id)}
	args := make([]interface{}, len(vaultExportFieldNames))
	for i, field := range vaultExportFieldNames {
		args[i] = field
	}
	values, err := vaultExportFields.Run(ctx, s.rdb, keys, args...).Slice()
	if err != nil || len(values) == 0 {
		return nil, "", err
	}
	if len(values) != len(vaultExportFieldNames)+2 {
		return nil, "", fmt.Errorf("export read returned %d values for %s", len(values), id)
	}
	status, _ := values[0].(string)
	data := make(map[string]string, len(values))
	for i, field := range vaultExportFieldNames {
		if value, ok := values[i+1].(string); ok && value != "" {
			data[field] = value
		}
	}
	if value, ok := values[len(values)-1].(string); ok && value != "" {
		data["embedding"] = value
	}
	return data, status, nil
}

// writeVaultEntry writes one record's Markdown file under name and returns its
// manifest row.
func writeVaultEntry(zw *zip.Writer, tenantID, id, name, status string, data map[string]string) (vaultManifestEntry, error) {
	// Parse metadata so we can pretty-print it and extract the text field.
	// Numbers are kept as written: decoding into float64 rounded any integer
	// above 2^53, so 9007199254740993 left the broker as 9007199254740992.
	metaMap, _ := decodeMetadataObject(data["metadata"])

	// Resolve the body text from whichever field the writer used. Reading
	// only metadata.text here is what shipped every natively-stored memory
	// as an empty Markdown body.
	textContent := vaultRecordText(data, metaMap)

	agentID := data["agent_id"]
	if agentID == "" {
		agentID = "unspecified"
	}

	prettyMeta, err := json.MarshalIndent(metaMap, "", "  ")
	if err != nil {
		prettyMeta = []byte("{}")
	}

	createdAt := exportedCreatedAt(data["created_at"])
	if createdAt == "" && data["created_at"] != "" {
		log.Printf("vault export tenant=%s id=%s: stored created_at %.40q is not a usable time; exported as unknown",
			tenantID, id, data["created_at"])
	}
	createdAtState := data["created_at_state"]
	if createdAtState == "" && createdAt == "" {
		// Legacy records written before created_at existed have no stored
		// time. Export them explicitly unknown so the same broker can restore
		// its own backup instead of rejecting an ambiguous empty timestamp.
		createdAtState = "unknown"
	}
	doc := vaultMarkdownDoc{
		ID:             id,
		Tenant:         tenantID,
		AgentID:        agentID,
		CreatedAt:      createdAt,
		CreatedAtState: createdAtState,
		UpdatedAt:      data["updated_at"],
		Namespace:      data["namespace"],
		Revision:       data["revision"],
		RecordKind:     data["record_kind"],
		Tags:           parseTags(data["tags"]),
		Text:           textContent,
		MetaJSON:       prettyMeta,
	}
	if textContent == "" {
		// Re-encode rather than paste the stored field: it goes into the
		// frontmatter as a YAML flow sequence, so it must be a flat number
		// array and nothing else.
		var embedding []float32
		if json.Unmarshal([]byte(data["embedding"]), &embedding) == nil && validateGeneratedEmbedding(embedding) == nil {
			if raw, err := json.Marshal(embedding); err == nil {
				doc.Embedding = string(raw)
				doc.EmbeddingModel = data["embedding_model"]
			}
		}
	}
	mdContent := doc.render()

	revision, _ := strconv.ParseInt(data["revision"], 10, 64)
	if revision < 1 {
		revision = 1 // records written before revisions existed, as /memory/get reports them
	}
	entry := vaultManifestEntry{
		ID:             id,
		File:           name,
		Status:         status,
		Revision:       revision,
		UpdatedAt:      data["updated_at"],
		CreatedAtState: createdAtState,
		TextBytes:      len(textContent),
		TextSHA256:     sha256Hex(textContent),
		FileSHA256:     sha256Hex(mdContent),
	}

	fw, err := zw.Create(name)
	if err != nil {
		return entry, err
	}
	_, err = io.WriteString(fw, mdContent)
	return entry, err
}

// vaultRecordText resolves the body text of a stored record, which lives in one
// of two places depending on which path wrote it:
//
//   - storeVec (the /store path, i.e. every natively-stored memory) writes it to
//     the top-level Redis hash field "text".
//   - handleVaultImport historically wrote it only into metadata.text.
//
// A reader that checks just one convention silently yields an empty body for
// every record written by the other. /vault/export checked only metadata.text
// and so exported an empty Markdown body for the entire natively-stored corpus.
// Both readers now resolve through this function so they cannot drift again.
//
// Only a string in metadata.text can be a legacy body or a stale copy.
// Preserve other values as caller metadata even when the record has text.
func vaultRecordText(data map[string]string, metaMap map[string]interface{}) string {
	legacy := takeVaultMetadataText(metaMap)
	if t := data["text"]; t != "" {
		return t
	}
	return legacy
}

func takeVaultMetadataText(metaMap map[string]interface{}) string {
	t, ok := metaMap["text"].(string)
	if ok {
		delete(metaMap, "text")
	}
	return t
}

// ---------------------------------------------------------------------------
// GET /vault/stats?tenant_id=...
// Returns counts + sizes for the tenant's vault contents.
// Used by the dashboard to render "Sources" panel statistics.
// ---------------------------------------------------------------------------

// vaultStatsTotals is the running accumulator for one /vault/stats request.
type vaultStatsTotals struct {
	vectors    int64
	bytes      int64
	tokenChars int64
}

// vaultStatsScript folds one SCAN page into per-key totals inside Redis.
//
// The previous version read HKEYS in one pipeline and then the field lengths
// in a second. Between those two round trips a hash could be demoted, deleted
// or forgotten, so a key could be counted with a subset of its fields (or a
// vanished key could contribute zero bytes but still be counted). Redis runs a
// whole script atomically, so HKEYS and every HSTRLEN for a key see the same
// snapshot and a record is either counted in full or not at all.
//
// HSTRLEN returns the value's byte length, so the multi-kilobyte embedding
// blob is never transferred — the handler only needs sum(len(field)+len(value))
// and the byte counts of the human-readable fields.
//
// KEYS are the hash keys. For KEYS[i], ARGV holds its tombstone key and (for
// the vec pass) its vault key; an empty vault key means the vault pass. Each
// key contributes five values: {exists, bytes, human_chars, tombstoned,
// vault_exists}. Missing, empty and non-hash (WRONGTYPE) keys report exists=0;
// they are skipped rather than failing the page.
var vaultStatsScript = redis.NewScript(`
local out = {}
for i = 1, #KEYS do
  local key = KEYS[i]
  local tombKey = ARGV[(i - 1) * 2 + 1]
  local vaultKey = ARGV[(i - 1) * 2 + 2]
  local tomb, vault = 0, 0
  if tombKey ~= '' and redis.call('EXISTS', tombKey) == 1 then tomb = 1 end
  if vaultKey ~= '' and redis.call('EXISTS', vaultKey) == 1 then vault = 1 end

  local exists, bytes, chars = 0, 0, 0
  if tomb == 0 and vault == 0 then
    local kind = redis.pcall('TYPE', key)
    if type(kind) == 'table' and kind['ok'] == 'hash' then
      local fields = redis.pcall('HKEYS', key)
      if type(fields) == 'table' and fields['err'] == nil and #fields > 0 then
        exists = 1
        for j = 1, #fields do
          local field = fields[j]
          local n = redis.pcall('HSTRLEN', key, field)
          if type(n) ~= 'number' then
            exists, bytes, chars = 0, 0, 0
            break
          end
          bytes = bytes + #field + n
          if field == 'metadata' or field == 'text' or field == 'cue' then
            chars = chars + n
          end
        end
      end
    end
  end

  out[#out+1] = exists
  out[#out+1] = bytes
  out[#out+1] = chars
  out[#out+1] = tomb
  out[#out+1] = vault
end
return out
`)

// accumulateVaultStatsPage folds one SCAN page into totals with one atomic
// script round trip.
//
// vaultPrefix is empty for the authoritative vault pass and set for the vec
// pass, where it mirrors the export's "prefer vault" dedup. Callers share one
// seenIDs across both passes; it absorbs SCAN's at-least-once delivery.
func (s *Server) accumulateVaultStatsPage(ctx context.Context, tenantID, prefix string, keys []string, seen seenIDs, vaultPrefix string, totals *vaultStatsTotals) error {
	if len(keys) == 0 {
		return nil
	}

	args := make([]interface{}, 0, len(keys)*2)
	for _, key := range keys {
		id := key[len(prefix):]
		args = append(args, memoryTombstoneKey(tenantID, id))
		if vaultPrefix != "" {
			args = append(args, vaultPrefix+id)
		} else {
			args = append(args, "")
		}
	}
	values, err := vaultStatsScript.Run(ctx, s.rdb, keys, args...).Int64Slice()
	if err != nil {
		return fmt.Errorf("script: %w", err)
	}
	if len(values) != len(keys)*5 {
		return fmt.Errorf("script returned %d values for %d keys", len(values), len(keys))
	}

	for i, key := range keys {
		id := key[len(prefix):]
		base := i * 5
		// Pass 2 checks the vault copy before touching seen, matching the old
		// order: a promoted doc is skipped without being recorded as seen.
		if vaultPrefix != "" && values[base+4] == 1 {
			continue // already counted in pass 1
		}
		if !seen.add(id) {
			continue // SCAN repeated this key within the pass
		}
		if values[base+3] == 1 {
			continue // lifecycle tombstone: residue is not counted
		}
		if values[base] != 1 {
			continue // missing, empty or non-hash key
		}
		totals.vectors++
		totals.bytes += values[base+1]
		totals.tokenChars += values[base+2]
	}
	return nil
}

func (s *Server) handleVaultStats(w http.ResponseWriter, r *http.Request) {
	if handleCORSPreflight(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		jsonError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	tenantID := r.URL.Query().Get("tenant_id")
	if tenantID == "" || !validID.MatchString(tenantID) {
		jsonError(w, "missing or invalid tenant_id", http.StatusBadRequest)
		return
	}

	// Same three auth paths as export and flush, including the machine API-key
	// path the MCP tool surface uses.
	if _, ok := s.resolveVaultCaller(w, r, tenantID); !ok {
		return
	}

	ctx := r.Context()

	// SCAN both vault and vec keys, accumulating counts and sizes as we go.
	// NEVER materialise the keyspace in memory — at the 2M-vector ceiling a
	// docID map alone OOMs under LimitRSS=1G. Promotion deletes the vec key, so
	// a docID lives in exactly one location in steady state; the vec pass skips
	// any docID whose vault hash exists (O(1) EXISTS) to mirror the export's
	// "prefer vault" dedup. The per-pass seenIDs set is not a keyspace map: it
	// holds one fixed 16-byte digest per key actually returned, and exists only
	// to absorb SCAN's at-least-once delivery (see its doc comment).
	vaultPrefix := fmt.Sprintf("tenant:%s:vault:", tenantID)
	vecPrefix := fmt.Sprintf("tenant:%s:vec:", tenantID)

	var totals vaultStatsTotals

	// Pass 1: vault keys (authoritative). seen absorbs SCAN's documented
	// at-least-once delivery, which would otherwise count one vector twice and
	// over-report both the item count and the size totals.
	seen := seenIDs{}
	var cursor uint64
	for {
		keys, next, err := s.rdb.Scan(ctx, cursor, vaultPrefix+"*", 200).Result()
		if err != nil {
			log.Printf("vault stats scan vault error tenant=%s: %v", tenantID, err)
			jsonError(w, "failed to compute stats", http.StatusInternalServerError)
			return
		}
		if err := s.accumulateVaultStatsPage(ctx, tenantID, vaultPrefix, keys, seen, "", &totals); err != nil {
			log.Printf("vault stats accumulate vault error tenant=%s: %v", tenantID, err)
			jsonError(w, "failed to compute stats", http.StatusInternalServerError)
			return
		}
		if next == 0 {
			break
		}
		cursor = next
	}

	// Pass 2: hot working-memory keys not yet promoted.
	cursor = 0
	for {
		keys, next, err := s.rdb.Scan(ctx, cursor, vecPrefix+"*", 200).Result()
		if err != nil {
			log.Printf("vault stats scan vec error tenant=%s: %v", tenantID, err)
			jsonError(w, "failed to compute stats", http.StatusInternalServerError)
			return
		}
		if err := s.accumulateVaultStatsPage(ctx, tenantID, vecPrefix, keys, seen, vaultPrefix, &totals); err != nil {
			log.Printf("vault stats accumulate vec error tenant=%s: %v", tenantID, err)
			jsonError(w, "failed to compute stats", http.StatusInternalServerError)
			return
		}
		if next == 0 {
			break
		}
		cursor = next
	}

	tokensEstimate := totals.tokenChars / 4
	mb := float64(totals.bytes) / (1024.0 * 1024.0)

	respondJSON(w, map[string]interface{}{
		"vectors_total":         totals.vectors,
		"bytes_total":           totals.bytes,
		"size_mb":               fmt.Sprintf("%.3f", mb),
		"tokens_estimate":       tokensEstimate,
		"consolidation_metrics": consolidationMetricsSnapshot(),
		"semantic_index": map[string]interface{}{
			"indexed":   semanticIndexMetrics.indexed.Load(),
			"failed":    semanticIndexMetrics.failed.Load(),
			"discarded": semanticIndexMetrics.discarded.Load(),
		},
	})
}

// ---------------------------------------------------------------------------
// POST /admin/vault/import?tenant_id=... (moved under /admin/ for edge auth)
// Auth: admin basic auth.
// Body: a zip archive in the exact format produced by handleVaultExport, i.e.
// one Markdown file per record with YAML frontmatter (id, tenant, agent_id,
// created_at, tags) + body text + a ```json metadata block.
//
// Embeddings are NOT present in the export format, so each record's body text
// is re-embedded server-side and the record is restored into active working
// memory via the same storeVec / semantic-index / updateBM25Index paths the
// /store handler uses — leaving the imported memory fully queryable. Duplicate
// ids (already present in this tenant's vec set) are skipped.
//
// The archive is streamed to a temp file and entries are read one at a time so
// a large import never materialises the full archive in memory.
// ---------------------------------------------------------------------------

const maxVaultImportBytes = 1 << 30 // 1 GiB cap on the uploaded archive

// maxVaultEntryBytes caps the *uncompressed* size of a single archive entry.
// maxVaultImportBytes bounds the compressed upload only, so a small archive can
// still expand to an enormous amount of Markdown when read entry by entry (a zip
// bomb). The central directory's declared size is attacker-controlled, but it is
// checked rather than trusted, and that check holds: archive/zip will not
// decompress past the declared size, so an understated header fails the read
// instead of walking an oversize entry through. The per-entry read is bounded as
// well, as defence that does not rest on that reader behaviour — see
// parseVaultMarkdown for why it is kept but not relied on.
const maxVaultEntryBytes = 64 << 20 // 64 MiB per entry

var errVaultRehydrateConflict = errors.New("active document differs from vaulted document")
var errVaultDocumentNotFound = errors.New("vault document not found")

// isBodyTooLarge reports whether a read from a MaxBytesReader-capped body failed
// because the upload exceeded the limit. Such a request was well-formed but too
// large, so it maps to 413 rather than the generic 400 for a bad body.
func isBodyTooLarge(err error) bool {
	var maxErr *http.MaxBytesError
	return errors.As(err, &maxErr)
}

// restoreActiveFromVault claims the active Redis record only when it is
// absent or already carries the vaulted version. The check and HSET/SADD are
// one Redis operation, so a concurrent store cannot slip between a Go-side
// read and the restore write and be overwritten by an older vault copy.
func restoreActiveFromVault(ctx context.Context, rdb *redis.Client, tenantID, docID string, data map[string]string) error {
	revision := data["revision"]
	if revision == "" {
		revision = "1"
	}
	args := []interface{}{data["created_at"], docID, revision, time.Now().UnixMilli(), semanticMember(tenantID, docID)}
	for field, value := range data {
		args = append(args, field, value)
	}
	const script = `
if redis.call('EXISTS', KEYS[3]) == 1 then return -2 end
local exists = redis.call('EXISTS', KEYS[1])
local current = redis.call('HGET', KEYS[1], 'created_at')
if exists == 1 and (current or '') ~= ARGV[1] then return -1 end
if exists == 1 and (redis.call('HGET', KEYS[1], 'revision') or '1') ~= ARGV[3] then return -1 end
local fields = {}
for i = 6, #ARGV do fields[i - 5] = ARGV[i] end
if exists == 1 and ARGV[1] == '' then
  -- Missing dates and default revisions cannot identify a retry. Compare
  -- the source fields before completing an interrupted undated restore.
  local source = {}
  for i = 6, #ARGV, 2 do source[ARGV[i]] = ARGV[i+1] end
  for _, field in ipairs({'index_revision','text','metadata','embedding','embedding_model','agent_id','tags','namespace','record_kind'}) do
    if (redis.call('HGET', KEYS[1], field) or '') ~= (source[field] or '') then return -1 end
  end
  -- Keep access counts and projection progress made since the first try.
  redis.call('HSET', KEYS[1], 'created_at', '', 'created_at_state', 'unknown')
elseif #fields > 0 then
  redis.call('HSET', KEYS[1], unpack(fields))
end
redis.call('SADD', KEYS[2], ARGV[2])
redis.call('ZADD', KEYS[4], ARGV[4], ARGV[5])
return 1`
	result, err := redis.NewScript(script).Run(ctx, rdb, []string{
		vecKey(tenantID, docID),
		vecSetKey(tenantID),
		memoryTombstoneKey(tenantID, docID),
		semanticPendingKey,
	}, args...).Int()
	if err != nil {
		return fmt.Errorf("restore active redis record: %w", err)
	}
	if result == -1 {
		return errVaultRehydrateConflict
	}
	if result == -2 {
		return errMemoryForgotten
	}
	return nil
}

// rehydrateVaultDoc restores one vaulted document to the active working set.
// It uses the preserved embedding, avoiding a slow and lossy export/import
// round-trip. The vault record remains until all active projections succeed,
// so retrying after an index outage is safe.
func rehydrateVaultDoc(ctx context.Context, rdb *redis.Client, tenantID, docID string) error {
	unlock := lockMemoryTenant(tenantID)
	defer unlock()
	return rehydrateVaultDocWithAfterProjection(ctx, rdb, tenantID, docID, nil)
}

// rehydrateVaultDocWithAfterProjection exposes the post-projection race window
// to deterministic tests. Production callers always use rehydrateVaultDoc.
func rehydrateVaultDocWithAfterProjection(
	ctx context.Context,
	rdb *redis.Client,
	tenantID, docID string,
	afterProjection func() error,
) error {
	vaultKey := fmt.Sprintf("tenant:%s:vault:%s", tenantID, docID)
	data, err := rdb.HGetAll(ctx, vaultKey).Result()
	if err != nil {
		return fmt.Errorf("read vault record: %w", err)
	}
	if len(data) == 0 {
		return errVaultDocumentNotFound
	}

	var embedding []float32
	if err := json.Unmarshal([]byte(data["embedding"]), &embedding); err != nil || len(embedding) == 0 {
		return fmt.Errorf("vault document has invalid embedding")
	}
	var metadata map[string]interface{}
	_ = json.Unmarshal([]byte(data["metadata"]), &metadata)
	text := vaultRecordText(data, metadata)

	// Match export's representation of a legacy record with no timestamp.
	// Materialize both fields so verification and retries see the same version.
	if data["created_at"] == "" {
		data["created_at"], data["created_at_state"] = "", "unknown"
	}
	if err := restoreActiveFromVault(ctx, rdb, tenantID, docID, data); err != nil {
		return err
	}
	if text != "" {
		if err := updateBM25Index(ctx, rdb, tenantID, docID, text); err != nil {
			return fmt.Errorf("restore bm25 index: %w", err)
		}
	}
	if err := indexSemanticDocument(ctx, rdb, defaultQdrantClient, tenantID, docID); err != nil {
		return fmt.Errorf("restore semantic index: %w", err)
	}
	if afterProjection != nil {
		if err := afterProjection(); err != nil {
			return fmt.Errorf("after vault projection: %w", err)
		}
	}
	current, err := rdb.HGetAll(ctx, vecKey(tenantID, docID)).Result()
	if err != nil {
		return fmt.Errorf("verify active record after restore: %w", err)
	}
	if current["created_at"] != data["created_at"] || activeDocFingerprint(current) != activeDocFingerprint(data) {
		// A concurrent /store replaced the active record after the Lua guard
		// admitted this restore. The vault copy is intentionally left in
		// place, but BM25 and Qdrant were already written with the OLD text
		// and embedding above, so they now describe a document that no longer
		// exists — stale postings and a stale vector under a live doc id.
		//
		// Returning the conflict without repairing that would leave lexical
		// and vector search disagreeing with Redis, on a code path that only
		// runs during recovery, i.e. when the operator is already dealing
		// with damage. Re-project from whatever is actually active now.
		if repairErr := reindexActiveDoc(ctx, rdb, tenantID, docID); repairErr != nil {
			return fmt.Errorf("%w (and reindexing the superseding record failed: %v)",
				errVaultRehydrateConflict, repairErr)
		}
		return errVaultRehydrateConflict
	}
	if err := rdb.Del(ctx, vaultKey).Err(); err != nil {
		return fmt.Errorf("remove vault record after restore: %w", err)
	}
	return nil
}

// activeDocFingerprint identifies the exact contents of an active vector hash.
//
// It covers the fields the projections are built from — the body text, the
// metadata blob, the embedding, the agent and the tags — because those are what
// a projection would get wrong if they changed underneath it. created_at is
// deliberately not the guard: /store generates it server-side, but
// handleVaultImport writes one taken from the archive's frontmatter, so it is
// not reliably a write counter. Hashing the content is stronger anyway — it
// detects a change to any field that matters, not just a change that also
// bumped a timestamp.
//
// A missing revision reads as "1", as in restoreActiveFromVault's guard and
// /memory/get: records written before revisions existed carry no field, and a
// copy without one is the same version as an active hash holding "1".
func activeDocFingerprint(data map[string]string) string {
	h := fnv.New128a()
	for _, field := range []string{"text", "metadata", "embedding", "agent_id", "tags", "namespace", "embedding_model", "record_kind", "revision", "index_revision", "created_at_state"} {
		value := data[field]
		if field == "revision" && value == "" {
			value = "1"
		}
		_, _ = h.Write([]byte(field))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(value))
		_, _ = h.Write([]byte{0})
	}
	return string(h.Sum(nil))
}

// reindexActiveDoc rebuilds the BM25 and Qdrant projections for whatever is
// currently in the active hash. Used to repair the indexes after a rehydration
// loses a race to a concurrent write; safe to call when the document has since
// been removed entirely, in which case there is nothing to project.
//
// This function exists to repair a race, so it must not itself be racy. The
// first version read the hash once and projected that snapshot, which left the
// same stale-index outcome available one step later: a /store landing between
// the read and the two projections would be partially overwritten — BM25
// rebuilt from the old text, then Qdrant upserted with the old vector, or vice
// versa — and lexical and vector search would disagree again, now with the
// repair having "succeeded". Each attempt therefore projects a snapshot and
// then re-reads to confirm the document still fingerprints the same; if it
// changed, the next attempt projects the newer contents.
//
// The retry is bounded rather than unbounded: a document being written
// continuously cannot be repaired by a read-then-compare loop, and spinning
// forever on the recovery path is worse than reporting that the repair could
// not converge. Losing that race is not permanent damage — every /store updates
// both projections itself, so the next write corrects them — which is why
// exhausting the attempts returns an error for the caller to surface rather
// than retrying without limit.
func reindexActiveDoc(ctx context.Context, rdb *redis.Client, tenantID, docID string) error {
	// indexSemanticDocument treats a forgotten ID as inactive, so residue is
	// never re-projected and any surviving Qdrant point is deleted.
	return reindexActiveDocWith(ctx, rdb, tenantID, docID, func(_ map[string]string) error {
		return indexSemanticDocument(ctx, rdb, defaultQdrantClient, tenantID, docID, true)
	})
}

// reindexActiveDocWith is reindexActiveDoc with the projection step injected.
//
// The retry only earns its keep if a write really can land mid-projection, and
// that interleaving cannot be produced from outside the function — the window
// is between two calls it makes itself. Taking the projection as a parameter
// lets a test perform the concurrent write *inside* that window, which is the
// only way to exercise the guard rather than assume it.
func reindexActiveDocWith(ctx context.Context, rdb *redis.Client, tenantID, docID string, project func(data map[string]string) error) error {
	const attempts = 3
	for attempt := 0; attempt < attempts; attempt++ {
		data, err := rdb.HGetAll(ctx, vecKey(tenantID, docID)).Result()
		if err != nil {
			return fmt.Errorf("read active record: %w", err)
		}
		if len(data) == 0 {
			return nil // nothing active to project
		}
		before := activeDocFingerprint(data)
		if err := project(data); err != nil {
			if errors.Is(err, errSemanticSourceChanged) {
				continue
			}
			return err
		}

		current, err := rdb.HGetAll(ctx, vecKey(tenantID, docID)).Result()
		if err != nil {
			return fmt.Errorf("re-read active record: %w", err)
		}
		if activeDocFingerprint(current) == before {
			return nil // the projected snapshot is still the active one
		}
	}
	return fmt.Errorf("active record for %s kept changing across %d reindex attempts", docID, attempts)
}

// handleVaultRehydrate POST /admin/vault/rehydrate?tenant_id=... body:
// {"doc_id":"..."}. Admin-only because it changes working-set membership.
func (s *Server) handleVaultRehydrate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.checkAdminAuth(r) {
		w.Header().Set("WWW-Authenticate", `Basic realm="heurchain-admin"`)
		jsonError(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	tenantID := r.URL.Query().Get("tenant_id")
	if tenantID == "" || !validID.MatchString(tenantID) {
		jsonError(w, "missing or invalid tenant_id", http.StatusBadRequest)
		return
	}
	var req struct {
		DocID string `json:"doc_id"`
	}
	if !decodeJSONBody(w, r, &req, 0) {
		return
	}
	if req.DocID == "" || !validID.MatchString(req.DocID) {
		jsonError(w, "missing or invalid doc_id", http.StatusBadRequest)
		return
	}
	s.finishVaultRehydrate(w, r, tenantID, req.DocID, "admin")
}

// Both callers have already authenticated and validated the document ID.
func (s *Server) finishVaultRehydrate(w http.ResponseWriter, r *http.Request, tenantID, docID, actor string) {
	started := time.Now()
	if err := rehydrateVaultDoc(r.Context(), s.rdb, tenantID, docID); err != nil {
		consolidationMetrics.rehydrationFailures.Add(1)
		s.auditAction(r, tenantID, actor, "vault.rehydrate", docID, false, err.Error())
		conflict := errors.Is(err, errVaultRehydrateConflict)
		if conflict {
			consolidationMetrics.rehydrationConflicts.Add(1)
		}
		switch {
		case actor == "admin" && conflict:
			jsonError(w, err.Error(), http.StatusConflict)
		case actor == "admin": // Preserve the operator HTTP endpoint's diagnostics.
			jsonError(w, "rehydrate failed: "+err.Error(), http.StatusInternalServerError)
		case errors.Is(err, errVaultDocumentNotFound):
			jsonError(w, "archived memory not found", http.StatusNotFound)
		case conflict:
			jsonError(w, "conflicting active memory", http.StatusConflict)
		default:
			memoryError(w, err)
		}
		return
	}
	durationMS := time.Since(started).Milliseconds()
	consolidationMetrics.rehydrations.Add(1)
	consolidationMetrics.rehydrationDurationMS.Add(uint64(durationMS))
	log.Printf("vault rehydrate tenant=%s doc=%s duration_ms=%d", tenantID, docID, durationMS)
	s.auditAction(r, tenantID, actor, "vault.rehydrate", docID, true, "")
	respondJSON(w, map[string]interface{}{"rehydrated": true, "doc_id": docID, "duration_ms": durationMS})
}

var vaultImportRecordLimit = 100000

func writeJSONStatus(w http.ResponseWriter, status int, payload interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

var integerCreatedAt = regexp.MustCompile(`^[+-]?[0-9]+$`)

const importedIntegerForms = "an integer must be an 8-digit YYYYMMDD date, 10-digit Unix seconds or " +
	"13-digit Unix milliseconds; use RFC 3339 for other dates, or an empty created_at with created_at_state: unknown"

// parseImportedIntegerCreatedAt reads a digit-only created_at from an archive.
// The digit count selects the form: 8 is a YYYYMMDD date in UTC, 10 is Unix
// seconds and 13 is Unix milliseconds. Everything else is refused, because
// parseCreatedAt reads any integer as seconds and would turn a year ("2024")
// into a known date in 1970. integer reports whether raw is an integer at all;
// err is set only when it is one that must be refused.
//
// An epoch value may not start with zero. No broker writes one that way, and a
// padded number would name a date in 1970. That bounds both epoch forms to
// 2001-09-09 through 2286-11-20. There is deliberately no bound relative to
// the current time: whether an archive restores must not depend on the day or
// the clock of the host restoring it.
func parseImportedIntegerCreatedAt(raw string) (t time.Time, integer bool, err error) {
	raw = strings.TrimSpace(raw)
	if !integerCreatedAt.MatchString(raw) {
		return time.Time{}, false, nil
	}
	signed := raw[0] == '+' || raw[0] == '-'
	switch {
	case !signed && len(raw) == 8:
		if t, perr := time.Parse("20060102", raw); perr == nil && t.Year() >= 1 {
			return t, true, nil
		}
		return time.Time{}, true, fmt.Errorf("created_at %q is not a calendar date: %s", raw, importedIntegerForms)
	case !signed && raw[0] != '0' && (len(raw) == 10 || len(raw) == 13):
		n, perr := strconv.ParseInt(raw, 10, 64)
		if perr != nil {
			return time.Time{}, true, perr
		}
		if len(raw) == 13 {
			return time.UnixMilli(n).UTC(), true, nil
		}
		return time.Unix(n, 0).UTC(), true, nil
	}
	return time.Time{}, true, fmt.Errorf("ambiguous created_at %.40q: %s", raw, importedIntegerForms)
}

// exportedCreatedAt returns the created_at an archive carries for a stored
// value. Stored integers are Unix seconds at any length, but import accepts
// only the forms above, so an integer that import would refuse or read as a
// different time is written as the RFC 3339 instant it already stands for. One
// that stands for no representable instant is exported as unknown unless import
// can read it. Every other value, ten-digit seconds included, is unchanged.
func exportedCreatedAt(raw string) string {
	imported, integer, err := parseImportedIntegerCreatedAt(raw)
	if !integer {
		return raw
	}
	if stored, ok := parseCreatedAt(raw); ok {
		if formatted, ok := formatCreatedAtInstant(stored); ok {
			if err == nil && imported.Equal(stored) {
				return raw
			}
			return formatted
		}
	}
	if err != nil {
		return ""
	}
	return raw
}

// normalizeKnownCreatedAt accepts the timestamp shapes the archive has carried
// without ever falling back to import time. It returns false when the value is
// not a real timestamp; the import preflight rejects such a record instead of
// inventing a creation time for it.
//
// Known instants keep nanosecond precision: truncating to whole seconds would
// reorder records created within one second and change the archive's value on
// a backup round trip. Zone-less values keep the historical UTC reading.
func normalizeKnownCreatedAt(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	if t, integer, err := parseImportedIntegerCreatedAt(raw); err != nil {
		return "", false
	} else if integer {
		return formatCreatedAtInstant(t)
	}
	// Go truncates sub-nanosecond digits and normalizes offsets with
	// hour 24 or minute 60. Do not silently restore a different instant.
	// Only the contiguous digit run after the separator is the fraction;
	// the digits after it belong to the zone offset.
	if i := strings.IndexAny(raw, ".,"); i >= 0 {
		for j := i + 1; j < len(raw) && raw[j] >= '0' && raw[j] <= '9'; j++ {
			if j-i > 9 && raw[j] != '0' {
				return "", false
			}
		}
	}
	if len(raw) >= 6 {
		zone := raw[len(raw)-6:]
		if (zone[0] == '+' || zone[0] == '-') && zone[3] == ':' &&
			(zone[1:3] > "23" || zone[4:] > "59") {
			return "", false
		}
	}
	// RFC3339 permits a lowercase t/z; time.Parse expects the uppercase form.
	iso := strings.NewReplacer("t", "T", "z", "Z").Replace(raw)
	parsed, ok := parseCreatedAt(iso)
	if !ok {
		for _, layout := range []string{
			"2006-01-02T15:04:05",
			"2006-01-02 15:04:05",
			"2006-01-02",
		} {
			if t, err := time.Parse(layout, iso); err == nil {
				parsed, ok = t, true
				break
			}
		}
	}
	if !ok {
		return "", false
	}
	return formatCreatedAtInstant(parsed)
}

// formatCreatedAtInstant renders a creation instant in the stored form. Large
// legacy Unix second counts and offset rollover can produce a UTC year that
// RFC3339 cannot represent (before 0001 or after 9999); those are malformed,
// not dates to store.
func formatCreatedAtInstant(t time.Time) (string, bool) {
	t = t.UTC()
	if t.Year() < 1 || t.Year() > 9999 {
		return "", false
	}
	return t.Format(time.RFC3339Nano), true
}

// importedCreatedAt returns the stored created_at and its explicit state. An
// unknown value is preserved as empty + "unknown"; it is never replaced with
// import time. A parseable value returns "known", an input-only marker that
// distinguishes it from an old-client update that carries no time field.
func importedCreatedAt(rec vaultRecord, allowLegacyEmptyTime bool) (string, string, bool) {
	if rec.CreatedAtState == "unknown" {
		if rec.CreatedAt != "" {
			return "", "", false
		}
		return "", "unknown", true
	}
	if rec.CreatedAt == "" {
		// Old broker archives had no created_at_state. Their empty timestamp
		// means the original time was not carried, so preserving it as unknown
		// is honest and keeps the backup restorable. New archives signal the
		// schema with manifest. The caller decides which case this is.
		if rec.CreatedAtState == "" && allowLegacyEmptyTime {
			return "", "unknown", true
		}
		return "", "", false
	}
	normalized, ok := normalizeKnownCreatedAt(rec.CreatedAt)
	if !ok {
		return "", "", false
	}
	// The explicit-known marker distinguishes an archive timestamp from an
	// ordinary old-client update, which carries no creation-time field and
	// must preserve an already-stored unknown state.
	return normalized, "known", true
}

// validateVaultImportRecord performs the whole-record validation used by the
// preflight pass. Nothing is written until every entry passes.
func validateVaultImportRecord(rec vaultRecord, tenantID string, seen map[string]bool, allowLegacyEmptyTime bool) error {
	if rec.ID == "" || !validID.MatchString(rec.ID) {
		return fmt.Errorf("invalid record ID %q", rec.ID)
	}
	if seen[rec.ID] {
		return fmt.Errorf("duplicate record ID %q in one archive", rec.ID)
	}
	seen[rec.ID] = true
	if rec.Tenant != tenantID {
		return fmt.Errorf("record tenant %q does not match import tenant %q", rec.Tenant, tenantID)
	}
	if rec.AgentID != "" && rec.AgentID != "unspecified" && !validID.MatchString(rec.AgentID) {
		return fmt.Errorf("invalid agent_id %q", rec.AgentID)
	}
	if _, err := resolveNamespace(rec.Namespace); err != nil {
		return fmt.Errorf("invalid namespace: %w", err)
	}
	if err := validateTags(rec.Tags); err != nil {
		return fmt.Errorf("invalid tags: %w", err)
	}
	switch rec.CreatedAtState {
	case "unknown":
		if rec.CreatedAt != "" {
			return fmt.Errorf("created_at_state unknown requires an empty created_at")
		}
	case "", "known":
		if rec.CreatedAt == "" {
			if rec.CreatedAtState == "" && allowLegacyEmptyTime {
				break
			}
			return fmt.Errorf("missing created_at; use created_at_state: unknown explicitly")
		}
		if _, _, err := parseImportedIntegerCreatedAt(rec.CreatedAt); err != nil {
			return err
		}
		if _, ok := normalizeKnownCreatedAt(rec.CreatedAt); !ok {
			return fmt.Errorf("unparseable, out-of-range or inexact created_at %q", rec.CreatedAt)
		}
	default:
		return fmt.Errorf("unsupported created_at_state %q", rec.CreatedAtState)
	}
	if rec.RecordKind != "" && rec.RecordKind != "checkpoint" {
		return fmt.Errorf("unsupported record_kind %q", rec.RecordKind)
	}
	if rec.Text == "" {
		if err := validateGeneratedEmbedding(rec.Embedding); err != nil {
			// Version-1 backups could contain vector-only entries whose vector
			// was not exported. The old importer skipped those entries and
			// restored the readable records; keep that compatibility only for
			// legacy archives. Newer archives still fail closed.
			if !allowLegacyEmptyTime || len(rec.Embedding) != 0 {
				return fmt.Errorf("textless record requires a valid embedding: %w", err)
			}
		}
	}
	return nil
}

func (s *Server) handleVaultImport(w http.ResponseWriter, r *http.Request) {
	s.importVault(w, r, s.restoreVaultRecord)
}

// Compare the same body as vaultRecordText, including the legacy metadata
// fallback. Use one check before embedding and again inside the atomic write.
// 0 continues the restore (including membership repair), 1 skips a replay,
// and 2 skips a conflicting body even if set membership was lost. An archived
// record is consulted only when no active one exists: it is never restored
// over, so the same body is 3 (skip, with no index to repair) and any other
// body is 2.
const vaultImportCheckLua = `
local function checkImport(active, archived, members, id, body)
  local member = redis.call('SISMEMBER', members, id)
  local key = active
  if redis.call('EXISTS', active) == 0 then
    if redis.call('EXISTS', archived) == 0 then return member end
    key, member = archived, 3
  end
  local text = redis.call('HGET', key, 'text') or ''
  if text == '' then
    local ok, meta = pcall(cjson.decode, redis.call('HGET', key, 'metadata') or '{}')
    if ok and type(meta) == 'table' and type(meta.text) == 'string' then text = meta.text end
  end
  if text ~= body then return 2 end
  return member
end
`

var checkVaultImport = redis.NewScript(vaultImportCheckLua + `
if redis.call('EXISTS', KEYS[3]) == 1 then return -1 end
return checkImport(KEYS[1], KEYS[4], KEYS[2], ARGV[1], ARGV[2])`)

type vaultImportSkip struct{ conflict bool }

func (*vaultImportSkip) Error() string { return "vault import skipped existing record" }

const maxVaultConflictIDs = 100

// Resolve a lost reply only when the exact submitted revision has a
// completion marker and is still visible in a consistent tier.
func (s *Server) restoreVaultRecord(ctx context.Context, tenantID string, sv storedVector) (error, error) {
	sv.protectExisting = true
	storeErr, indexErr := s.storeWithIndexes(ctx, tenantID, sv)
	if storeErr == nil {
		return nil, indexErr
	}
	return s.reconcileVaultWrite(ctx, tenantID, sv, storeErr)
}

func (s *Server) reconcileVaultWrite(ctx context.Context, tenantID string, sv storedVector, storeErr error) (error, error) {
	var uncertain *memoryWriteUnconfirmed
	if !errors.As(storeErr, &uncertain) || ctx.Err() != nil {
		return storeErr, nil
	}
	checkCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	unlock, err := lockMemoryTenantContext(checkCtx, tenantID)
	if err != nil {
		return storeErr, nil
	}
	defer unlock()
	id := sv.ID
	status, err := completedMemoryWrite.Run(checkCtx, s.rdb, []string{
		vecKey(tenantID, id), memoryVaultKey(tenantID, id), vecSetKey(tenantID), memoryTombstoneKey(tenantID, id),
	}, id, uncertain.indexRevision).Text()
	if err != nil {
		return storeErr, nil
	}
	switch status {
	case "active-write", "archived-write":
		sv.Receipt.Changed = true
	case "active-replay", "archived-replay":
		sv.Receipt.Changed = false
	default:
		return storeErr, nil
	}
	if strings.HasPrefix(status, "active-") {
		return nil, reindexActiveDoc(checkCtx, s.rdb, tenantID, id)
	}
	return nil, nil
}

// skipJSONValue consumes one complete JSON value without retaining it.
func skipJSONValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch tok {
	case json.Delim('{'):
		for dec.More() {
			if _, err := dec.Token(); err != nil {
				return err
			}
			if err := skipJSONValue(dec); err != nil {
				return err
			}
		}
		_, err = dec.Token()
		return err
	case json.Delim('['):
		for dec.More() {
			if err := skipJSONValue(dec); err != nil {
				return err
			}
		}
		_, err = dec.Token()
		return err
	default:
		return nil
	}
}

// inspectVaultManifest distinguishes an old archive from one written with the
// unknown-time schema. Old manifests have no unknown_created_at key; new ones
// always carry it, even when the count is zero. An invalid manifest is treated
// as new/strict rather than silently enabling the legacy fallback.
func inspectVaultManifest(zr *zip.Reader) (allowLegacyEmptyTime, validEmpty bool) {
	allowLegacyEmptyTime = true
	for _, f := range zr.File {
		if f.Name != vaultManifestName {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return false, false
		}
		defer rc.Close()
		dec := json.NewDecoder(io.LimitReader(rc, maxVaultEntryBytes+1))
		tok, err := dec.Token()
		if err != nil || tok != json.Delim('{') {
			return false, false
		}
		format := ""
		var count *int
		hasRows, emptyRows, emptyTotals := false, false, true
		hasUnknownCreatedAt := false
		for dec.More() {
			keyToken, err := dec.Token()
			if err != nil {
				return false, false
			}
			key, _ := keyToken.(string)
			switch key {
			case "format":
				if err := dec.Decode(&format); err != nil {
					return false, false
				}
			case "count":
				if err := dec.Decode(&count); err != nil {
					return false, false
				}
			case "unknown_created_at", "active", "archived":
				var n *int
				if err := dec.Decode(&n); err != nil || n == nil {
					return false, false
				}
				emptyTotals = emptyTotals && *n == 0
				if key == "unknown_created_at" {
					hasUnknownCreatedAt = true
				}
			case "records":
				// Skip the rows without retaining them; header fields may
				// appear on either side after a reserialization.
				if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
					return false, false
				}
				hasRows, emptyRows = true, !dec.More()
				for dec.More() {
					if err := skipJSONValue(dec); err != nil {
						return false, false
					}
				}
				if tok, err := dec.Token(); err != nil || tok != json.Delim(']') {
					return false, false
				}
			default:
				if err := skipJSONValue(dec); err != nil {
					return false, false
				}
			}
		}
		// More also returns false at EOF. Require the closing delimiter and
		// a clean end of entry before trusting either compatibility signal.
		if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
			return false, false
		}
		if _, err := dec.Token(); err != io.EOF {
			return false, false
		}
		if format != vaultExportFormat || count == nil || *count < 0 || !hasRows {
			return false, false
		}
		allowLegacyEmptyTime = !hasUnknownCreatedAt
		validEmpty = *count == 0 && emptyRows && emptyTotals
		break
	}
	return allowLegacyEmptyTime, validEmpty
}

// vaultImportNeedsEmbedding reports whether a restore of id may embed. A record
// that is already active with a stored hash is skipped/reindexed instead, and
// one that is only archived is always skipped. A dangling membership does not
// count as active.
func (s *Server) vaultImportNeedsEmbedding(ctx context.Context, tenantID, id string) bool {
	pipe := s.rdb.TxPipeline()
	member := pipe.SIsMember(ctx, vecSetKey(tenantID), id)
	active := pipe.Exists(ctx, vecKey(tenantID, id))
	archived := pipe.Exists(ctx, memoryVaultKey(tenantID, id))
	if _, err := pipe.Exec(ctx); err != nil {
		return true
	}
	if active.Val() == 0 {
		return archived.Val() == 0
	}
	return !member.Val()
}

func (s *Server) importVault(w http.ResponseWriter, r *http.Request, store func(context.Context, string, storedVector) (error, error)) {
	if handleCORSPreflight(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		jsonError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	tenantID := r.URL.Query().Get("tenant_id")
	if tenantID == "" || !validID.MatchString(tenantID) {
		jsonError(w, "missing or invalid tenant_id", http.StatusBadRequest)
		return
	}

	// Import is restore tooling and stays admin-only on the self-hosted
	// edition, matching the existing public contract.
	if !s.checkAdminAuth(r) {
		w.Header().Set("WWW-Authenticate", `Basic realm="heurchain-admin"`)
		jsonError(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	setCORSHeaders(w)

	var exists int
	switch err := s.db.QueryRowContext(r.Context(), `SELECT 1 FROM tenants WHERE id = ?`, tenantID).Scan(&exists); {
	case errors.Is(err, sql.ErrNoRows):
		jsonError(w, "unknown tenant", http.StatusNotFound)
		return
	case err != nil:
		log.Printf("vault import tenant lookup failed tenant=%s: %v", tenantID, err)
		jsonError(w, "could not verify restore target", http.StatusServiceUnavailable)
		return
	}

	// End upload and restore work before the socket write deadline so a
	// client still connected can receive a partial receipt.
	window := s.config.vaultExportWindow()
	reserve := window / 5
	if reserve > 2*time.Second {
		reserve = 2 * time.Second
	}
	deadline := time.Now().Add(window)
	workDeadline := deadline.Add(-reserve)
	controller := http.NewResponseController(w)
	readErr := controller.SetReadDeadline(workDeadline)
	writeErr := controller.SetWriteDeadline(deadline)
	for _, err := range []error{readErr, writeErr} {
		if err != nil && !errors.Is(err, http.ErrNotSupported) {
			jsonError(w, "could not start vault import", http.StatusInternalServerError)
			return
		}
	}
	ctx, cancel := context.WithDeadline(r.Context(), workDeadline)
	defer cancel()

	// zip.NewReader needs random access. Spool the capped upload on disk.
	r.Body = http.MaxBytesReader(w, r.Body, maxVaultImportBytes)
	tmp, err := createVaultScratch("vault-import-*.zip")
	if err != nil {
		log.Printf("vault import temp file error tenant=%s: %v", tenantID, err)
		jsonError(w, "import failed", http.StatusInternalServerError)
		return
	}
	defer discardVaultScratch(tmp)

	size, err := io.Copy(tmp, r.Body)
	if err != nil {
		// MaxBytesReader reports an over-limit upload as *http.MaxBytesError. That is
		// a 413, not a 400: the request was well-formed, just too large, and a client
		// that sees 400 has no signal to split or shrink the archive.
		if isBodyTooLarge(err) {
			log.Printf("vault import over size limit tenant=%s limit=%d: %v",
				tenantID, maxVaultImportBytes, err)
			jsonError(w, "upload exceeds the "+strconv.Itoa(maxVaultImportBytes)+" byte limit",
				http.StatusRequestEntityTooLarge)
			return
		}
		log.Printf("vault import read body error tenant=%s: %v", tenantID, err)
		jsonError(w, "failed to read upload", http.StatusBadRequest)
		return
	}
	if size == 0 {
		jsonError(w, "empty upload", http.StatusBadRequest)
		return
	}

	zr, err := zip.NewReader(tmp, size)
	if err != nil {
		log.Printf("vault import open zip error tenant=%s: %v", tenantID, err)
		jsonError(w, "invalid zip archive", http.StatusBadRequest)
		return
	}
	allowLegacyEmptyTime, validEmptyArchive := inspectVaultManifest(zr)

	// Preflight pass: parse and validate every Markdown entry before writing a
	// byte. Invalid input therefore changes neither Redis nor SQLite. The pass
	// discards parsed records, so memory stays bounded; the write pass reparses.
	limit := vaultImportRecordLimit
	if s.config != nil && s.config.Server.VaultImportRecordLimit > 0 {
		limit = s.config.Server.VaultImportRecordLimit
	}
	checked, invalid := 0, 0
	firstErr := ""
	limitReached := false
	seen := map[string]bool{}
	for _, f := range zr.File {
		if ctx.Err() != nil {
			break
		}
		if f.FileInfo().IsDir() || !strings.HasSuffix(f.Name, ".md") {
			continue
		}
		checked++
		if checked > limit {
			limitReached = true
			if firstErr == "" {
				firstErr = "archive exceeds the import record limit"
			}
			invalid = checked
			break
		}
		rec, perr := parseVaultMarkdown(f)
		if perr != nil {
			invalid++
			if strings.Contains(perr.Error(), "byte limit") {
				limitReached = true
			}
			if firstErr == "" {
				firstErr = "entry " + f.Name + ": " + perr.Error()
			}
			continue
		}
		if verr := validateVaultImportRecord(rec, tenantID, seen, allowLegacyEmptyTime); verr != nil {
			invalid++
			if firstErr == "" {
				firstErr = "entry " + f.Name + ": " + verr.Error()
			}
		} else if rec.Text != "" && s.config != nil && s.config.Embed.StrictInput &&
			len(rec.Text) > maxEmbedTextBytes && s.vaultImportNeedsEmbedding(ctx, tenantID, rec.ID) {
			// The write pass would reject this during embedding, after earlier
			// records had already been stored. Catch it in the zero-write pass.
			// An already-active or archived record is skipped without embedding.
			invalid++
			if firstErr == "" {
				firstErr = "entry " + f.Name + ": embedding input exceeds " + strconv.Itoa(maxEmbedTextBytes) + " bytes"
			}
		}
	}
	if checked == 0 {
		if validEmptyArchive {
			writeJSONStatus(w, http.StatusOK, map[string]interface{}{
				"checked": 0, "validated": 0, "stored": 0, "imported": 0,
				"indexed": 0, "index_failed": 0, "skipped": 0, "repaired": 0,
				"failed": 0, "limit_reached": false,
			})
			return
		}
		invalid = 1
		firstErr = "archive contains no Markdown records"
	}
	if err := ctx.Err(); err != nil {
		status := http.StatusServiceUnavailable
		if errors.Is(err, context.DeadlineExceeded) {
			status = http.StatusGatewayTimeout
		}
		writeJSONStatus(w, status, map[string]interface{}{
			"error":   "import interrupted during preflight; no records were written",
			"checked": checked, "validated": 0, "stored": 0, "imported": 0,
			"indexed": 0, "index_failed": 0, "skipped": 0, "failed": 0,
			"limit_reached": false, "interruption": err.Error(),
		})
		return
	}
	if invalid > 0 || limitReached {
		status := http.StatusBadRequest
		if limitReached {
			status = http.StatusRequestEntityTooLarge
		}
		validated := checked - invalid
		if validated < 0 {
			validated = 0
		}
		writeJSONStatus(w, status, map[string]interface{}{
			"error":         "import preflight failed; no records were written",
			"reason":        firstErr,
			"checked":       checked,
			"validated":     validated,
			"stored":        0,
			"imported":      0,
			"indexed":       0,
			"index_failed":  0,
			"skipped":       0,
			"failed":        invalid,
			"limit_reached": limitReached,
		})
		log.Printf("vault import preflight failed tenant=%s checked=%d invalid=%d limit=%t: %s",
			tenantID, checked, invalid, limitReached, firstErr)
		return
	}

	var imported, stored, indexed, indexFailed, skipped, repaired, failed, unconfirmed int
	conflicted := 0
	conflictIDs := []string{}
	skipExisting := func(id string, conflict bool) {
		skipped++
		if !conflict {
			return
		}
		conflicted++
		if len(conflictIDs) < maxVaultConflictIDs {
			conflictIDs = append(conflictIDs, id)
		}
	}
	for _, f := range zr.File {
		if ctx.Err() != nil {
			break
		}
		if f.FileInfo().IsDir() || !strings.HasSuffix(f.Name, ".md") {
			continue
		}

		rec, perr := parseVaultMarkdown(f)
		if perr != nil {
			// The preflight parsed this same entry successfully. A failure here
			// is a storage-side inconsistency, not something to report as success.
			failed++
			continue
		}

		// Tenant ownership: preflight already requires a match; keep the
		// defence here as well.
		if rec.Tenant != "" && rec.Tenant != tenantID {
			skipped++
			continue
		}
		if rec.AgentID != "" && rec.AgentID != "unspecified" && !validID.MatchString(rec.AgentID) {
			failed++
			continue
		}

		outcome, err := checkVaultImport.Run(ctx, s.rdb, []string{
			vecKey(tenantID, rec.ID), vecSetKey(tenantID), memoryTombstoneKey(tenantID, rec.ID), memoryVaultKey(tenantID, rec.ID),
		}, rec.ID, rec.Text).Int()
		if err != nil {
			log.Printf("vault import duplicate check failed tenant=%s id=%s: %v", tenantID, rec.ID, err)
			failed++
			continue
		}
		if outcome < 0 { // Forgotten IDs cannot be restored.
			failed++
			continue
		}
		if outcome == 2 || outcome == 3 {
			skipExisting(rec.ID, outcome == 2)
			continue
		}
		if outcome == 1 {
			// A retry after an index outage must retry the projection even
			// though the record is already active. This repairs without
			// rewriting the record, adding history, or charging again.
			fields, ferr := s.rdb.HGetAll(ctx, vecKey(tenantID, rec.ID)).Result()
			if ferr != nil {
				log.Printf("vault import active-record read failed tenant=%s id=%s: %v", tenantID, rec.ID, ferr)
				failed++
				continue
			}
			// A dangling set membership with no hash is not an active record.
			// Fall through to the normal restore path rather than reporting a
			// repair for content that is still missing.
			if len(fields) > 0 {
				if fields["indexed_revision"] != semanticRevision(fields) {
					if ierr := reindexActiveDoc(ctx, s.rdb, tenantID, rec.ID); ierr != nil {
						log.Printf("vault import active-record reindex failed tenant=%s id=%s: %v", tenantID, rec.ID, ierr)
						indexFailed++
					} else {
						// reindexActiveDoc is a no-op if consolidation moved the
						// record between the membership check and projection.
						// Only count a repair when the active hash now confirms it.
						current, cerr := s.rdb.HGetAll(ctx, vecKey(tenantID, rec.ID)).Result()
						active, aerr := s.rdb.SIsMember(ctx, vecSetKey(tenantID), rec.ID).Result()
						if cerr != nil || aerr != nil || !active || current["indexed_revision"] != semanticRevision(current) {
							indexFailed++
						} else {
							repaired++
						}
					}
				}
				skipped++
				continue
			}
		}

		// The decay tier is validated before any model compute is spent, and
		// by the same rule /store applies: an unknown namespace is refused, not
		// quietly mapped to the default rate.
		namespace, nerr := resolveNamespace(rec.Namespace)
		if nerr != nil {
			log.Printf("vault import invalid namespace tenant=%s id=%s: %v", tenantID, rec.ID, nerr)
			failed++
			continue
		}

		// A record with text is re-embedded from that text, so the restored
		// vector always matches the body and this deployment's model. A record
		// with no text carries its vector, validated in preflight.
		var emb []float32
		var model string
		if rec.Text == "" {
			if len(rec.Embedding) == 0 {
				// Legacy vector-only entry with no exported vector: nothing to
				// restore; skip it rather than storing a dead record.
				skipped++
				continue
			}
			emb, model = rec.Embedding, rec.EmbeddingModel
		} else {
			var eerr error
			emb, model, eerr = s.embedTextWithModel(ctx, rec.Text)
			if eerr != nil {
				log.Printf("vault import embed error tenant=%s id=%s: %v", tenantID, rec.ID, eerr)
				failed++
				continue
			}
		}

		agentID := rec.AgentID
		if agentID == "unspecified" {
			agentID = ""
		}

		// The body is NOT also written into metadata.text.
		metaMap := rec.Metadata
		if metaMap == nil {
			metaMap = map[string]interface{}{}
		}
		// Only a legacy string body is dropped; structured metadata.text is kept.
		takeVaultMetadataText(metaMap)
		metaJSON, merr := json.Marshal(metaMap)
		if merr != nil {
			metaJSON = []byte(`{}`)
		}

		createdAt, createdAtState, ok := importedCreatedAt(rec, allowLegacyEmptyTime)
		if !ok {
			failed++
			continue
		}

		sv := storedVector{
			Receipt:        &memoryWriteReceipt{},
			ID:             rec.ID,
			AgentID:        agentID,
			Tags:           rec.Tags,
			Text:           rec.Text,
			Embedding:      emb,
			Metadata:       json.RawMessage(metaJSON),
			Namespace:      namespace,
			CreatedAt:      createdAt,
			CreatedAtState: createdAtState,
			Model:          model,
		}
		// A checkpoint is immutable once written. Restoring it as an ordinary
		// record would make it correctable. No other kind is accepted from an
		// archive (preflight rejects it).
		if rec.RecordKind == "checkpoint" {
			sv.RecordKind = "checkpoint"
		}

		// Share lifecycle and projection serialization with ordinary writes and
		// forget, so an in-flight import cannot recreate a deleted projection.
		if ctx.Err() != nil {
			break
		}
		storeErr, indexErr := store(ctx, tenantID, sv)
		if storeErr != nil {
			var skip *vaultImportSkip
			if errors.As(storeErr, &skip) {
				skipExisting(rec.ID, skip.conflict)
				continue
			}
			log.Printf("vault import storeVec error tenant=%s id=%s: %v", tenantID, rec.ID, storeErr)
			var uncertain *memoryWriteUnconfirmed
			switch {
			case errors.As(storeErr, &uncertain):
				unconfirmed++
			case !errors.Is(storeErr, errMemoryWriteNotStarted):
				failed++
			}
			continue
		}
		if indexErr != nil {
			log.Printf("vault import indexing incomplete tenant=%s id=%s: %v", tenantID, rec.ID, indexErr)
			indexFailed++
		}

		// A confirmed write can land in the archived tier when an uncertain
		// reply is reconciled after a sweep. That is stored content, not an
		// active indexed import; count the two separately.
		indexedNow := indexErr == nil
		if indexedNow {
			active, aerr := s.rdb.SIsMember(ctx, vecSetKey(tenantID), rec.ID).Result()
			if aerr != nil {
				log.Printf("vault import active membership check failed tenant=%s id=%s: %v", tenantID, rec.ID, aerr)
				indexedNow = false
				indexFailed++
			} else if !active {
				indexedNow = false
			}
		}
		if sv.Receipt.Changed {
			stored++
			if indexedNow {
				imported++
				indexed++
			}
		} else {
			// A replay that repaired membership/projection is a skip, not an
			// import; count it separately when the index repair succeeded.
			skipped++
			if indexedNow {
				repaired++
			}
		}
	}

	workErr := ctx.Err()
	resp := map[string]interface{}{
		"checked":       checked,
		"validated":     checked,
		"stored":        stored,
		"imported":      imported,
		"indexed":       indexed,
		"index_failed":  indexFailed,
		"skipped":       skipped,
		"repaired":      repaired,
		"failed":        failed,
		"limit_reached": false,
	}
	resp["conflicted"] = conflicted
	resp["conflicted_ids"] = conflictIDs
	if conflicted > len(conflictIDs) {
		resp["conflicted_ids_truncated"] = true
	}
	if unconfirmed > 0 {
		resp["unconfirmed"] = unconfirmed
	}
	interruption := ""
	if workErr != nil {
		interruption = workErr.Error()
		resp["interruption"] = interruption
	}
	details := fmt.Sprintf("admin basic auth; imported=%d skipped=%d failed=%d unconfirmed=%d",
		imported, skipped, failed, unconfirmed)
	details += fmt.Sprintf("; conflicted=%d", conflicted)
	details += fmt.Sprintf("; stored=%d indexed=%d index_failed=%d repaired=%d",
		stored, indexed, indexFailed, repaired)
	if interruption != "" {
		details += "; interruption=" + interruption
	}
	log.Printf("vault import tenant=%s %s", tenantID, details)

	// Persist the partial outcome even when the request context is gone.
	// Account for changed content only; a replay repair does not bill or audit
	// another store. This preserves the #24 accounting boundary.
	accountCtx, cancelAccounting := context.WithTimeout(context.WithoutCancel(r.Context()), reserve/2)
	defer cancelAccounting()
	s.auditAction(r.WithContext(accountCtx), tenantID, "admin", "vault.import", "", workErr == nil && failed == 0 && unconfirmed == 0 && indexFailed == 0, details)
	if stored > 0 {
		if _, err := s.db.ExecContext(accountCtx,
			`INSERT INTO usage_events (tenant_id, event_type, vectors_stored) VALUES (?, 'store', ?)`,
			tenantID, stored); err != nil {
			log.Printf("usage_events write failed tenant=%s: %v", tenantID, err)
		}
	}

	status := http.StatusOK
	if indexFailed > 0 {
		status = http.StatusAccepted
		resp["indexing_incomplete"] = true
		resp["warning"] = "records were stored but not fully indexed; retry or inspect the semantic index outbox"
	}
	if workErr != nil {
		status = http.StatusServiceUnavailable
		if errors.Is(workErr, context.DeadlineExceeded) {
			status = http.StatusGatewayTimeout
		}
	}
	writeJSONStatus(w, status, resp)
}

type vaultRecord struct {
	ID             string
	Tenant         string
	AgentID        string
	CreatedAt      string
	CreatedAtState string
	Namespace      string
	RecordKind     string
	Tags           []string
	Text           string
	Metadata       map[string]interface{}

	// Embedding and EmbeddingModel are present only for a record exported
	// without text.
	Embedding      []float32
	EmbeddingModel string
}

// parseVaultMarkdown reverses vaultMarkdownDoc.render: it reads one zip entry
// and extracts the frontmatter fields, body text, and the trailing ```json
// metadata block.
// The reader is closed before returning. Robust to missing optional fields.
//
// The read is bounded by maxVaultEntryBytes: the archive-level cap covers the
// compressed upload, so without a per-entry limit a small zip could decompress
// into unbounded memory here. The declared-size check below is what rejects an
// oversize entry in practice; see the comment on it for why the bounded read is
// retained as defence rather than relied on as the gate.
func parseVaultMarkdown(f *zip.File) (vaultRecord, error) {
	var rec vaultRecord
	rc, err := f.Open()
	if err != nil {
		return rec, err
	}
	defer rc.Close()

	// The declared size is the check that actually rejects an oversize entry, and
	// it is sufficient on its own — but not for the reason a per-entry cap usually
	// is. archive/zip refuses to decompress past the size the entry declares:
	// checksumReader.Read returns ErrFormat the moment it has produced more bytes
	// than f.UncompressedSize64 (archive/zip/reader.go). So an attacker-controlled
	// header that *understates* the size cannot smuggle an oversize payload in —
	// the read ends at the declared boundary and fails, and this function rejects
	// the record on that error. An honest header is caught here directly.
	//
	// The bounded read below is therefore defence in depth rather than the
	// enforcement, and it is deliberately not tested as though it were: while
	// archive/zip enforces the declared size, no input can reach it. It is kept
	// because it does not depend on that reader behaviour, so it still bounds the
	// buffer if archive/zip ever stops enforcing it. Reading one byte past the cap
	// distinguishes "exactly at the limit" from "over it" instead of silently
	// truncating, which would corrupt the record rather than reject it.
	//
	// Mutation-checked, because "defence in depth" is also what an unreachable
	// guard looks like: delete any one guard on its own — the declared-size
	// check, the LimitReader, or the len(raw) check — and the suite stays
	// green, the remaining guards catching each fixture alone. Delete the
	// LimitReader and the len(raw) check together and it still stays green:
	// the declared-size check rejects the honest oversize fixture, and
	// archive/zip itself errors on the understated one. Delete all three and
	// TestParseVaultMarkdownRejectsOversizeEntry fails, the entry then being
	// accepted whole. So what the tests pin is that at least one guard always
	// rejects an honest oversize entry; no single guard is load-bearing.
	if f.UncompressedSize64 > maxVaultEntryBytes {
		return rec, fmt.Errorf("entry %q declares %d bytes, over the %d byte limit",
			f.Name, f.UncompressedSize64, maxVaultEntryBytes)
	}
	raw, err := io.ReadAll(io.LimitReader(rc, maxVaultEntryBytes+1))
	if err != nil {
		return rec, err
	}
	if int64(len(raw)) > maxVaultEntryBytes {
		return rec, fmt.Errorf("entry %q exceeds the %d byte limit", f.Name, maxVaultEntryBytes)
	}
	content := string(raw)

	// Split off the YAML frontmatter delimited by the leading "---\n ... \n---".
	if !strings.HasPrefix(content, "---\n") {
		return rec, fmt.Errorf("missing frontmatter")
	}
	rest := content[len("---\n"):]
	end := strings.Index(rest, "\n---\n")
	if end < 0 {
		return rec, fmt.Errorf("unterminated frontmatter")
	}
	frontmatter := rest[:end]
	body := rest[end+len("\n---\n"):]

	for _, line := range strings.Split(frontmatter, "\n") {
		idx := strings.Index(line, ":")
		if idx < 0 {
			continue
		}
		key := strings.TrimSpace(line[:idx])
		val := strings.TrimSpace(line[idx+1:])
		// revision and updated_at are in the archive for the reader; a restore
		// starts a new history, so they are not read back.
		switch key {
		case "id":
			rec.ID = parseFrontmatterScalar(val)
		case "tenant":
			rec.Tenant = parseFrontmatterScalar(val)
		case "agent_id":
			rec.AgentID = parseFrontmatterScalar(val)
		case "created_at":
			rec.CreatedAt = parseFrontmatterScalar(val)
		case "created_at_state":
			rec.CreatedAtState = parseFrontmatterScalar(val)
		case "namespace":
			rec.Namespace = parseFrontmatterScalar(val)
		case "record_kind":
			rec.RecordKind = parseFrontmatterScalar(val)
		case "tags":
			rec.Tags = parseFrontmatterTags(val)
		case "embedding_model":
			rec.EmbeddingModel = parseFrontmatterScalar(val)
		case "embedding":
			// A value that is not a flat number array is dropped whole: a
			// failed decode still leaves the elements it got through, and a
			// partial vector must not be stored as if it were the record's.
			// Preflight then rejects a textless record without a usable vector.
			if err := json.Unmarshal([]byte(val), &rec.Embedding); err != nil {
				rec.Embedding = nil
			}
		}
	}

	// The text is everything up to the metadata block the exporter generated,
	// byte for byte; see splitVaultBody for how that block is found.
	text, metaJSON, _ := splitVaultBody(body)
	rec.Text = text
	if metaJSON != "" {
		if m, ok := decodeMetadataObject(metaJSON); ok {
			rec.Metadata = m
		}
	}

	return rec, nil
}

// ---------------------------------------------------------------------------
// /agents — method dispatcher
// GET    → handleListAgents  (returns distinct agents seen in last 7 days)
// DELETE → handleDeleteAgent (removes usage events for one agent)
// ---------------------------------------------------------------------------

func (s *Server) handleAgents(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodOptions:
		handleCORSPreflight(w, r)
	case http.MethodGet:
		s.handleListAgents(w, r)
	case http.MethodDelete:
		s.handleDeleteAgent(w, r)
	default:
		setCORSHeaders(w)
		jsonError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// ---------------------------------------------------------------------------
// GET /agents?tenant_id=...
// Returns distinct agent_ids seen in usage_events over the last 7 days.
// Rows with NULL agent_id are reported as "unspecified".
// last_seen_at is emitted as ISO-8601 with a Z suffix so JS always parses it
// as UTC regardless of the client's local timezone.
// ---------------------------------------------------------------------------

func (s *Server) handleListAgents(w http.ResponseWriter, r *http.Request) {
	// CORS preflight is handled by the dispatcher; guard against direct calls.
	if handleCORSPreflight(w, r) {
		return
	}

	tenantID := r.URL.Query().Get("tenant_id")
	if tenantID == "" || !validID.MatchString(tenantID) {
		jsonError(w, "missing or invalid tenant_id", http.StatusBadRequest)
		return
	}

	// Same auth paths as the vault handlers (see resolveVaultCaller).
	if _, ok := s.resolveVaultCaller(w, r, tenantID); !ok {
		return
	}

	ctx := r.Context()
	crossAgent := crossAgentEnabled(s.config)

	// Lookback window. Was hardcoded to 7 days, which left the dashboard's
	// "last 7 days" label as the only possible view. days=0 means all time.
	days, err := parseAgentDays(r.URL.Query().Get("days"))
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}

	// strftime with '%Y-%m-%dT%H:%M:%SZ' emits ISO-8601 UTC so the JS client
	// parses the timestamp unambiguously regardless of local timezone.
	//
	// The window is interpolated as a SQLite modifier string rather than bound
	// as a parameter because datetime('now', ?) with a bound value is not
	// usable here -- SQLite treats the modifier as a literal. parseAgentDays
	// therefore returns an int from a fixed allowlist, never caller text, so
	// nothing user-controlled reaches the statement. tenant_id stays bound.
	window := "AND created_at >= datetime('now', '-" + strconv.Itoa(days) + " days')"
	if days == 0 {
		window = "" // all time
	}
	query := `
		SELECT
			COALESCE(agent_id, 'unspecified')                        AS agent_id,
			strftime('%Y-%m-%dT%H:%M:%SZ', MAX(created_at))         AS last_seen_at,
			COUNT(*)                                                  AS events
		FROM usage_events
		WHERE tenant_id = ?
		  ` + window + `
		GROUP BY agent_id
		ORDER BY last_seen_at DESC
	`

	rows, err := s.db.QueryContext(ctx, query, tenantID)
	if err != nil {
		log.Printf("agents query error tenant=%s: %v", tenantID, err)
		jsonError(w, "database error", http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	type agentRow struct {
		AgentID    string `json:"agent_id"`
		LastSeenAt string `json:"last_seen_at"`
		Events     int64  `json:"events"`

		// Phase 7 (cooperative) corpus controls — populated only when the flag
		// is on, so the dashboard can render toggle/name/note. Omitted when off.
		Isolated    bool   `json:"isolated,omitempty"`
		DisplayName string `json:"display_name,omitempty"`
		Note        string `json:"note,omitempty"`
	}

	agents := make([]agentRow, 0)
	for rows.Next() {
		var a agentRow
		if err := rows.Scan(&a.AgentID, &a.LastSeenAt, &a.Events); err != nil {
			log.Printf("agents scan error tenant=%s: %v", tenantID, err)
			continue
		}
		if crossAgent && a.AgentID != "" && a.AgentID != "unspecified" {
			st := getAgentSettings(ctx, s.rdb, tenantID, a.AgentID)
			a.Isolated, a.DisplayName, a.Note = st.Isolated, st.DisplayName, st.Note
		}
		agents = append(agents, a)
	}
	if err := rows.Err(); err != nil {
		log.Printf("agents rows error tenant=%s: %v", tenantID, err)
		jsonError(w, "database error", http.StatusInternalServerError)
		return
	}

	// visibility_enabled lets the dashboard gate the per-agent isolation
	// controls so it never renders a toggle that would silently no-op / 404
	// when the feature is off. Honest UI: no control unless enforcement is live.
	respondJSON(w, map[string]interface{}{
		"agents":             agents,
		"visibility_enabled": crossAgent,
		"days":               days,
	})
}

// ---------------------------------------------------------------------------
// DELETE /agents?tenant_id=<uuid>&agent_id=<string>
// Removes usage events for the given agent within the tenant and records the
// removal in the audit log. "unspecified" maps to usage rows with a NULL agent.
// ---------------------------------------------------------------------------

func (s *Server) handleDeleteAgent(w http.ResponseWriter, r *http.Request) {
	// CORS preflight is handled by the dispatcher; guard against direct calls.
	if handleCORSPreflight(w, r) {
		return
	}

	tenantID := r.URL.Query().Get("tenant_id")
	agentID := r.URL.Query().Get("agent_id")

	if tenantID == "" || !validID.MatchString(tenantID) {
		setCORSHeaders(w)
		jsonError(w, "missing or invalid tenant_id", http.StatusBadRequest)
		return
	}
	// agent_id must be non-empty; "unspecified" is accepted as a sentinel.
	if agentID == "" {
		setCORSHeaders(w)
		jsonError(w, "missing agent_id", http.StatusBadRequest)
		return
	}
	// Validate charset for all values except the sentinel.
	if agentID != "unspecified" && !validID.MatchString(agentID) {
		setCORSHeaders(w)
		jsonError(w, "invalid agent_id", http.StatusBadRequest)
		return
	}

	actor, ok := s.resolveVaultCaller(w, r, tenantID)
	if !ok {
		return
	}

	ctx := r.Context()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		log.Printf("delete agent begin tx error tenant=%s agent=%s: %v", tenantID, agentID, err)
		jsonError(w, "database error", http.StatusInternalServerError)
		return
	}
	defer tx.Rollback() //nolint:errcheck

	usageAgent := nullableString(agentID)
	if agentID == "unspecified" {
		usageAgent = nil
	}
	usageResult, err := tx.ExecContext(ctx,
		`DELETE FROM usage_events WHERE tenant_id = ? AND agent_id IS ?`, tenantID, usageAgent)
	if err != nil {
		log.Printf("delete agent exec error tenant=%s agent=%s: %v", tenantID, agentID, err)
		jsonError(w, "database error", http.StatusInternalServerError)
		return
	}
	usageDeleted, _ := usageResult.RowsAffected()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO audit_log (tenant_id, actor, action, resource, ip_address, user_agent, success, details, agent_id)
		 VALUES (?, ?, 'agent.usage_delete', ?, ?, ?, 1, ?, ?)`,
		tenantID, actor, "agent:"+agentID, nullableString(clientIP(r)), auditUserAgent(r),
		fmt.Sprintf("usage_events_deleted=%d", usageDeleted), usageAgent); err != nil {
		log.Printf("delete agent audit error tenant=%s agent=%s: %v", tenantID, agentID, err)
		jsonError(w, "database error", http.StatusInternalServerError)
		return
	}
	if err := tx.Commit(); err != nil {
		log.Printf("delete agent commit error tenant=%s agent=%s: %v", tenantID, agentID, err)
		jsonError(w, "database error", http.StatusInternalServerError)
		return
	}

	log.Printf("delete agent tenant=%s agent=%s usage_events=%d", tenantID, agentID, usageDeleted)

	respondJSON(w, map[string]interface{}{
		"removed":              true,
		"usage_events_deleted": usageDeleted,
		"audit_log_deleted":    0, // retained for existing clients
	})
}

// agentDaysAllowed is the set of lookback windows GET /agents accepts.
//
// An allowlist rather than a numeric range because the value is interpolated
// into a SQLite datetime modifier (see handleAgents): keeping it to known-good
// integers means no caller-supplied text can reach the statement, and it also
// stops an unbounded window from turning the query into a full-table scan on a
// large usage_events table. 0 = all time.
var agentDaysAllowed = map[int]bool{0: true, 1: true, 7: true, 30: true, 90: true, 365: true}

// parseAgentDays validates the ?days= parameter. Empty means the historical
// default of 7, so existing callers are unaffected.
func parseAgentDays(raw string) (int, error) {
	if raw == "" {
		return 7, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || !agentDaysAllowed[n] {
		return 0, fmt.Errorf("invalid days (allowed: 0 for all time, 1, 7, 30, 90, 365)")
	}
	return n, nil
}
