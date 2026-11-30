package main

import (
	"context"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func unknownTestDoc(d vaultMarkdownDoc) string {
	d.Tenant = "t1"
	d.MetaJSON = []byte(`{}`)
	return d.render()
}

func TestVaultMarkdownUnknownTimeRoundTrip(t *testing.T) {
	md := unknownTestDoc(vaultMarkdownDoc{
		ID: "unknown-doc", AgentID: "agent-1", CreatedAt: "", CreatedAtState: "unknown",
		Tags: []string{"synthetic"}, Text: "unknown original body",
	})
	rec, err := parseVaultMarkdown(entryAsZipFile(t, "unknown-doc.md", []byte(md)))
	if err != nil {
		t.Fatal(err)
	}
	if rec.CreatedAt != "" || rec.CreatedAtState != "unknown" {
		t.Fatalf("parsed time = %q state = %q", rec.CreatedAt, rec.CreatedAtState)
	}
	if rec.Text != "unknown original body" {
		t.Fatalf("text = %q", rec.Text)
	}
	createdAt, state, ok := importedCreatedAt(rec, false)
	if !ok || createdAt != "" || state != "unknown" {
		t.Fatalf("importedCreatedAt = %q %q %t", createdAt, state, ok)
	}
}

func TestVaultImportPreservesUnknownTimeBodyAndManifest(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	status, resp := importArchiveRaw(t, f.s, "t1", map[string]string{
		"unknown.md": unknownTestDoc(vaultMarkdownDoc{
			ID: "unknown-doc", AgentID: "agent-1", CreatedAtState: "unknown",
			Tags: []string{"synthetic"}, Text: "unknown original body",
		}),
		"known.md": unknownTestDoc(vaultMarkdownDoc{
			ID: "known-doc", AgentID: "agent-1", CreatedAt: "2026-01-02T03:04:05Z",
			Tags: []string{"synthetic"}, Text: "known original body",
		}),
	})
	if status != http.StatusOK {
		t.Fatalf("status = %d: %v", status, resp)
	}
	if resp["stored"] != float64(2) || resp["imported"] != float64(2) || resp["indexed"] != float64(2) || resp["index_failed"] != float64(0) {
		t.Fatalf("counts = %v", resp)
	}

	field := func(id, name string) string {
		t.Helper()
		v, _ := f.s.rdb.HGet(ctx, vecKey("t1", id), name).Result()
		return v
	}
	if field("unknown-doc", "created_at") != "" || field("unknown-doc", "created_at_state") != "unknown" {
		t.Errorf("unknown time stored as created_at=%q state=%q", field("unknown-doc", "created_at"), field("unknown-doc", "created_at_state"))
	}
	if field("unknown-doc", "text") != "unknown original body" {
		t.Errorf("unknown body = %q", field("unknown-doc", "text"))
	}
	if field("known-doc", "created_at") != "2026-01-02T03:04:05Z" || field("known-doc", "created_at_state") != "" {
		t.Errorf("known time stored as created_at=%q state=%q", field("known-doc", "created_at"), field("known-doc", "created_at_state"))
	}

	files := exportVault(t, f.s, "t1")
	header, rows := vaultManifestOf(t, files)
	if header.Count != 2 || header.UnknownCreatedAt != 1 {
		t.Fatalf("manifest header = %+v", header)
	}
	byID := map[string]vaultManifestEntry{}
	for _, row := range rows {
		byID[row.ID] = row
	}
	if row := byID["unknown-doc"]; row.CreatedAtState != "unknown" || row.TextSHA256 != sha256Hex("unknown original body") || row.TextBytes != len("unknown original body") {
		t.Errorf("unknown manifest row = %+v", row)
	}
	if row := byID["known-doc"]; row.CreatedAtState != "" || row.TextSHA256 != sha256Hex("known original body") {
		t.Errorf("known manifest row = %+v", row)
	}
	md := files["unknown-doc.md"]
	if !strings.Contains(md, "created_at_state: unknown") {
		t.Errorf("export lost unknown state:\n%s", md)
	}
	if body := markdownBody(t, md); body != "unknown original body" {
		t.Errorf("export body = %q", body)
	}
	// No fabricated date in the unknown record's frontmatter.
	front, _, _ := strings.Cut(strings.TrimPrefix(md, "---\n"), "\n---\n")
	if !strings.Contains(front, "created_at: \n") && !strings.Contains(front, "created_at:\n") {
		t.Errorf("unknown record has a non-empty created_at:\n%s", front)
	}

	hits, _ := f.search(t, map[string]interface{}{"text": "unknown original body"})
	found := false
	for _, hit := range hits {
		if hit.ID == "unknown-doc" {
			found = true
			if hit.CreatedAt != "" || hit.CreatedAtState != "unknown" {
				t.Errorf("search result time = %q state = %q", hit.CreatedAt, hit.CreatedAtState)
			}
			if hit.Text != "unknown original body" {
				t.Errorf("search text = %q", hit.Text)
			}
		}
	}
	if !found {
		t.Fatalf("unknown record not returned by search: %+v", hits)
	}
	raw := f.call(t, "/search", map[string]interface{}{"text": "unknown original body"})
	if raw.Code != http.StatusOK {
		t.Fatalf("raw search status = %d: %s", raw.Code, raw.Body.String())
	}
	body := raw.Body.String()
	if strings.Contains(body, `"created_at":""`) {
		t.Fatalf("unknown search result emitted an empty date-time: %s", body)
	}
	if !strings.Contains(body, `"created_at_state":"unknown"`) {
		t.Fatalf("unknown search result omitted created_at_state: %s", body)
	}
}

func TestVaultImportAmbiguousEmptyTimeWritesNothing(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	status, resp := importArchiveRaw(t, f.s, "t1", map[string]string{
		"good.md":      unknownTestDoc(vaultMarkdownDoc{ID: "good", CreatedAt: "2026-01-02T03:04:05Z", Text: "valid"}),
		"ambiguous.md": unknownTestDoc(vaultMarkdownDoc{ID: "ambiguous", CreatedAt: "", CreatedAtState: "", Text: "ambiguous"}),
		// A new manifest signals that missing state is not the legacy case.
		"manifest.json": `{"format":"heurchain-vault-export","format_version":2,"unknown_created_at":0,"count":2,"records":[]}`,
	})
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d: %v", status, resp)
	}
	if n, _ := f.s.rdb.SCard(ctx, vecSetKey("t1")).Result(); n != 0 {
		t.Fatalf("SCARD = %d, want 0", n)
	}
	var usage, audit int
	_ = f.s.db.QueryRow(`SELECT COUNT(*) FROM usage_events WHERE tenant_id='t1'`).Scan(&usage)
	_ = f.s.db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE tenant_id='t1' AND action='vault.import'`).Scan(&audit)
	if usage != 0 || audit != 0 {
		t.Fatalf("writes usage=%d audit=%d", usage, audit)
	}
}

func TestVaultImportDuplicateIDWritesNothing(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	doc := unknownTestDoc(vaultMarkdownDoc{ID: "same", CreatedAt: "2026-01-02T03:04:05Z", Text: "body"})
	status, resp := importArchiveRaw(t, f.s, "t1", map[string]string{"a.md": doc, "b.md": doc})
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d: %v", status, resp)
	}
	if n, _ := f.s.rdb.SCard(ctx, vecSetKey("t1")).Result(); n != 0 {
		t.Fatalf("SCARD = %d, want 0", n)
	}
}

func TestVaultImportTenantMismatchWritesNothing(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	doc := vaultMarkdownDoc{ID: "other-tenant", Tenant: "t2", CreatedAt: "2026-01-02T03:04:05Z", Text: "body", MetaJSON: []byte(`{}`)}.render()
	status, resp := importArchiveRaw(t, f.s, "t1", map[string]string{"other.md": doc})
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d: %v", status, resp)
	}
	if n, _ := f.s.rdb.SCard(ctx, vecSetKey("t1")).Result(); n != 0 {
		t.Fatalf("SCARD = %d, want 0", n)
	}
}

func TestVaultImportIndexFailureIsNotImportedSuccess(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	f.fail.Store(true)
	status, resp := importArchiveRaw(t, f.s, "t1", map[string]string{
		"doc.md": unknownTestDoc(vaultMarkdownDoc{ID: "doc", CreatedAt: "2026-01-02T03:04:05Z", Text: "stored but not indexed"}),
	})
	if status != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %v", status, resp)
	}
	if resp["stored"] != float64(1) || resp["imported"] != float64(0) ||
		resp["indexed"] != float64(0) || resp["index_failed"] != float64(1) ||
		resp["indexing_incomplete"] != true {
		t.Fatalf("counts = %v", resp)
	}
	if v, _ := f.s.rdb.HGet(ctx, vecKey("t1", "doc"), "text").Result(); v != "stored but not indexed" {
		t.Fatalf("stored text = %q", v)
	}
	var success int
	if err := f.s.db.QueryRow(`SELECT success FROM audit_log WHERE tenant_id='t1' AND action='vault.import'`).Scan(&success); err != nil {
		t.Fatal(err)
	}
	if success != 0 {
		t.Fatalf("incomplete import audit success=%d, want 0", success)
	}
}

func TestVaultImportRecordLimitWritesNothing(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	old := vaultImportRecordLimit
	vaultImportRecordLimit = 1
	defer func() { vaultImportRecordLimit = old }()
	doc := func(id string) string {
		return unknownTestDoc(vaultMarkdownDoc{ID: id, CreatedAt: "2026-01-02T03:04:05Z", Text: "body " + id})
	}
	status, resp := importArchiveRaw(t, f.s, "t1", map[string]string{"a.md": doc("a"), "b.md": doc("b")})
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413: %v", status, resp)
	}
	if resp["limit_reached"] != true || resp["stored"] != float64(0) || resp["imported"] != float64(0) {
		t.Fatalf("counts = %v", resp)
	}
	if n, _ := f.s.rdb.SCard(ctx, vecSetKey("t1")).Result(); n != 0 {
		t.Fatalf("SCARD = %d, want 0", n)
	}
	var usage int
	_ = f.s.db.QueryRow(`SELECT COUNT(*) FROM usage_events WHERE tenant_id='t1'`).Scan(&usage)
	if usage != 0 {
		t.Fatalf("usage events = %d", usage)
	}
}

func TestVaultImportUnknownStateWithTimestampRejected(t *testing.T) {
	f := newRecallFixture(t)
	status, resp := importArchiveRaw(t, f.s, "t1", map[string]string{
		"bad.md": unknownTestDoc(vaultMarkdownDoc{
			ID: "bad", CreatedAt: "2026-01-02T03:04:05Z", CreatedAtState: "unknown", Text: "body",
		}),
	})
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d: %v", status, resp)
	}
}

func TestVaultImportRepeatRepairsIndexWithoutDuplicateHistoryOrCharge(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	const tenant, id = "t1", "repair-doc"
	doc := unknownTestDoc(vaultMarkdownDoc{
		ID: id, AgentID: "agent-1", CreatedAtState: "unknown",
		Tags: []string{"synthetic"}, Text: "repair synthetic body",
	})
	archive := map[string]string{"repair.md": doc}

	f.fail.Store(true)
	status, first := importArchiveRaw(t, f.s, tenant, archive)
	if status != http.StatusAccepted || first["stored"] != float64(1) ||
		first["imported"] != float64(0) || first["indexed"] != float64(0) ||
		first["index_failed"] != float64(1) {
		t.Fatalf("first import status=%d response=%v", status, first)
	}
	key := vecKey(tenant, id)
	if got := f.s.rdb.HGet(ctx, key, "created_at").Val(); got != "" {
		t.Fatalf("unknown created_at became %q", got)
	}
	if got := f.s.rdb.HGet(ctx, key, "created_at_state").Val(); got != "unknown" {
		t.Fatalf("unknown state became %q", got)
	}
	historyKey := memoryVersionsKey(tenant, id)
	historyBefore := f.s.rdb.LRange(ctx, historyKey, 0, -1).Val()
	var usageBefore int
	if err := f.s.db.QueryRow(`SELECT COALESCE(SUM(vectors_stored),0) FROM usage_events WHERE tenant_id=? AND event_type='store'`, tenant).Scan(&usageBefore); err != nil {
		t.Fatal(err)
	}

	if n, err := f.s.rdb.SRem(ctx, vecSetKey(tenant), id).Result(); err != nil || n != 1 {
		t.Fatalf("remove membership: removed=%d err=%v", n, err)
	}
	f.fail.Store(false)
	status2, second := importArchiveRaw(t, f.s, tenant, archive)
	if status2 != http.StatusOK || second["stored"] != float64(0) ||
		second["imported"] != float64(0) || second["skipped"] != float64(1) ||
		second["repaired"] != float64(1) || second["index_failed"] != float64(0) {
		t.Fatalf("repair import status=%d response=%v", status2, second)
	}
	if !f.s.rdb.SIsMember(ctx, vecSetKey(tenant), id).Val() {
		t.Fatal("repeat import did not repair membership")
	}
	if got := f.s.rdb.HGet(ctx, key, "created_at").Val(); got != "" {
		t.Fatalf("repair changed created_at to %q", got)
	}
	if got := f.s.rdb.HGet(ctx, key, "created_at_state").Val(); got != "unknown" {
		t.Fatalf("repair changed state to %q", got)
	}
	if f.s.rdb.HGet(ctx, key, "completed_replay_revision").Val() == "" {
		t.Fatal("repair did not stamp completed_replay_revision")
	}
	if got := f.s.rdb.LRange(ctx, historyKey, 0, -1).Val(); !reflect.DeepEqual(got, historyBefore) {
		t.Fatalf("repair changed history: before=%v after=%v", historyBefore, got)
	}
	projected := false
	for _, point := range f.points {
		if point.Payload["source_id"] == id {
			projected = true
		}
	}
	if !projected {
		t.Fatal("repair did not project the Qdrant point")
	}
	var usageAfter int
	if err := f.s.db.QueryRow(`SELECT COALESCE(SUM(vectors_stored),0) FROM usage_events WHERE tenant_id=? AND event_type='store'`, tenant).Scan(&usageAfter); err != nil {
		t.Fatal(err)
	}
	if usageAfter != usageBefore {
		t.Fatalf("repair charged %d vectors, want unchanged %d", usageAfter, usageBefore)
	}

	status3, third := importArchiveRaw(t, f.s, tenant, archive)
	if status3 != http.StatusOK || third["stored"] != float64(0) ||
		third["imported"] != float64(0) || third["skipped"] != float64(1) ||
		third["repaired"] != float64(0) || third["index_failed"] != float64(0) {
		t.Fatalf("benign repeat status=%d response=%v", status3, third)
	}
}

// A pre-state broker backup has no manifest field and no created_at for old
// records. It must restore as explicit unknown rather than fail the archive.
func TestVaultLegacyArchiveEmptyTimeRestoresAsUnknown(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	doc := unknownTestDoc(vaultMarkdownDoc{ID: "legacy-empty", CreatedAt: "", CreatedAtState: "", Text: "legacy empty time"})
	status, resp := importArchiveRaw(t, f.s, "t1", map[string]string{"legacy.md": doc})
	if status != 200 || resp["stored"] != float64(1) || resp["failed"] != float64(0) {
		t.Fatalf("legacy import status=%d response=%v", status, resp)
	}
	fields := f.s.rdb.HGetAll(ctx, vecKey("t1", "legacy-empty")).Val()
	if fields["created_at"] != "" || fields["created_at_state"] != "unknown" || fields["text"] != "legacy empty time" {
		t.Fatalf("legacy restored fields = %+v", fields)
	}
}
