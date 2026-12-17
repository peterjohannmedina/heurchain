package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/redis/go-redis/v9"
	"gopkg.in/yaml.v3"
)

// Every frontmatter value must come back from a YAML reader as the string that
// was stored, and the values an older importer has to read must stay bare.
func TestYAMLScalarRoundTripsAndStaysBareWherePossible(t *testing.T) {
	bare := []string{
		"s-plain-01", "t1", "unspecified", "audit-agent", "nul", "CaseTwin",
		".hidden-dot-id", "a.b_c-d", "_lead", "3f2a1b4c-0d5e-4f6a-8b7c-9d0e1f2a3b4c",
	}
	quoted := []string{
		"007", "123", "1e5", "1_000", "0x1F", "0o17", "1.", "-", "---", "...",
		"true", "True", "FALSE", "yes", "No", "on", "off", "y", "N", "null", "~",
		"2026-01-02", "12345678-1234-1234-1234-123456789012", ".inf", ".nan",
		"", "has space", "a:b", "a, b", `quo"te`, "line\nbreak", "é", "# not a comment",
	}
	for _, want := range append(append([]string{}, bare...), quoted...) {
		var doc map[string]interface{}
		src := "id: " + yamlScalar(want) + "\ntags: [" + yamlScalar(want) + ", " + yamlScalar(want) + "]\n"
		if err := yaml.Unmarshal([]byte(src), &doc); err != nil {
			t.Errorf("%q: frontmatter is not valid YAML: %v\n%s", want, err, src)
			continue
		}
		if got, ok := doc["id"].(string); !ok || got != want {
			t.Errorf("%q: id read back as %T(%v)", want, doc["id"], doc["id"])
		}
		tags, _ := doc["tags"].([]interface{})
		if len(tags) != 2 || tags[0] != want || tags[1] != want {
			t.Errorf("%q: tags read back as %#v", want, doc["tags"])
		}
		if got := parseFrontmatterScalar(yamlScalar(want)); got != want {
			t.Errorf("%q: importer read %q", want, got)
		}
		if got := parseFrontmatterTags("[" + yamlScalar(want) + ", " + yamlScalar("x") + "]"); want != "" && (len(got) != 2 || got[0] != want) {
			t.Errorf("%q: importer read tags %q", want, got)
		}
	}
	for _, s := range bare {
		if yamlScalar(s) != s {
			t.Errorf("%q was quoted as %s; an older importer would take the quotes as part of the value", s, yamlScalar(s))
		}
	}
	for _, s := range quoted {
		if yamlScalar(s) == s {
			t.Errorf("%q was written bare", s)
		}
	}
}

func TestYAMLTimestampStaysATimestamp(t *testing.T) {
	for in, want := range map[string]string{
		"2026-01-02T03:04:05Z":           "2026-01-02T03:04:05Z",
		"2026-01-02T03:04:05.123456789Z": "2026-01-02T03:04:05.123456789Z",
		"1704067200":                     "1704067200",
		"":                               "",
		"yesterday: maybe":               `"yesterday: maybe"`,
	} {
		if got := yamlTimestamp(in); got != want {
			t.Errorf("yamlTimestamp(%q) = %s, want %s", in, got, want)
		}
	}
}

// The text of a record must survive export and import byte for byte, whatever
// it contains -- including the exporter's own trailer.
func TestVaultMarkdownTextRoundTripsExactly(t *testing.T) {
	texts := map[string]string{
		"plain":               "hello body",
		"authored heading":    "Intro.\n## Metadata\n\n```json\n{\"injected\": true}\n```\n\nReal conclusion.",
		"exact trailer":       "before" + vaultMetaTrailer + "{\"injected\": true}" + vaultMetaClose + "after",
		"ends like a trailer": "before" + vaultMetaTrailer + "{\"injected\": true}" + vaultMetaClose,
		"edge whitespace":     "  leading and trailing  \n\n",
		"only whitespace":     " \n ",
		"crlf":                "line one\r\nline two\r\n",
		"yaml-looking":        "---\nkey: value\n---\nbody",
		"empty":               "",
	}
	meta := []byte("{\n  \"big\": 9007199254740993,\n  \"genuine\": \"yes\"\n}")
	for name, text := range texts {
		md := vaultMarkdownDoc{
			ID: "doc-1", Tenant: "t1", AgentID: "agent-1", CreatedAt: "2026-01-02T03:04:05Z",
			UpdatedAt: "2026-01-03T03:04:05.5Z", Namespace: "self", Revision: "7", RecordKind: "checkpoint",
			Tags: []string{"alpha", "123"}, Text: text, MetaJSON: meta,
		}.render()
		rec, err := parseVaultMarkdown(entryAsZipFile(t, "doc-1.md", []byte(md)))
		if err != nil {
			t.Fatalf("%s: parse: %v", name, err)
		}
		if rec.Text != text {
			t.Errorf("%s: text came back as %q, want %q", name, rec.Text, text)
		}
		if rec.ID != "doc-1" || rec.Tenant != "t1" || rec.AgentID != "agent-1" || rec.CreatedAt != "2026-01-02T03:04:05Z" ||
			rec.Namespace != "self" || rec.RecordKind != "checkpoint" || strings.Join(rec.Tags, ",") != "alpha,123" {
			t.Errorf("%s: frontmatter came back as %+v", name, rec)
		}
		out, _ := json.Marshal(rec.Metadata)
		if string(out) != `{"big":9007199254740993,"genuine":"yes"}` {
			t.Errorf("%s: metadata came back as %s", name, out)
		}
	}
}

// An archive written before this format version must still import.
func TestVersion1ArchiveStillImports(t *testing.T) {
	md := "---\nid: 007\ntenant: t1\nagent_id: unspecified\ncreated_at: 2026-01-02T03:04:05Z\ntags: [fact, 123]\n---\n\n" +
		"an older export\n\n## Metadata\n\n```json\n{\n  \"k\": \"v\"\n}\n```\n"
	rec, err := parseVaultMarkdown(entryAsZipFile(t, "007.md", []byte(md)))
	if err != nil {
		t.Fatal(err)
	}
	if rec.ID != "007" || rec.AgentID != "unspecified" || strings.Join(rec.Tags, ",") != "fact,123" ||
		rec.Text != "an older export" || rec.Metadata["k"] != "v" || rec.Namespace != "" {
		t.Fatalf("version-1 entry parsed as %+v", rec)
	}
}

// A file whose metadata block is not in the generated shape was written or
// edited by hand. It keeps the tolerant reading, anchored on the last heading.
func TestHandEditedEntryFallsBackToTolerantParse(t *testing.T) {
	md := "---\nid: hand\ntenant: t1\n---\nNotes about\n## Metadata\nin prose.\n\n## Metadata\n```json\n{\"k\": 1}\n```\n\n"
	rec, err := parseVaultMarkdown(entryAsZipFile(t, "hand.md", []byte(md)))
	if err != nil {
		t.Fatal(err)
	}
	if rec.Text != "Notes about\n## Metadata\nin prose." {
		t.Errorf("text = %q", rec.Text)
	}
	if out, _ := json.Marshal(rec.Metadata); string(out) != `{"k":1}` {
		t.Errorf("metadata = %s", out)
	}

	noBlock := "---\nid: hand\ntenant: t1\n---\nA heading and nothing after it.\n## Metadata\n"
	rec, err = parseVaultMarkdown(entryAsZipFile(t, "hand.md", []byte(noBlock)))
	if err != nil {
		t.Fatal(err)
	}
	if rec.Text != "A heading and nothing after it.\n## Metadata" || rec.Metadata != nil {
		t.Errorf("heading with no JSON block: text=%q metadata=%v", rec.Text, rec.Metadata)
	}
}

// version1Parse is the importer as it stood before this format version, kept
// here to pin one claim: an archive written now still reads correctly in an
// older reader.
func version1Parse(content string) (id, tenant, agentID, createdAt string, tags []string, text, metaJSON string) {
	rest := content[len("---\n"):]
	end := strings.Index(rest, "\n---\n")
	frontmatter, body := rest[:end], rest[end+len("\n---\n"):]
	for _, line := range strings.Split(frontmatter, "\n") {
		idx := strings.Index(line, ":")
		if idx < 0 {
			continue
		}
		val := strings.TrimSpace(line[idx+1:])
		switch strings.TrimSpace(line[:idx]) {
		case "id":
			id = val
		case "tenant":
			tenant = val
		case "agent_id":
			agentID = val
		case "created_at":
			createdAt = val
		case "tags":
			val = strings.TrimSuffix(strings.TrimPrefix(val, "["), "]")
			for _, p := range strings.Split(val, ",") {
				if p = strings.TrimSpace(p); p != "" {
					tags = append(tags, p)
				}
			}
		}
	}
	if mi := strings.Index(body, "\n## Metadata\n"); mi >= 0 {
		text = strings.TrimSpace(body[:mi])
		section := body[mi:]
		if open := strings.Index(section, "```json\n"); open >= 0 {
			after := section[open+len("```json\n"):]
			if fence := strings.Index(after, "\n```"); fence >= 0 {
				metaJSON = after[:fence]
			}
		}
	} else {
		text = strings.TrimSpace(body)
	}
	return
}

func TestVersion2EntryStillReadsInAVersion1Importer(t *testing.T) {
	md := vaultMarkdownDoc{
		ID: "3f2a1b4c-0d5e-4f6a-8b7c-9d0e1f2a3b4c", Tenant: "tenant-1", AgentID: "claude-jjp",
		CreatedAt: "2026-01-02T03:04:05Z", UpdatedAt: "2026-01-03T03:04:05.5Z", Namespace: "self", Revision: "3",
		Tags: []string{"decision", "r063"}, Text: "an ordinary memory", MetaJSON: []byte("{\n  \"k\": \"v\"\n}"),
	}.render()
	id, tenant, agentID, createdAt, tags, text, metaJSON := version1Parse(md)
	if id != "3f2a1b4c-0d5e-4f6a-8b7c-9d0e1f2a3b4c" || tenant != "tenant-1" || agentID != "claude-jjp" ||
		createdAt != "2026-01-02T03:04:05Z" || strings.Join(tags, ",") != "decision,r063" ||
		text != "an ordinary memory" || metaJSON != "{\n  \"k\": \"v\"\n}" {
		t.Fatalf("a version-1 importer reads this entry as id=%q tenant=%q agent=%q created=%q tags=%q text=%q meta=%q\n%s",
			id, tenant, agentID, createdAt, tags, text, metaJSON, md)
	}
}

func TestVaultEntryNamesDoNotCollideOnCaseInsensitiveFilesystems(t *testing.T) {
	var names vaultEntryNames
	got := map[string]string{}
	for _, id := range []string{"CaseTwin", "casetwin", "CASETWIN", "other", "Other-2"} {
		got[id] = names.nameFor(id)
	}
	if got["CaseTwin"] != "CaseTwin.md" || got["other"] != "other.md" || got["Other-2"] != "Other-2.md" {
		t.Errorf("an id with no case twin before it must keep <id>.md: %v", got)
	}
	folded := map[string]string{}
	for id, name := range got {
		if !strings.HasSuffix(name, ".md") || !strings.HasPrefix(name, id) {
			t.Errorf("%q named %q", id, name)
		}
		if other, dup := folded[strings.ToLower(name)]; dup {
			t.Errorf("%q and %q would be one file: %q", id, other, name)
		}
		folded[strings.ToLower(name)] = id
	}
	if !validID.MatchString("casetwin") || validID.MatchString(strings.TrimSuffix(got["casetwin"], ".md")) {
		t.Errorf("a disambiguated name must not be a possible id: %q", got["casetwin"])
	}
}

func vaultManifestOf(t *testing.T, files map[string]string) (header vaultManifestHeader, rows []vaultManifestEntry) {
	t.Helper()
	raw, ok := files[vaultManifestName]
	if !ok {
		t.Fatalf("archive has no %s", vaultManifestName)
	}
	var doc struct {
		vaultManifestHeader
		Records []vaultManifestEntry `json:"records"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("%s is not valid JSON: %v\n%s", vaultManifestName, err, raw)
	}
	return doc.vaultManifestHeader, doc.Records
}

func TestVaultExportManifestDescribesEveryEntry(t *testing.T) {
	s := newExportTestServer(t)
	ctx := context.Background()
	seed := func(key string, fields map[string]interface{}) {
		t.Helper()
		if err := s.rdb.HSet(ctx, key, fields).Err(); err != nil {
			t.Fatal(err)
		}
	}
	seed(vecKey("t1", "live"), map[string]interface{}{"text": "live text", "metadata": `{"n":9007199254740993}`, "revision": "3", "namespace": "self", "updated_at": "2026-01-03T00:00:00Z", "created_at": "2026-01-02T00:00:00Z"})
	seed(memoryVaultKey("t1", "cold"), map[string]interface{}{"text": "cold text", "metadata": `{}`, "created_at": "1704067200"})
	seed(vecKey("t1", "Twin"), map[string]interface{}{"text": "upper", "metadata": `{}`})
	seed(vecKey("t1", "twin"), map[string]interface{}{"text": "lower", "metadata": `{}`})
	seed(vecKey("t1", "bare"), map[string]interface{}{"embedding": "[0.5,1]", "embedding_model": "fixture", "metadata": `{}`})

	files := exportVault(t, s, "t1")
	header, rows := vaultManifestOf(t, files)
	if header.Format != vaultExportFormat || header.FormatVersion != vaultExportFormatVersion || header.Tenant != "t1" ||
		header.Snapshot || header.Consistency == "" || header.Count != 5 || header.Active != 4 || header.Archived != 1 {
		t.Errorf("manifest header = %+v", header)
	}
	if len(rows) != header.Count || len(files) != header.Count+1 {
		t.Fatalf("manifest lists %d records, header says %d, archive has %d entries", len(rows), header.Count, len(files))
	}
	byID := map[string]vaultManifestEntry{}
	for _, row := range rows {
		md, ok := files[row.File]
		if !ok {
			t.Errorf("manifest names %q for %q, which is not in the archive", row.File, row.ID)
			continue
		}
		if row.FileSHA256 != sha256Hex(md) {
			t.Errorf("%s: file digest does not match the entry", row.ID)
		}
		rec, err := parseVaultMarkdown(entryAsZipFile(t, row.File, []byte(md)))
		if err != nil || rec.ID != row.ID || row.TextSHA256 != sha256Hex(rec.Text) || row.TextBytes != len(rec.Text) {
			t.Errorf("%s: manifest row %+v does not describe its entry (parse err %v, id %q)", row.ID, row, err, rec.ID)
		}
		byID[row.ID] = row
	}
	if got := byID["live"]; got.Status != "active" || got.Revision != 3 || got.UpdatedAt != "2026-01-03T00:00:00Z" {
		t.Errorf("live row = %+v", got)
	}
	if got := byID["cold"]; got.Status != "archived" || got.Revision != 1 {
		t.Errorf("cold row = %+v", got)
	}
	if a, b := byID["Twin"].File, byID["twin"].File; a == "" || b == "" || strings.EqualFold(a, b) {
		t.Errorf("case twins were given %q and %q", a, b)
	}
	if md := files["live.md"]; !strings.Contains(md, "9007199254740993") || !strings.Contains(md, "\nnamespace: self\n") || !strings.Contains(md, "\nrevision: 3\n") {
		t.Errorf("live entry lost a field:\n%s", md)
	}
	if md := files["bare.md"]; !strings.Contains(md, "\nembedding: [0.5,1]\n") || !strings.Contains(md, "\nembedding_model: fixture\n") {
		t.Errorf("a record with no text must carry its vector:\n%s", md)
	}
	if strings.Contains(files["live.md"], "embedding") {
		t.Errorf("a record with text must not carry its vector:\n%s", files["live.md"])
	}

	// An empty tenant still gets a manifest, so "nothing stored" and "nothing
	// arrived" do not look the same.
	empty := exportVault(t, s, "nobody")
	header, rows = vaultManifestOf(t, empty)
	if len(empty) != 1 || header.Count != 0 || len(rows) != 0 {
		t.Errorf("empty export: %d entries, header %+v", len(empty), header)
	}
}

func importArchive(t *testing.T, s *Server, tenant string, entries map[string]string) map[string]int {
	t.Helper()
	status, raw := importArchiveRaw(t, s, tenant, entries)
	if status != http.StatusOK {
		t.Fatalf("import status %d: %v", status, raw)
	}
	out := map[string]int{}
	for key, value := range raw {
		if number, ok := value.(float64); ok {
			out[key] = int(number)
		}
	}
	return out
}

func importArchiveRaw(t *testing.T, s *Server, tenant string, entries map[string]string) (int, map[string]interface{}) {
	t.Helper()
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASS", "hunter2")
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(content))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/vault/import?tenant_id="+tenant, &buf)
	req.SetBasicAuth("admin", "hunter2")
	w := httptest.NewRecorder()
	s.handleVaultImport(w, req)
	out := map[string]interface{}{}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("import reply: %v: %s", err, w.Body.String())
	}
	return w.Code, out
}

func TestVaultImportRestoresTierKindAndBareVectors(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	doc := func(d vaultMarkdownDoc) string {
		d.Tenant, d.CreatedAt, d.MetaJSON = "t1", "2026-01-02T03:04:05Z", []byte("{}")
		return d.render()
	}
	got := importArchive(t, f.s, "t1", map[string]string{
		"tiered.md":     doc(vaultMarkdownDoc{ID: "tiered", Namespace: "self", Text: "identity memory"}),
		"checkpoint.md": doc(vaultMarkdownDoc{ID: "checkpoint", Namespace: "self", RecordKind: "checkpoint", Text: "{}"}),
		"bare.md":       doc(vaultMarkdownDoc{ID: "bare", Embedding: "[0.25,0.5]", EmbeddingModel: "elsewhere"}),
		"manifest.json": `{"records":[]}`,
	})
	if got["imported"] != 3 || got["stored"] != 3 || got["skipped"] != 0 || got["failed"] != 0 {
		t.Fatalf("import counts = %v, want imported/stored 3, skipped 0, failed 0", got)
	}
	field := func(id, name string) string {
		t.Helper()
		v, _ := f.s.rdb.HGet(ctx, vecKey("t1", id), name).Result()
		return v
	}
	if field("tiered", "namespace") != "self" {
		t.Errorf("namespace restored as %q, want self", field("tiered", "namespace"))
	}
	if field("checkpoint", "record_kind") != "checkpoint" {
		t.Errorf("record_kind restored as %q, want checkpoint", field("checkpoint", "record_kind"))
	}
	if field("bare", "embedding") != "[0.25,0.5]" || field("bare", "embedding_model") != "elsewhere" || field("bare", "text") != "" {
		t.Errorf("bare vector restored as embedding=%q model=%q text=%q", field("bare", "embedding"), field("bare", "embedding_model"), field("bare", "text"))
	}
	if field("tiered", "embedding_model") != "ollama:fixture" {
		t.Errorf("a record with text must be re-embedded here, got model %q", field("tiered", "embedding_model"))
	}
}

func TestVaultImportInvalidArchiveWritesNothing(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	doc := func(d vaultMarkdownDoc) string {
		d.Tenant, d.CreatedAt, d.MetaJSON = "t1", "2026-01-02T03:04:05Z", []byte("{}")
		return d.render()
	}
	status, resp := importArchiveRaw(t, f.s, "t1", map[string]string{
		"good.md":      doc(vaultMarkdownDoc{ID: "good", Text: "valid body"}),
		"bad-tier.md":  doc(vaultMarkdownDoc{ID: "bad-tier", Namespace: "no-such-tier", Text: "refused"}),
		"no-vector.md": doc(vaultMarkdownDoc{ID: "no-vector"}),
	})
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %v", status, resp)
	}
	for _, field := range []string{"stored", "imported", "indexed"} {
		if resp[field] != float64(0) {
			t.Errorf("%s = %v, want 0", field, resp[field])
		}
	}
	if n, _ := f.s.rdb.SCard(ctx, vecSetKey("t1")).Result(); n != 0 {
		t.Errorf("SCARD = %d, want 0", n)
	}
	if n, _ := f.s.rdb.Exists(ctx, vecKey("t1", "good")).Result(); n != 0 {
		t.Errorf("valid record was written despite an invalid archive")
	}
	var usage, audit int
	if err := f.s.db.QueryRow(`SELECT COUNT(*) FROM usage_events WHERE tenant_id='t1'`).Scan(&usage); err != nil {
		t.Fatal(err)
	}
	if err := f.s.db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE tenant_id='t1' AND action='vault.import'`).Scan(&audit); err != nil {
		t.Fatal(err)
	}
	if usage != 0 || audit != 0 {
		t.Errorf("invalid archive wrote usage=%d audit=%d, want 0/0", usage, audit)
	}
}

// A record demoted while the export is between listings must still be in the
// archive. The demotion is made to happen at the one moment that used to lose
// it: after the archived keys have been listed, before the active keys are.
func TestVaultExportIncludesRecordDemotedBetweenListings(t *testing.T) {
	s := newExportTestServer(t)
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		if err := s.rdb.HSet(ctx, memoryVaultKey("t1", fmt.Sprintf("old-%d", i)), "text", "archived before the export", "metadata", "{}").Err(); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.rdb.HSet(ctx, vecKey("t1", "moving"), "text", "demoted mid-export", "metadata", "{}").Err(); err != nil {
		t.Fatal(err)
	}
	if err := s.rdb.SAdd(ctx, vecSetKey("t1"), "moving").Err(); err != nil {
		t.Fatal(err)
	}
	hook := &beforeNthScan{n: 2, do: func() {
		if err := vaultDoc(ctx, s.rdb, "t1", "moving"); err != nil {
			t.Errorf("demote: %v", err)
		}
	}}
	s.rdb.AddHook(hook)

	var out bytes.Buffer
	if err := streamTestVaultZIP(t, s, ctx, &out, "t1"); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(out.Bytes()), int64(out.Len()))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		var b bytes.Buffer
		_, _ = b.ReadFrom(rc)
		_ = rc.Close()
		files[f.Name] = b.String()
	}
	if !hook.fired {
		t.Fatal("the demotion never ran, so the test proved nothing")
	}
	if _, ok := files["moving.md"]; !ok || len(files) != 7 {
		t.Fatalf("archive has %d entries, moving.md present=%v; want 6 records and the manifest", len(files), ok)
	}
	_, rows := vaultManifestOf(t, files)
	for _, row := range rows {
		if row.ID == "moving" && row.Status != "archived" {
			t.Errorf("moving was read from the %s tier, want archived (where it was by then)", row.Status)
		}
	}
}

// beforeNthScan runs do once, immediately before the nth SCAN command.
type beforeNthScan struct {
	n, seen int
	fired   bool
	do      func()
}

func (h *beforeNthScan) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *beforeNthScan) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (h *beforeNthScan) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "scan" {
			if h.seen++; h.seen == h.n && !h.fired {
				h.fired = true
				h.do()
			}
		}
		return next(ctx, cmd)
	}
}

func TestVaultReplayPreservesEmptyTags(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	const tenant, id = "t1", "empty-tags"
	f.store(t, id, "", "agent", []string{}, 1)
	key := vecKey(tenant, id)
	before := f.s.rdb.HGetAll(ctx, key).Val()
	archive := exportVault(t, f.s, tenant)
	if n, err := f.s.rdb.SRem(ctx, vecSetKey(tenant), id).Result(); err != nil || n != 1 {
		t.Fatalf("remove membership: removed=%d err=%v", n, err)
	}

	receipt := importArchive(t, f.s, tenant, archive)
	if receipt["skipped"] != 1 || receipt["imported"] != 0 || !f.s.rdb.SIsMember(ctx, vecSetKey(tenant), id).Val() {
		t.Errorf("expected a membership repair, got %v", receipt)
	}
	after := f.s.rdb.HGetAll(ctx, key).Val()
	for _, field := range []string{"tags", "revision", "created_at", "updated_at"} {
		if after[field] != before[field] {
			t.Errorf("%s changed from %q to %q", field, before[field], after[field])
		}
	}
	if n := f.s.rdb.LLen(ctx, memoryVersionsKey(tenant, id)).Val(); n != 0 {
		t.Errorf("repair added %d history entries", n)
	}
	if n := replaySideEffects(t, f, "").usage; n != 1 {
		t.Errorf("got %d store charges, want only the original store", n)
	}
}

func TestVaultImportMissingMembershipPreservesCheckpointKind(t *testing.T) {
	s := newRecallFixture(t).s
	ctx := context.Background()
	const tenant, id = "t1", "checkpoint-fixture"
	key := vecKey(tenant, id)
	versions := memoryVersionsKey(tenant, id)
	doc := vaultMarkdownDoc{
		ID: id, Tenant: tenant, AgentID: "agent-1",
		CreatedAt: "2026-01-02T03:04:05Z", MetaJSON: []byte("{}"),
		Text: "Synthetic checkpoint fixture",
	}
	restore := func(kind string, imported, skipped, failed int) {
		t.Helper()
		doc.RecordKind = kind
		receipt := importArchive(t, s, tenant, map[string]string{"fixture.md": doc.render()})
		if receipt["imported"] != imported || receipt["skipped"] != skipped ||
			receipt["failed"] != failed || receipt["unconfirmed"] != 0 {
			t.Fatalf("restore kind %q: receipt=%v, want imported=%d skipped=%d failed=%d",
				kind, receipt, imported, skipped, failed)
		}
	}
	removeMembership := func() {
		t.Helper()
		if n, err := s.rdb.SRem(ctx, vecSetKey(tenant), id).Result(); err != nil || n != 1 {
			t.Fatalf("remove fixture membership: removed=%d error=%v", n, err)
		}
	}
	checkRecord := func(kind, revision string, member bool) {
		t.Helper()
		fields := s.rdb.HGetAll(ctx, key).Val()
		if fields["record_kind"] != kind || fields["revision"] != revision ||
			s.rdb.SIsMember(ctx, vecSetKey(tenant), id).Val() != member {
			t.Fatalf("record kind=%q revision=%q, want kind=%q revision=%q membership=%t",
				fields["record_kind"], fields["revision"], kind, revision, member)
		}
	}

	restore("", 1, 0, 0)
	if err := s.rdb.HDel(ctx, key, "record_kind").Err(); err != nil {
		t.Fatal(err)
	}
	removeMembership()
	restore("", 0, 1, 0)
	checkRecord("", "1", true)
	if n := s.rdb.LLen(ctx, versions).Val(); n != 0 {
		t.Fatalf("legacy ordinary repair added %d history entries", n)
	}

	removeMembership()
	restore("checkpoint", 1, 0, 0)
	checkRecord("checkpoint", "2", true)
	history := s.rdb.LRange(ctx, versions, 0, -1).Val()
	if len(history) != 1 {
		t.Fatalf("kind change retained %d prior revisions, want 1", len(history))
	}
	var prior map[string]string
	if err := json.Unmarshal([]byte(history[0]), &prior); err != nil ||
		prior["record_kind"] != "" || prior["revision"] != "1" || prior["text"] != doc.Text {
		t.Fatalf("prior ordinary revision: %v error=%v", prior, err)
	}

	removeMembership()
	restore("", 0, 0, 1)
	checkRecord("checkpoint", "2", false)
	restore("checkpoint", 0, 1, 0)
	checkRecord("checkpoint", "2", true)
	if got := s.rdb.LRange(ctx, versions, 0, -1).Val(); len(got) != 1 || got[0] != history[0] {
		t.Fatal("checkpoint repair or rejected downgrade changed history")
	}
	var charged int
	if err := s.db.QueryRow(`SELECT COALESCE(SUM(vectors_stored),0) FROM usage_events WHERE tenant_id=? AND event_type='store'`, tenant).Scan(&charged); err != nil || charged != 2 {
		t.Fatalf("charged %d vectors, want 2: %v", charged, err)
	}
}
