package main

import (
	"net/http"
	"testing"
)

func TestVaultEmptyBackupRequiresCompleteManifest(t *testing.T) {
	f := newRecallFixture(t)
	const prefix = `{"format":"heurchain-vault-export","format_version":2,`
	for name, tail := range map[string]string{
		"missing count":              `"records":[]}`,
		"missing rows":               `"count":0}`,
		"missing end":                `"count":0,"records":[]`,
		"extra data":                 `"count":0,"records":[]} {}`,
		"nonempty rows":              `"count":0,"records":[{"id":"missing"}]}`,
		"inconsistent unknown count": `"count":0,"unknown_created_at":1,"records":[]}`,
		"null count":                 `"count":null,"records":[]}`,
		"null records":               `"count":0,"records":null}`,
	} {
		t.Run(name, func(t *testing.T) {
			status, resp := importArchiveRaw(t, f.s, "t1", map[string]string{vaultManifestName: prefix + tail})
			if status != http.StatusBadRequest || resp["stored"] != float64(0) {
				t.Fatalf("status=%d response=%v", status, resp)
			}
		})
	}
}

func TestVaultIncompleteManifestDoesNotEnableLegacyTime(t *testing.T) {
	f := newRecallFixture(t)
	status, resp := importArchiveRaw(t, f.s, "t1", map[string]string{
		vaultManifestName: `{"format":"heurchain-vault-export","count":1,"records":[]`,
		"note.md":         unknownTestDoc(vaultMarkdownDoc{ID: "note", Text: "ambiguous date"}),
	})
	if status != http.StatusBadRequest || resp["stored"] != float64(0) {
		t.Fatalf("status=%d response=%v", status, resp)
	}
}

func TestVaultEmptyLegacyBackupStillRestores(t *testing.T) {
	f := newRecallFixture(t)
	status, resp := importArchiveRaw(t, f.s, "t1", map[string]string{
		vaultManifestName: `{"records":[],"count":0,"format":"heurchain-vault-export","format_version":2}`,
	})
	if status != http.StatusOK || resp["stored"] != float64(0) {
		t.Fatalf("status=%d response=%v", status, resp)
	}
}
