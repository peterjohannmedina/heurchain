package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMCPVaultExportReturnsAZIPResource(t *testing.T) {
	s := newExportTestServer(t)
	ctx := context.Background()
	if err := s.rdb.HSet(ctx, vecKey("t1", "record-1"), map[string]interface{}{
		"text": "exported body", "agent_id": "agent-1", "created_at": "2026-01-02T03:04:05Z",
		"embedding": "[1,0]", "metadata": `{"source":"test"}`,
	}).Err(); err != nil {
		t.Fatal(err)
	}
	if err := s.rdb.SAdd(ctx, vecSetKey("t1"), "record-1").Err(); err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	if err := streamTestVaultZIP(t, s, ctx, &archive, "t1"); err != nil {
		t.Fatal(err)
	}
	result := mcpVaultExportResult(archive.Bytes())
	content, _ := result["content"].([]map[string]interface{})
	if len(content) != 1 || content[0]["type"] != "resource" {
		t.Fatalf("result is not a resource: %#v", result)
	}
	resource, _ := content[0]["resource"].(map[string]string)
	if resource["mimeType"] != "application/zip" {
		t.Fatalf("mimeType = %q", resource["mimeType"])
	}
	blob, err := base64.StdEncoding.DecodeString(resource["blob"])
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(blob), int64(len(blob)))
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, f := range zr.File {
		names[f.Name] = true
	}
	if !names["record-1.md"] || !names[vaultManifestName] {
		t.Fatalf("archive entries = %v", names)
	}
}

func TestMCPVaultExportRecorderStopsAtTheInlineLimit(t *testing.T) {
	rec := &mcpVaultRecorder{ResponseRecorder: httptest.NewRecorder()}
	const chunkSize = 64 << 10
	chunk := make([]byte, chunkSize)
	for count := 0; count < mcpMaxVaultExportBytes/chunkSize; count++ {
		n, err := rec.Write(chunk)
		if n != len(chunk) || err != nil {
			t.Fatalf("write %d: %d %v", count, n, err)
		}
	}
	if n, err := rec.WriteString("x"); n != 0 || !errors.Is(err, errMCPVaultExportLimit) {
		t.Fatalf("overflow write: %d %v", n, err)
	}
	if !rec.overflow || rec.Body.Len() != mcpMaxVaultExportBytes {
		t.Fatalf("overflow=%v stored=%d", rec.overflow, rec.Body.Len())
	}
}

func TestMCPVaultExportLargeTenantUsesDownloadAdvice(t *testing.T) {
	s := newRecallFixture(t).s
	ctx := context.Background()
	random := rand.New(rand.NewSource(24))
	raw := make([]byte, 512<<10)
	for i := 0; i < 20; i++ {
		_, _ = random.Read(raw)
		id := fmt.Sprintf("fixture-doc-%d", i)
		if err := s.rdb.HSet(ctx, vecKey("t1", id), "text", base64.StdEncoding.EncodeToString(raw),
			"metadata", "{}", "created_at", "2026-01-02T03:04:05Z").Err(); err != nil {
			t.Fatal(err)
		}
	}
	req := newMCPFixtureRequest("/mcp/sse", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"heurchain_vault_export","arguments":{}}}`)
	rec := httptest.NewRecorder()
	brokerRoutes(s).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"isError":true`) ||
		!strings.Contains(rec.Body.String(), "GET /vault/export") {
		t.Fatalf("status=%d response=%.300s", rec.Code, rec.Body)
	}
}
