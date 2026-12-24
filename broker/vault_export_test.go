package main

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	_ "modernc.org/sqlite"
)

// newExportTestServer builds the minimum Server /vault/export touches: Redis for
// the record hashes and a real SQLite DB, because the handler audits every
// export through s.db before streaming a byte.
func newExportTestServer(t *testing.T) *Server {
	t.Helper()

	dbPath := filepath.Join(t.TempDir(), "broker.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	schema, err := os.ReadFile("schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(schema)); err != nil {
		t.Fatalf("apply base schema: %v", err)
	}
	if err := runMigrations(db); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}

	// The handlers read the auth header names straight off the config, which in
	// production is always populated (loadConfig defaults them). An empty config
	// file is a documented legitimate input — every field gets a default — so
	// the test server gets a real loadConfig result rather than a hand-built
	// literal or a nil config that would panic on the first header read.
	cfgPath := filepath.Join(t.TempDir(), "broker.yaml")
	if err := os.WriteFile(cfgPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatalf("load test config: %v", err)
	}

	return &Server{rdb: newTestRedis(t), db: db, config: cfg}
}

// exportVault runs the handler as an authenticated admin and returns the entries
// of the streamed archive keyed by name.
func exportVault(t *testing.T, s *Server, tenantID string) map[string]string {
	t.Helper()
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASS", "hunter2")

	req := httptest.NewRequest(http.MethodGet, "/vault/export?tenant_id="+tenantID, nil)
	req.SetBasicAuth("admin", "hunter2")
	rec := httptest.NewRecorder()
	s.handleVaultExport(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("export status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}

	raw := rec.Body.Bytes()
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatalf("response is not a readable zip: %v", err)
	}
	out := make(map[string]string, len(zr.File))
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("open zip entry %s: %v", f.Name, err)
		}
		b, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("read zip entry %s: %v", f.Name, err)
		}
		out[f.Name] = string(b)
	}
	return out
}

// markdownBody returns the text between the frontmatter and the "## Metadata"
// section — the part a reader actually opens the archive for.
func markdownBody(t *testing.T, md string) string {
	t.Helper()
	_, rest, ok := strings.Cut(strings.TrimPrefix(md, "---\n"), "\n---\n")
	if !ok {
		t.Fatalf("exported file has no closing frontmatter delimiter:\n%s", md)
	}
	body, _, ok := strings.Cut(rest, "\n## Metadata\n")
	if !ok {
		t.Fatalf("exported file has no Metadata section:\n%s", md)
	}
	return strings.TrimSpace(body)
}

// The regression this file exists for. storeVec — the path behind /store, and so
// behind every natively-stored memory — writes the body to the top-level "text"
// hash field. The export read only metadata.text, so it shipped a correct
// frontmatter header above an empty body for the entire corpus: an archive that
// looked plausible, weighed almost nothing, and contained none of the memories.
func TestVaultExportIncludesTextFromCanonicalField(t *testing.T) {
	ctx := context.Background()
	s := newExportTestServer(t)
	const tenant = "tenant-export-1"
	const body = "ACT-R activation decays with age unless the doc is re-read"

	if err := storeVec(ctx, s.rdb, tenant, storedVector{
		ID:        "doc-native",
		AgentID:   "hermes",
		Embedding: []float32{1, 0},
		Metadata:  json.RawMessage(`{}`),
		Text:      body,
	}); err != nil {
		t.Fatal(err)
	}

	files := exportVault(t, s, tenant)
	md, ok := files["doc-native.md"]
	if !ok {
		t.Fatalf("doc-native.md missing from archive (entries: %v)", files)
	}
	if got := markdownBody(t, md); got != body {
		t.Errorf("exported body = %q, want %q", got, body)
	}
}

// Records written by handleVaultImport before this fix carry their body only
// under metadata.text. The export must still find it, and must not then print
// the body a second time inside the metadata block.
func TestVaultExportIncludesTextFromMetadataFallback(t *testing.T) {
	ctx := context.Background()
	s := newExportTestServer(t)
	const tenant = "tenant-export-2"
	const body = "imported records keep their body under metadata.text"

	meta, err := json.Marshal(map[string]interface{}{"text": body, "source": "vault-import"})
	if err != nil {
		t.Fatal(err)
	}
	// Written the way handleVaultImport wrote it: metadata.text, no "text" field.
	if err := s.rdb.HSet(ctx, vecKey(tenant, "doc-imported"), map[string]interface{}{
		"embedding":  "[1,0]",
		"metadata":   string(meta),
		"created_at": "2026-07-16T03:18:06Z",
		"agent_id":   "codex",
	}).Err(); err != nil {
		t.Fatal(err)
	}

	md := exportVault(t, s, tenant)["doc-imported.md"]
	if got := markdownBody(t, md); got != body {
		t.Errorf("exported body = %q, want %q", got, body)
	}
	metaBlock := md[strings.Index(md, "## Metadata"):]
	if strings.Contains(metaBlock, body) {
		t.Error("body text duplicated inside the metadata block; it should be lifted out")
	}
	if !strings.Contains(metaBlock, "vault-import") {
		t.Errorf("metadata block lost its other keys:\n%s", metaBlock)
	}
}

// A vaulted (cold) record exports exactly like a hot one — promotion moves the
// whole hash, so the body must survive the vec -> vault move.
func TestVaultExportIncludesTextForVaultedRecords(t *testing.T) {
	ctx := context.Background()
	s := newExportTestServer(t)
	const tenant = "tenant-export-3"
	const body = "cold storage must not swallow the body"

	if err := storeVec(ctx, s.rdb, tenant, storedVector{
		ID:        "doc-cold",
		AgentID:   "caclaw",
		Embedding: []float32{1, 0},
		Metadata:  json.RawMessage(`{}`),
		Text:      body,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := moveActiveToVault(ctx, s.rdb, tenant, "doc-cold"); err != nil {
		t.Fatal(err)
	}

	md := exportVault(t, s, tenant)["doc-cold.md"]
	if got := markdownBody(t, md); got != body {
		t.Errorf("exported body for vaulted record = %q, want %q", got, body)
	}
}

func TestVaultRoundTripNonStringTextMetadata(t *testing.T) {
	source := newRecallFixture(t)
	const metadata = `{"text":{"language":"en","pages":3}}`
	bodies := map[string]string{"document": "fixture body", "vector": ""}
	for id, body := range bodies {
		w := source.call(t, "/store", map[string]interface{}{
			"id": id, "text": body, "embedding": []float32{1, 0},
			"metadata": json.RawMessage(metadata),
		})
		if w.Code != http.StatusOK {
			t.Fatal(w.Body.String())
		}
	}

	archive := exportVault(t, source.s, "t1")
	target := newRecallFixture(t)
	if receipt := importArchive(t, target.s, "t1", archive); receipt["imported"] != len(bodies) {
		t.Fatalf("restore: %v", receipt)
	}
	for id, body := range bodies {
		fields := target.s.rdb.HGetAll(context.Background(), vecKey("t1", id)).Val()
		if fields["text"] != body || fields["metadata"] != metadata {
			t.Errorf("%s restored text=%q metadata=%s", id, fields["text"], fields["metadata"])
		}
	}
}

func TestVaultRecordText(t *testing.T) {
	for _, tc := range []struct {
		name string
		data map[string]string
		meta map[string]interface{}
		want string
		// wantMetaText asserts on metaMap["text"] after the call. It is checked
		// in both directions: the body must not survive in the map when it was
		// found (it would be printed twice — once as the body, once inside the
		// metadata block), and it must survive untouched when it was not found.
		wantMetaText bool
	}{
		{
			// The canonical field is what the body is read from, so the stale
			// copy under metadata must be dropped.
			name: "canonical field wins",
			data: map[string]string{"text": "canonical"},
			meta: map[string]interface{}{"text": "stale", "k": "v"},
			want: "canonical",
		},
		{
			name: "metadata fallback",
			data: map[string]string{},
			meta: map[string]interface{}{"text": "from metadata"},
			want: "from metadata",
		},
		{
			name: "nil metadata is safe",
			data: map[string]string{"text": "canonical"},
			meta: nil,
			want: "canonical",
		},
		{
			name: "no text anywhere",
			data: map[string]string{},
			meta: map[string]interface{}{"k": "v"},
			want: "",
		},
		{
			// The value is not a string, so it was never the body; the map is
			// left exactly as the caller passed it.
			name:         "non-string metadata text is ignored",
			data:         map[string]string{},
			meta:         map[string]interface{}{"text": 42},
			want:         "",
			wantMetaText: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := vaultRecordText(tc.data, tc.meta)
			if got != tc.want {
				t.Errorf("vaultRecordText = %q, want %q", got, tc.want)
			}
			if tc.meta != nil {
				if _, still := tc.meta["text"]; still != tc.wantMetaText {
					t.Errorf(`metaMap["text"] present = %v, want %v`, still, tc.wantMetaText)
				}
			}
		})
	}
}

func TestVaultDownloadHasItsOwnWriteDeadline(t *testing.T) {
	s := newExportTestServer(t)
	t.Setenv("ADMIN_USER", "synthetic")
	t.Setenv("ADMIN_PASS", "synthetic")
	deadline := 50 * time.Millisecond
	// Delay the first Redis read past the ordinary HTTP timeout.
	s.rdb.AddHook(&slowExportScan{delay: 4 * deadline})
	mux := http.NewServeMux()
	mux.HandleFunc("/vault/export", s.logRequest(s.handleVaultExport))
	mux.HandleFunc("/ordinary", func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(4 * deadline)
		_, _ = io.WriteString(w, "ordinary")
	})
	server := httptest.NewUnstartedServer(mux)
	server.Config.WriteTimeout = deadline
	server.Start()
	defer server.Close()

	req, _ := http.NewRequest(http.MethodGet, server.URL+"/vault/export?tenant_id=synthetic", nil)
	req.SetBasicAuth("synthetic", "synthetic")
	res, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zip.NewReader(bytes.NewReader(body), int64(len(body))); err != nil {
		t.Fatal(err)
	}
	if r, err := server.Client().Get(server.URL + "/ordinary"); err == nil {
		defer r.Body.Close()
		t.Fatal("ordinary route outlived the configured server deadline")
	}
}

type slowExportScan struct{ delay time.Duration }

func (h *slowExportScan) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *slowExportScan) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (h *slowExportScan) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "scan" {
			time.Sleep(h.delay)
		}
		return next(ctx, cmd)
	}
}

func TestVaultExportDoesNotFinalizeAnInterruptedScan(t *testing.T) {
	s := newExportTestServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var output bytes.Buffer
	if err := streamTestVaultZIP(t, s, ctx, &output, "synthetic"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled export returned %v", err)
	}
	if err := s.rdb.Set(context.Background(), vecKey("synthetic", "wrong-type"), "invalid", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := streamTestVaultZIP(t, s, context.Background(), &output, "synthetic"); err == nil {
		t.Fatal("incomplete Redis scan reported success")
	}
	if _, err := zip.NewReader(bytes.NewReader(output.Bytes()), int64(output.Len())); err == nil {
		t.Fatal("failed scan finalized a ZIP")
	}
}

func streamTestVaultZIP(t *testing.T, s *Server, ctx context.Context, out io.Writer, tenant string) error {
	t.Helper()
	manifest, err := newVaultManifest()
	if err != nil {
		return err
	}
	defer manifest.discard()
	return s.streamVaultZIP(ctx, out, tenant, manifest)
}

func TestVaultScratchIsPrivateAndCleanedUp(t *testing.T) {
	parent := t.TempDir()
	t.Setenv("HEURCHAIN_VAULT_SCRATCH_DIR", parent)
	f, err := createVaultScratch("fixture-*.zip")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(f.Name())
	t.Cleanup(func() {
		if _, err := f.Stat(); err == nil {
			discardVaultScratch(f)
		}
	})
	if filepath.Dir(dir) != parent {
		t.Fatalf("scratch directory %q is outside %q", dir, parent)
	}
	if runtime.GOOS != "windows" {
		info, err := f.Stat()
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("private open file: %v %v", info, err)
		}
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("named scratch remained while open: %v", err)
		}
	}
	if _, err := f.WriteString("synthetic archive"); err != nil {
		t.Fatal(err)
	}
	data := make([]byte, len("synthetic archive"))
	if _, err := f.ReadAt(data, 0); err != nil || string(data) != "synthetic archive" {
		t.Fatalf("scratch read after unlink: %q %v", data, err)
	}
	discardVaultScratch(f)
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("scratch cleanup: %v", err)
	}
}

func TestVaultExportReportsAuthContention(t *testing.T) {
	s := newRecallFixture(t).s
	key := seedThrottleKeys(t, s)
	fillAuthSlots(withAuthSlots(t, 1, 20*time.Millisecond))
	req := httptest.NewRequest(http.MethodGet, "/vault/export?tenant_id=t1", nil)
	req.Header.Set(s.config.Auth.APIKeyHeader, key)
	rec := httptest.NewRecorder()
	brokerRoutes(s).ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("status=%d Retry-After=%q", rec.Code, rec.Header().Get("Retry-After"))
	}
}
