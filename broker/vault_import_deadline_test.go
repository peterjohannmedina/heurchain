package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A restore that re-embeds for longer than the server's ordinary
// Read/WriteTimeout must still deliver its summary: the handler extends both
// deadlines to the vault window, as export does.
func TestVaultImportOutlivesServerWriteTimeout(t *testing.T) {
	f := newRecallFixture(t)
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASS", "hunter2")
	slowEmbed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(50 * time.Millisecond)
		respondJSON(w, map[string]interface{}{"embedding": []float32{1, 0}})
	}))
	t.Cleanup(slowEmbed.Close)
	f.s.config.Embed.OllamaURL = slowEmbed.URL

	const records = 30 // ~1.5s of embedding against a 1s server timeout
	var archive bytes.Buffer
	zw := zip.NewWriter(&archive)
	for i := 0; i < records; i++ {
		id := fmt.Sprintf("doc-%d", i)
		entry, err := zw.Create(id + ".md")
		if err != nil {
			t.Fatal(err)
		}
		md := buildMarkdown(id, "t1", "agent-1", "2026-01-02T03:04:05Z", []string{"fact"}, "restored body "+id, []byte(`{}`))
		if _, err := entry.Write([]byte(md)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewUnstartedServer(http.HandlerFunc(f.s.handleVaultImport))
	srv.Config.ReadTimeout = time.Second
	srv.Config.WriteTimeout = time.Second
	srv.Start()
	t.Cleanup(srv.Close)

	req, err := http.NewRequest(http.MethodPost, srv.URL+"/admin/vault/import?tenant_id=t1", bytes.NewReader(archive.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth("admin", "hunter2")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("import response lost: %v", err)
	}
	defer resp.Body.Close()
	var summary struct {
		Imported int `json:"imported"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&summary); err != nil {
		t.Fatalf("decode summary (status %d): %v", resp.StatusCode, err)
	}
	if resp.StatusCode != http.StatusOK || summary.Imported != records {
		t.Fatalf("status %d imported %d; want 200 and %d", resp.StatusCode, summary.Imported, records)
	}
}
