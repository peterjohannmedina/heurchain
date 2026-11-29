package main

import (
	"context"
	"encoding/json"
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
