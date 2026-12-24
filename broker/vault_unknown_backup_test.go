package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func testJSON(t *testing.T, v interface{}) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func parseExportedEntry(t *testing.T, name, md string) vaultRecord {
	t.Helper()
	rec, err := parseVaultMarkdown(entryAsZipFile(t, name, []byte(md)))
	if err != nil {
		t.Fatalf("parse exported %s: %v", name, err)
	}
	return rec
}

// retenantArchive rewrites only the tenant fields, so a backup can be restored
// into an isolated fresh tenant the way the cutover rehearsal will.
func retenantArchive(files map[string]string, from, to string) map[string]string {
	out := make(map[string]string, len(files))
	for name, content := range files {
		switch {
		case name == vaultManifestName:
			content = strings.ReplaceAll(content, `"tenant":"`+from+`"`, `"tenant":"`+to+`"`)
			content = strings.ReplaceAll(content, `"tenant": "`+from+`"`, `"tenant": "`+to+`"`)
		case strings.HasSuffix(name, ".md"):
			content = strings.ReplaceAll(content, "tenant: "+from+"\n", "tenant: "+to+"\n")
		}
		out[name] = content
	}
	return out
}

func storedMetadata(t *testing.T, fields map[string]string) map[string]interface{} {
	t.Helper()
	var meta map[string]interface{}
	if err := json.Unmarshal([]byte(fields["metadata"]), &meta); err != nil {
		t.Fatalf("stored metadata is not JSON: %v", err)
	}
	return meta
}

func addRecallTenant(t *testing.T, f *recallFixture, tenant string) {
	t.Helper()
	if _, err := f.s.db.Exec(
		`INSERT OR IGNORE INTO tenants (id, name, email) VALUES (?, ?, ?)`,
		tenant, tenant, tenant+"@example.test"); err != nil {
		t.Fatal(err)
	}
}

// The importer's explicit-known marker must be able to replace an unknown
// timestamp, while the marker itself is never exposed as a stored state.
func TestVaultExplicitKnownTimestampCorrectsUnknown(t *testing.T) {
	ctx := context.Background()
	rdb := newTestRedis(t)
	const id = "correction-doc"
	if err := storeVec(ctx, rdb, "t1", storedVector{
		ID: id, Text: "body", Embedding: []float32{1, 0}, Metadata: json.RawMessage(`{}`),
		CreatedAtState: "unknown",
	}); err != nil {
		t.Fatal(err)
	}
	if err := storeVec(ctx, rdb, "t1", storedVector{
		ID: id, Text: "body", Embedding: []float32{1, 0}, Metadata: json.RawMessage(`{}`),
		CreatedAt: "2024-01-01T00:00:00Z", CreatedAtState: "known",
	}); err != nil {
		t.Fatal(err)
	}
	fields := rdb.HGetAll(ctx, vecKey("t1", id)).Val()
	if fields["created_at"] != "2024-01-01T00:00:00Z" || fields["created_at_state"] != "" {
		t.Fatalf("corrected time = %q state = %q", fields["created_at"], fields["created_at_state"])
	}
}

// An old client updating a record does not send created_at_state. If the record
// was imported with an explicit unknown creation time, that state must survive
// the update; otherwise the empty created_at becomes ambiguous and the next
// backup cannot be restored.
func TestVaultUnknownTimeSurvivesOldClientStoreUpdateAndRestore(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	const tenant, id = "t1", "legacy-unknown-001"
	const original, updated = "original unknown body", "updated unknown body"

	status, resp := importArchiveRaw(t, f.s, tenant, map[string]string{
		"unknown.md": unknownTestDoc(vaultMarkdownDoc{
			ID: id, AgentID: "agent-1", CreatedAtState: "unknown",
			Tags: []string{"synthetic"}, Text: original,
		}),
	})
	if status != 200 || resp["stored"] != float64(1) {
		t.Fatalf("seed import status=%d response=%v", status, resp)
	}

	// f.store is the ordinary /store path and sends no created_at_state.
	f.store(t, id, updated, "agent-1", []string{"synthetic"}, 1)

	fields := f.s.rdb.HGetAll(ctx, vecKey(tenant, id)).Val()
	if fields["created_at"] != "" || fields["created_at_state"] != "unknown" {
		t.Fatalf("old-client update lost unknown state: created_at=%q state=%q",
			fields["created_at"], fields["created_at_state"])
	}
	if fields["text"] != updated {
		t.Fatalf("updated body = %q", fields["text"])
	}
	if record := memoryRecordFromFields(id, "active", fields); record.CreatedAt != "" || record.CreatedAtState != "unknown" {
		t.Fatalf("memory/get record time = %q state = %q", record.CreatedAt, record.CreatedAtState)
	}

	history := f.s.rdb.LRange(ctx, memoryVersionsKey(tenant, id), 0, -1).Val()
	if len(history) != 1 {
		t.Fatalf("history length = %d, want 1", len(history))
	}
	var previous map[string]string
	if err := json.Unmarshal([]byte(history[0]), &previous); err != nil {
		t.Fatalf("decode history: %v", err)
	}
	if previous["text"] != original || previous["created_at"] != "" || previous["created_at_state"] != "unknown" {
		t.Fatalf("previous revision lost provenance: %+v", previous)
	}

	manifest, err := buildManifest(ctx, f.s.rdb, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if manifest["unknown_created_at"] != 1 {
		t.Fatalf("manifest unknown_created_at = %v, want 1", manifest["unknown_created_at"])
	}
	items, err := recentAgentMemories(ctx, f.s.rdb, tenant, "agent-1", 10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, item := range items {
		if item.ID == id {
			found = true
			if item.CreatedAt != "" || item.CreatedAtState != "unknown" {
				t.Fatalf("agent context time = %q state = %q", item.CreatedAt, item.CreatedAtState)
			}
		}
	}
	if !found {
		t.Fatal("agent context omitted the unknown-time record")
	}

	files := exportVault(t, f.s, tenant)
	rec := parseExportedEntry(t, id+".md", files[id+".md"])
	if rec.ID != id || rec.Text != updated || rec.CreatedAt != "" || rec.CreatedAtState != "unknown" {
		t.Fatalf("exported record = %+v", rec)
	}

	// A restored copy must carry the same explicit unknown state, not a date.
	addRecallTenant(t, f, "t2")
	status, resp = importArchiveRaw(t, f.s, "t2", retenantArchive(files, tenant, "t2"))
	if status != 200 || resp["stored"] != float64(1) || resp["failed"] != float64(0) {
		t.Fatalf("restore status=%d response=%v", status, resp)
	}
	restored := f.s.rdb.HGetAll(ctx, vecKey("t2", id)).Val()
	if restored["created_at"] != "" || restored["created_at_state"] != "unknown" || restored["text"] != updated {
		t.Fatalf("restored record = %+v", restored)
	}
}

// The export/import path must preserve a legacy ID, byte-exact body and the
// caller's provenance metadata. It must not rewrite an unknown time to the
// import time, and it must keep the source provenance attached to the target
// ID, including the Qdrant payload's source_id.
func TestVaultBackupRestorePreservesExactContentIDsAndProvenance(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	const tenant = "t1"
	const unknownID, knownID = "legacy.agent-a_memory-001", "legacy.agent-b_note-002"
	unknownBody := "  first line  \r\n## Metadata\r\n\r\n```json\r\n{\"not\":\"trailer\"}\r\n```\r\n\r\nlast line  \n"
	knownBody := "known body with trailing spaces  \n\n"
	unknownMeta := map[string]interface{}{
		"source_id":            "agent-a:memory:001",
		"source_scheme":        "legacy_redis_longterm",
		"source_path":          "Agent A/Note One.md",
		"source_body_sha256":   "30da648d811de3624d284e010bf27d7bbba4de25b28a4dca57d9409f4ad161f2",
		"created_at_raw":       "",
		"created_at_semantics": "unknown",
	}
	knownMeta := map[string]interface{}{
		"source_id":     "agent-b:note:002",
		"source_scheme": "legacy_vault",
		"source_path":   "Agent B/Note Two.md",
	}
	entries := map[string]string{
		"unknown.md": vaultMarkdownDoc{
			ID: unknownID, Tenant: tenant, AgentID: "agent-a", CreatedAtState: "unknown",
			Tags: []string{"legacy", "fact"}, Text: unknownBody,
			MetaJSON: testJSON(t, unknownMeta),
		}.render(),
		"known.md": vaultMarkdownDoc{
			ID: knownID, Tenant: tenant, AgentID: "agent-b", CreatedAt: "2024-01-01T00:00:00Z",
			Tags: []string{"legacy"}, Text: knownBody,
			MetaJSON: testJSON(t, knownMeta),
		}.render(),
	}
	status, resp := importArchiveRaw(t, f.s, tenant, entries)
	if status != 200 || resp["stored"] != float64(2) || resp["imported"] != float64(2) ||
		resp["indexed"] != float64(2) || resp["failed"] != float64(0) {
		t.Fatalf("import status=%d response=%v", status, resp)
	}

	checkStored := func(id, body, state, createdAt string, wantMeta map[string]interface{}) {
		t.Helper()
		fields := f.s.rdb.HGetAll(ctx, vecKey(tenant, id)).Val()
		if fields["text"] != body || fields["created_at"] != createdAt || fields["created_at_state"] != state {
			t.Fatalf("%s stored text/time = %q/%q/%q", id, fields["text"], fields["created_at"], fields["created_at_state"])
		}
		if got := storedMetadata(t, fields); !reflect.DeepEqual(got, wantMeta) {
			t.Fatalf("%s stored metadata = %#v, want %#v", id, got, wantMeta)
		}
	}
	checkStored(unknownID, unknownBody, "unknown", "", unknownMeta)
	checkStored(knownID, knownBody, "", "2024-01-01T00:00:00Z", knownMeta)

	f.mu.Lock()
	seen := map[string]bool{}
	for _, point := range f.points {
		if source, ok := point.Payload["source_id"].(string); ok {
			if source == unknownID || source == knownID {
				seen[source] = true
			}
		}
	}
	f.mu.Unlock()
	if !seen[unknownID] || !seen[knownID] {
		t.Fatalf("Qdrant payload source_id missing: %v", seen)
	}

	files := exportVault(t, f.s, tenant)
	_, rows := vaultManifestOf(t, files)
	if len(rows) != 2 {
		t.Fatalf("manifest rows = %d, want 2", len(rows))
	}
	rowByID := map[string]vaultManifestEntry{}
	for _, row := range rows {
		rowByID[row.ID] = row
	}
	if row := rowByID[unknownID]; row.CreatedAtState != "unknown" ||
		row.TextSHA256 != sha256Hex(unknownBody) || row.TextBytes != len(unknownBody) {
		t.Fatalf("unknown manifest row = %+v", row)
	}
	if row := rowByID[knownID]; row.CreatedAtState != "" || row.TextSHA256 != sha256Hex(knownBody) {
		t.Fatalf("known manifest row = %+v", row)
	}
	if rec := parseExportedEntry(t, unknownID+".md", files[unknownID+".md"]); rec.Text != unknownBody ||
		rec.ID != unknownID || rec.CreatedAt != "" || rec.CreatedAtState != "unknown" {
		t.Fatalf("unknown export = %+v", rec)
	}
	if rec := parseExportedEntry(t, knownID+".md", files[knownID+".md"]); rec.Text != knownBody ||
		rec.ID != knownID || rec.CreatedAt != "2024-01-01T00:00:00Z" || rec.CreatedAtState != "" {
		t.Fatalf("known export = %+v", rec)
	}

	addRecallTenant(t, f, "t2")
	status, resp = importArchiveRaw(t, f.s, "t2", retenantArchive(files, tenant, "t2"))
	if status != 200 || resp["stored"] != float64(2) || resp["failed"] != float64(0) {
		t.Fatalf("restore status=%d response=%v", status, resp)
	}
	checkStored2 := func(id, body, state, createdAt string, wantMeta map[string]interface{}) {
		t.Helper()
		fields := f.s.rdb.HGetAll(ctx, vecKey("t2", id)).Val()
		if fields["text"] != body || fields["created_at"] != createdAt || fields["created_at_state"] != state {
			t.Fatalf("%s restored text/time = %q/%q/%q", id, fields["text"], fields["created_at"], fields["created_at_state"])
		}
		if got := storedMetadata(t, fields); !reflect.DeepEqual(got, wantMeta) {
			t.Fatalf("%s restored metadata = %#v, want %#v", id, got, wantMeta)
		}
	}
	checkStored2(unknownID, unknownBody, "unknown", "", unknownMeta)
	checkStored2(knownID, knownBody, "", "2024-01-01T00:00:00Z", knownMeta)

	if rec := parseExportedEntry(t, unknownID+".md", exportVault(t, f.s, "t2")[unknownID+".md"]); rec.Text != unknownBody ||
		rec.CreatedAt != "" || rec.CreatedAtState != "unknown" {
		t.Fatalf("re-exported unknown = %+v", rec)
	}
}

// A version-1 archive (no manifest, no created_at_state) remains readable. The
// known timestamp is preserved, and the record can be backed up and restored
// with an empty state, exactly as an old client expects.
func TestVaultVersion1ArchiveBackupRestoreWithOldClient(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	const tenant = "t1"
	const id = "007"
	body := "an older export\nwith two lines"
	md := "---\nid: 007\ntenant: t1\nagent_id: unspecified\ncreated_at: 2026-01-02T03:04:05Z\ntags: [fact, 123]\n---\n\n" +
		body + "\n\n## Metadata\n\n```json\n{\n  \"source\": \"legacy\"\n}\n```\n"
	status, resp := importArchiveRaw(t, f.s, tenant, map[string]string{"007.md": md})
	if status != 200 || resp["stored"] != float64(1) || resp["failed"] != float64(0) {
		t.Fatalf("version-1 import status=%d response=%v", status, resp)
	}
	fields := f.s.rdb.HGetAll(ctx, vecKey(tenant, id)).Val()
	if fields["created_at"] != "2026-01-02T03:04:05Z" || fields["created_at_state"] != "" ||
		fields["text"] != body || fields["agent_id"] != "" {
		t.Fatalf("version-1 stored fields = %+v", fields)
	}
	files := exportVault(t, f.s, tenant)
	rec := parseExportedEntry(t, id+".md", files[id+".md"])
	if rec.ID != id || rec.Text != body || rec.CreatedAt != "2026-01-02T03:04:05Z" || rec.CreatedAtState != "" ||
		strings.Join(rec.Tags, ",") != "fact,123" || rec.Metadata["source"] != "legacy" {
		t.Fatalf("version-1 export = %+v", rec)
	}
	addRecallTenant(t, f, "t2")
	status, resp = importArchiveRaw(t, f.s, "t2", retenantArchive(files, tenant, "t2"))
	if status != 200 || resp["stored"] != float64(1) || resp["failed"] != float64(0) {
		t.Fatalf("version-1 restore status=%d response=%v", status, resp)
	}
	if restored := f.s.rdb.HGetAll(ctx, vecKey("t2", id)).Val(); restored["text"] != body ||
		restored["created_at"] != "2026-01-02T03:04:05Z" || restored["created_at_state"] != "" {
		t.Fatalf("version-1 restored fields = %+v", restored)
	}
}

// The ordinary old-client /store path still creates a known timestamp; the new
// state field is optional and does not alter what existing clients send or
// receive. The resulting backup restores with the same timestamp.
func TestVaultOldClientStoreExportRestoreKeepsKnownTime(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	const tenant, id = "t1", "old-client-known-001"
	const body = "old client body"
	f.store(t, id, body, "old-client", []string{"legacy"}, 1)

	fields := f.s.rdb.HGetAll(ctx, vecKey(tenant, id)).Val()
	if fields["created_at"] == "" || fields["created_at_state"] != "" {
		t.Fatalf("old-client store time = %q state = %q", fields["created_at"], fields["created_at_state"])
	}
	createdAt := fields["created_at"]
	files := exportVault(t, f.s, tenant)
	rec := parseExportedEntry(t, id+".md", files[id+".md"])
	if rec.Text != body || rec.CreatedAt != createdAt || rec.CreatedAtState != "" {
		t.Fatalf("old-client export = %+v", rec)
	}
	addRecallTenant(t, f, "t2")
	status, resp := importArchiveRaw(t, f.s, "t2", retenantArchive(files, tenant, "t2"))
	if status != 200 || resp["stored"] != float64(1) || resp["failed"] != float64(0) {
		t.Fatalf("old-client restore status=%d response=%v", status, resp)
	}
	if restored := f.s.rdb.HGetAll(ctx, vecKey("t2", id)).Val(); restored["text"] != body ||
		restored["created_at"] != createdAt || restored["created_at_state"] != "" {
		t.Fatalf("old-client restored fields = %+v", restored)
	}
}

// The semantic-index hash must remain byte-identical for records that do not
// carry the new state, or an upgrade would invalidate every existing Qdrant
// point until the background worker reindexed it.
func TestSemanticRevisionKeepsLegacyHashForKnownRecords(t *testing.T) {
	data := map[string]string{
		"index_revision": "ir", "revision": "3", "embedding": "[1,0]",
		"embedding_model": "fixture", "agent_id": "agent-1", "tags": `["fact"]`,
		"text": "known body", "metadata": `{"k":"v"}`, "created_at": "2024-01-01T00:00:00Z",
	}
	legacy := []string{
		data["index_revision"], data["revision"], data["embedding"], data["embedding_model"],
		data["agent_id"], data["tags"], data["text"], data["metadata"], data["created_at"],
	}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("%x", sha256.Sum256(raw))
	if got := semanticRevision(data); got != want {
		t.Fatalf("legacy semantic hash = %s, want %s", got, want)
	}
	data["created_at_state"] = "unknown"
	if got := semanticRevision(data); got == want {
		t.Fatal("unknown state did not change the semantic hash")
	}
}

// A record explicitly marked as having an unknown creation time is counted but
// never becomes a candidate. A record with neither a readable creation time nor
// that marker still fails the scan.
func TestScanActivationsCountsUnknownTimeRecord(t *testing.T) {
	ctx := context.Background()
	rdb := newTestRedis(t)
	if err := storeVec(ctx, rdb, "t1", storedVector{
		ID: "known", Text: "known body", Embedding: []float32{1, 0},
		Metadata: json.RawMessage(`{}`), CreatedAt: "2024-01-01T00:00:00Z",
	}); err != nil {
		t.Fatal(err)
	}
	if err := storeVec(ctx, rdb, "t1", storedVector{
		ID: "unknown", Text: "unknown body", Embedding: []float32{1, 0},
		Metadata: json.RawMessage(`{}`), CreatedAtState: "unknown",
	}); err != nil {
		t.Fatal(err)
	}
	h, pop, err := scanActivations(ctx, rdb, "t1", 10)
	if err != nil || pop != (rankPopulation{dated: 1, undated: 1}) || len(h) != 1 || h[0].docID != "known" {
		t.Fatalf("candidates %v, population %+v, error %v; want only the known record ranked", h, pop, err)
	}
	if err := rdb.HDel(ctx, vecKey("t1", "unknown"), "created_at_state").Err(); err != nil {
		t.Fatal(err)
	}
	_, _, err = scanActivations(ctx, rdb, "t1", 10)
	if err == nil || !strings.Contains(err.Error(), "active record unknown has missing or unreadable fields") {
		t.Fatalf("scan error = %v, want the unmarked record rejected", err)
	}
}

// A retry after the 202 index-failure response must repair the projection even
// though the record is already active. It must not rewrite history or charge
// the corpus a second time.
func TestVaultImportRetryRepairsIndexWhileMembershipPresent(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	const tenant, id = "t1", "active-index-repair"
	doc := unknownTestDoc(vaultMarkdownDoc{
		ID: id, AgentID: "agent-1", CreatedAtState: "unknown",
		Tags: []string{"synthetic"}, Text: "active index repair body",
	})
	archive := map[string]string{"active.md": doc}

	f.fail.Store(true)
	status, first := importArchiveRaw(t, f.s, tenant, archive)
	if status != http.StatusAccepted || first["stored"] != float64(1) ||
		first["imported"] != float64(0) || first["index_failed"] != float64(1) {
		t.Fatalf("first import status=%d response=%v", status, first)
	}
	if !f.s.rdb.SIsMember(ctx, vecSetKey(tenant), id).Val() {
		t.Fatal("first import did not leave the record active")
	}
	historyBefore := f.s.rdb.LRange(ctx, memoryVersionsKey(tenant, id), 0, -1).Val()
	var usageBefore int
	if err := f.s.db.QueryRow(`SELECT COALESCE(SUM(vectors_stored),0) FROM usage_events WHERE tenant_id=? AND event_type='store'`, tenant).Scan(&usageBefore); err != nil {
		t.Fatal(err)
	}

	f.fail.Store(false)
	status2, second := importArchiveRaw(t, f.s, tenant, archive)
	if status2 != http.StatusOK || second["stored"] != float64(0) ||
		second["imported"] != float64(0) || second["skipped"] != float64(1) ||
		second["repaired"] != float64(1) || second["index_failed"] != float64(0) {
		t.Fatalf("retry import status=%d response=%v", status2, second)
	}
	if got := f.s.rdb.LRange(ctx, memoryVersionsKey(tenant, id), 0, -1).Val(); !reflect.DeepEqual(got, historyBefore) {
		t.Fatalf("retry changed history: before=%v after=%v", historyBefore, got)
	}
	var usageAfter int
	if err := f.s.db.QueryRow(`SELECT COALESCE(SUM(vectors_stored),0) FROM usage_events WHERE tenant_id=? AND event_type='store'`, tenant).Scan(&usageAfter); err != nil {
		t.Fatal(err)
	}
	if usageAfter != usageBefore {
		t.Fatalf("retry charged %d vectors, want unchanged %d", usageAfter, usageBefore)
	}
	f.mu.Lock()
	projected := false
	for _, point := range f.points {
		if point.Payload["source_id"] == id {
			projected = true
		}
	}
	f.mu.Unlock()
	if !projected {
		t.Fatal("retry did not project the Qdrant point")
	}
}

// A legacy Redis record with no created_at must export as explicitly unknown;
// otherwise the broker's own backup fails the next import preflight.
func TestVaultExportLegacyMissingTimestampIsRestorable(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	const tenant, id = "t1", "legacy-no-time"
	const body = "legacy record with no creation time"
	if err := f.s.rdb.HSet(ctx, vecKey(tenant, id), map[string]interface{}{
		"text": body, "metadata": `{}`, "embedding": "[1,0]",
	}).Err(); err != nil {
		t.Fatal(err)
	}
	if err := f.s.rdb.SAdd(ctx, vecSetKey(tenant), id).Err(); err != nil {
		t.Fatal(err)
	}
	files := exportVault(t, f.s, tenant)
	rec := parseExportedEntry(t, id+".md", files[id+".md"])
	if rec.ID != id || rec.Text != body || rec.CreatedAt != "" || rec.CreatedAtState != "unknown" {
		t.Fatalf("legacy export = %+v", rec)
	}
	header, _ := vaultManifestOf(t, files)
	if header.UnknownCreatedAt != 1 {
		t.Fatalf("manifest unknown count = %d, want 1", header.UnknownCreatedAt)
	}
	addRecallTenant(t, f, "t2")
	status, resp := importArchiveRaw(t, f.s, "t2", retenantArchive(files, tenant, "t2"))
	if status != http.StatusOK || resp["stored"] != float64(1) || resp["failed"] != float64(0) {
		t.Fatalf("legacy restore status=%d response=%v", status, resp)
	}
	restored := f.s.rdb.HGetAll(ctx, vecKey("t2", id)).Val()
	if restored["text"] != body || restored["created_at"] != "" || restored["created_at_state"] != "unknown" {
		t.Fatalf("legacy restored fields = %+v", restored)
	}
}

// An explicit known archive timestamp is content: a replay with a different
// date must update it, while ordinary /store replay keeps preserving the
// original date.
func TestVaultExplicitKnownTimestampUpdatesKnownReplay(t *testing.T) {
	ctx := context.Background()
	rdb := newTestRedis(t)
	const id = "known-replay"
	store := func(createdAt string, state string) {
		t.Helper()
		if err := storeVec(ctx, rdb, "t1", storedVector{
			ID: id, Text: "same body", Embedding: []float32{1, 0},
			Metadata: json.RawMessage(`{}`), CreatedAt: createdAt, CreatedAtState: state,
		}); err != nil {
			t.Fatal(err)
		}
	}
	store("2024-01-01T00:00:00Z", "")
	store("2025-02-02T00:00:00Z", "known")
	fields := rdb.HGetAll(ctx, vecKey("t1", id)).Val()
	if fields["created_at"] != "2025-02-02T00:00:00Z" || fields["revision"] != "2" {
		t.Fatalf("updated known record = %+v", fields)
	}
	if n := rdb.LLen(ctx, memoryVersionsKey("t1", id)).Val(); n != 1 {
		t.Fatalf("history entries = %d, want 1", n)
	}
}

// The restore record cap is configurable so a broker export larger than the
// default can be restored by an operator who raises the limit.
func TestVaultImportUsesConfiguredRecordLimit(t *testing.T) {
	f := newRecallFixture(t)
	f.s.config.Server.VaultImportRecordLimit = 1
	entry := func(id string) string {
		return unknownTestDoc(vaultMarkdownDoc{ID: id, CreatedAt: "2024-01-01T00:00:00Z", Text: "body " + id})
	}
	status, resp := importArchiveRaw(t, f.s, "t1", map[string]string{"a.md": entry("a"), "b.md": entry("b")})
	if status != http.StatusRequestEntityTooLarge || resp["limit_reached"] != true {
		t.Fatalf("status=%d response=%v", status, resp)
	}
}

// A stale active-set membership without a hash must not be reported as a
// repaired record; the archive content must be restored.
func TestVaultImportRestoresDanglingActiveMembership(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	const tenant, id = "t1", "dangling-member"
	if err := f.s.rdb.SAdd(ctx, vecSetKey(tenant), id).Err(); err != nil {
		t.Fatal(err)
	}
	status, resp := importArchiveRaw(t, f.s, tenant, map[string]string{
		"dangling.md": unknownTestDoc(vaultMarkdownDoc{
			ID: id, CreatedAt: "2024-01-01T00:00:00Z", Text: "restored despite dangling membership",
		}),
	})
	if status != http.StatusOK || resp["stored"] != float64(1) || resp["imported"] != float64(1) ||
		resp["skipped"] != float64(0) || resp["repaired"] != float64(0) {
		t.Fatalf("status=%d response=%v", status, resp)
	}
	fields := f.s.rdb.HGetAll(ctx, vecKey(tenant, id)).Val()
	if fields["text"] != "restored despite dangling membership" {
		t.Fatalf("restored fields = %+v", fields)
	}
}

// A broker-generated empty backup is valid and restores as a no-op.
func TestVaultEmptyArchiveRestoresAsNoOp(t *testing.T) {
	f := newRecallFixture(t)
	status, resp := importArchiveRaw(t, f.s, "t1", map[string]string{
		"manifest.json": `{"format":"heurchain-vault-export","format_version":2,"count":0,"unknown_created_at":0,"records":[]}`,
	})
	if status != http.StatusOK || resp["stored"] != float64(0) || resp["imported"] != float64(0) ||
		resp["failed"] != float64(0) {
		t.Fatalf("empty archive status=%d response=%v", status, resp)
	}
}

func TestDisplayCreatedAtNormalizesUnixSeconds(t *testing.T) {
	if got := displayCreatedAt("1704067200"); got != "2024-01-01T00:00:00Z" {
		t.Fatalf("legacy seconds displayed as %q", got)
	}
	if got := displayCreatedAt(""); got != "" {
		t.Fatalf("unknown time displayed as %q", got)
	}
}

// A legacy manifest can be large because it lists every record. Header
// inspection must not decode the rows or a valid old backup fails the 1 MiB
// manifest read.
func TestVaultLegacyLargeManifestHeaderRestores(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	const tenant, id = "t1", "legacy-large-manifest"
	rows := make([]string, 0, 50000)
	for i := 0; i < 50000; i++ {
		rows = append(rows, `{"id":"filler","file":"filler.md"}`)
	}
	manifest := `{"format":"heurchain-vault-export","format_version":2,"count":1,"records":[` +
		strings.Join(rows, ",") + `]}`
	if len(manifest) < 1<<20 {
		t.Fatalf("manifest is only %d bytes; it does not exercise the read cap", len(manifest))
	}
	doc := unknownTestDoc(vaultMarkdownDoc{ID: id, CreatedAt: "", CreatedAtState: "", Text: "legacy large manifest"})
	status, resp := importArchiveRaw(t, f.s, tenant, map[string]string{
		"legacy.md": doc, "manifest.json": manifest,
	})
	if status != http.StatusOK || resp["stored"] != float64(1) || resp["failed"] != float64(0) {
		t.Fatalf("large legacy manifest status=%d response=%v", status, resp)
	}
	fields := f.s.rdb.HGetAll(ctx, vecKey(tenant, id)).Val()
	if fields["created_at"] != "" || fields["created_at_state"] != "unknown" {
		t.Fatalf("large legacy record = %+v", fields)
	}
}

// Version-1 archives can contain textless entries whose vector was not
// exported. Restore the readable records and skip the unrecoverable one.
func TestVaultLegacyMixedTextlessEntriesAreSkipped(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	entries := map[string]string{
		"text.md": unknownTestDoc(vaultMarkdownDoc{
			ID: "legacy-text", CreatedAt: "2024-01-01T00:00:00Z", Text: "readable legacy body",
		}),
		"vector-only.md": unknownTestDoc(vaultMarkdownDoc{
			ID: "legacy-vector-only", CreatedAt: "2024-01-01T00:00:00Z",
		}),
	}
	status, resp := importArchiveRaw(t, f.s, "t1", entries)
	if status != http.StatusOK || resp["stored"] != float64(1) || resp["imported"] != float64(1) ||
		resp["skipped"] != float64(1) || resp["failed"] != float64(0) {
		t.Fatalf("mixed legacy status=%d response=%v", status, resp)
	}
	if n := f.s.rdb.Exists(ctx, vecKey("t1", "legacy-vector-only")).Val(); n != 0 {
		t.Fatalf("textless legacy entry was stored: exists=%d", n)
	}
	if got := f.s.rdb.HGet(ctx, vecKey("t1", "legacy-text"), "text").Val(); got != "readable legacy body" {
		t.Fatalf("readable legacy body = %q", got)
	}
}

// Strict input must be enforced during preflight, before any record is stored.
func TestVaultStrictInputPreflightWritesNothing(t *testing.T) {
	f := newRecallFixture(t)
	f.s.config.Embed.StrictInput = true
	status, resp := importArchiveRaw(t, f.s, "t1", map[string]string{
		"large.md": unknownTestDoc(vaultMarkdownDoc{
			ID: "too-large", CreatedAt: "2024-01-01T00:00:00Z",
			Text: strings.Repeat("x", maxEmbedTextBytes+1),
		}),
	})
	if status != http.StatusBadRequest || resp["stored"] != float64(0) || resp["failed"] != float64(1) {
		t.Fatalf("strict input status=%d response=%v", status, resp)
	}
	if n := f.s.rdb.SCard(context.Background(), vecSetKey("t1")).Val(); n != 0 {
		t.Fatalf("strict input wrote %d records", n)
	}
}

func TestDisplayCreatedAtPreservesFractionalSeconds(t *testing.T) {
	if got := displayCreatedAt("2024-01-01T00:00:00.5Z"); got != "2024-01-01T00:00:00.5Z" {
		t.Fatalf("fractional timestamp displayed as %q", got)
	}
}

// A reserialized manifest may put records before the header fields. The header
// must still be read, and the state marker must still be enforced.
func TestVaultReorderedNewManifestStillRejectsAmbiguousTime(t *testing.T) {
	f := newRecallFixture(t)
	manifest := `{"records":[{"id":"filler","file":"filler.md"}],"unknown_created_at":0,"count":2,"format":"heurchain-vault-export"}`
	status, resp := importArchiveRaw(t, f.s, "t1", map[string]string{
		"ambiguous.md":  unknownTestDoc(vaultMarkdownDoc{ID: "ambiguous", CreatedAt: "", CreatedAtState: "", Text: "ambiguous"}),
		"manifest.json": manifest,
	})
	if status != http.StatusBadRequest || resp["stored"] != float64(0) {
		t.Fatalf("reordered manifest status=%d response=%v", status, resp)
	}
}

// An active record with an oversized body and a stored vector is skipped or
// reindexed by import; it must not be blocked by the strict embedding limit.
func TestVaultStrictInputAllowsAlreadyActiveRecord(t *testing.T) {
	f := newRecallFixture(t)
	f.s.config.Embed.StrictInput = true
	const id = "oversized-active"
	body := strings.Repeat("x", maxEmbedTextBytes+1)
	if err := storeVec(context.Background(), f.s.rdb, "t1", storedVector{
		ID: id, Text: body, Embedding: []float32{1, 0},
		Metadata: json.RawMessage(`{}`), CreatedAt: "2024-01-01T00:00:00Z",
	}); err != nil {
		t.Fatal(err)
	}
	status, resp := importArchiveRaw(t, f.s, "t1", map[string]string{
		"active.md": unknownTestDoc(vaultMarkdownDoc{
			ID: id, CreatedAt: "2024-01-01T00:00:00Z", Text: body,
		}),
	})
	if status != http.StatusOK || resp["stored"] != float64(0) || resp["skipped"] != float64(1) {
		t.Fatalf("active oversized status=%d response=%v", status, resp)
	}
}
