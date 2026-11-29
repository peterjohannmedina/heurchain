package main

import (
	"encoding/base64"
	"fmt"
)

// mcpMaxVaultExportBytes caps the archive heurchain_vault_export returns inline.
// Base64 grows it by a third inside a JSON-RPC message the client must hold in
// memory; larger tenants download GET /vault/export directly.
const mcpMaxVaultExportBytes = 8 << 20

// mcpVaultExportResult wraps the ZIP produced by handleVaultExport as an MCP
// embedded resource. A ZIP is binary: carried in a "text" content item, every
// byte that is not valid UTF-8 is replaced by U+FFFD when the response is
// JSON-encoded, and the archive can no longer be opened.
func mcpVaultExportResult(archive []byte) map[string]interface{} {
	if len(archive) > mcpMaxVaultExportBytes {
		return map[string]interface{}{
			"content": []map[string]string{{"type": "text", "text": fmt.Sprintf(
				"vault export is %d bytes, over the %d-byte limit for an MCP tool result; download it with GET /vault/export using the same API key and tenant",
				len(archive), mcpMaxVaultExportBytes)}},
			"isError": true,
		}
	}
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
