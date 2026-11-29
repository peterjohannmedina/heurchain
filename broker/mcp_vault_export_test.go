package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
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
	if err := s.streamVaultZIP(ctx, &archive, "t1"); err != nil {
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

func TestMCPVaultExportRefusesAnOversizeInlineArchive(t *testing.T) {
	result := mcpVaultExportResult(make([]byte, mcpMaxVaultExportBytes+1))
	if result["isError"] != true {
		t.Fatalf("oversize result = %#v", result)
	}
	body, _ := json.Marshal(result)
	if !bytes.Contains(body, []byte("GET /vault/export")) {
		t.Fatalf("oversize advice missing: %s", body)
	}
}
