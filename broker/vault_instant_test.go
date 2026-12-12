package main

import (
	"context"
	"net/http"
	"testing"
)

func TestVaultImportRequiresExactlyRepresentableInstant(t *testing.T) {
	for _, at := range []string{"2024-03-04T05:06:07.1234567891Z", "2024-03-04 05:06:07.0000000001", "2024-03-04T05:06:07+01:60", "2024-03-04T05:06:07-24:00"} {
		t.Run(at, func(t *testing.T) {
			f := newRecallFixture(t)
			status, resp := importArchiveRaw(t, f.s, "t1", map[string]string{
				"valid.md": unknownTestDoc(vaultMarkdownDoc{ID: "valid", Text: "ok", CreatedAt: "2024-03-04T05:06:07.123456789Z"}),
				"other.md": unknownTestDoc(vaultMarkdownDoc{ID: "other", Text: "other", CreatedAt: at}),
			})
			if status != http.StatusBadRequest || resp["stored"] != float64(0) || f.s.rdb.SCard(context.Background(), vecSetKey("t1")).Val() != 0 {
				t.Fatalf("expected zero-write preflight, got %d %v", status, resp)
			}
		})
	}
}

func TestVaultBackupKeepsPreciseOffsetInstant(t *testing.T) {
	f := newRecallFixture(t)
	const want = "2024-03-04T05:06:07.123456789Z"
	status, resp := importArchiveRaw(t, f.s, "t1", map[string]string{
		"note.md": unknownTestDoc(vaultMarkdownDoc{ID: "note", Text: "note", CreatedAt: "2024-03-04T07:36:07.123456789000+02:30"}),
	})
	if status != http.StatusOK || resp["stored"] != float64(1) {
		t.Fatalf("import: %d %v", status, resp)
	}
	files := exportVault(t, f.s, "t1")
	addRecallTenant(t, f, "t2")
	status, resp = importArchiveRaw(t, f.s, "t2", retenantArchive(files, "t1", "t2"))
	if status != http.StatusOK || resp["stored"] != float64(1) {
		t.Fatalf("restore: %d %v", status, resp)
	}
	fields := f.s.rdb.HGetAll(context.Background(), vecKey("t2", "note")).Val()
	if fields["created_at"] != want || fields["created_at_state"] != "" {
		t.Fatalf("restored time=%q state=%q", fields["created_at"], fields["created_at_state"])
	}
}
