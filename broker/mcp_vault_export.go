package main

import (
	"encoding/base64"
	"fmt"
	"net/http/httptest"
)

// mcpMaxVaultExportBytes caps the archive heurchain_vault_export returns inline.
// Base64 grows it by a third inside a JSON-RPC message the client must hold in
// memory; larger tenants download GET /vault/export directly.
const mcpMaxVaultExportBytes = 8 << 20

var errMCPVaultExportLimit = fmt.Errorf(
	"vault export exceeds the %d-byte limit for an MCP tool result; download it with GET /vault/export using the same API key and tenant",
	mcpMaxVaultExportBytes)

// mcpVaultRecorder bounds the ZIP bytes as they are generated. The ZIP
// writer propagates the first rejected write and stops the export.
type mcpVaultRecorder struct {
	*httptest.ResponseRecorder
	overflow bool
}

func (w *mcpVaultRecorder) Write(p []byte) (int, error) {
	if len(p) > mcpMaxVaultExportBytes-w.Body.Len() {
		w.overflow = true
		return 0, errMCPVaultExportLimit
	}
	return w.ResponseRecorder.Write(p)
}

func (w *mcpVaultRecorder) WriteString(s string) (int, error) {
	if len(s) > mcpMaxVaultExportBytes-w.Body.Len() {
		w.overflow = true
		return 0, errMCPVaultExportLimit
	}
	return w.ResponseRecorder.WriteString(s)
}

// mcpVaultExportResult carries ZIP bytes in an MCP embedded resource.
func mcpVaultExportResult(archive []byte) map[string]interface{} {
	return map[string]interface{}{
		"content": []map[string]interface{}{{
			"type": "resource",
			"resource": map[string]string{
				"uri":      "heurchain://vault/export.zip",
				"mimeType": "application/zip",
				"blob":     base64.StdEncoding.EncodeToString(archive),
			},
		}},
	}
}
