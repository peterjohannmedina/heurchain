package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The receipt lists at most this many conflicting IDs (docs/install.md).
const documentedConflictIDs = 100

type importConflictSummary struct {
	Imported, Skipped, Failed int
	Conflicted                *int
	IDs                       []string `json:"conflicted_ids"`
	Truncated                 *bool    `json:"conflicted_ids_truncated"`
}

// runConflictImport restores archive through the admin import handler. A
// non-nil store replaces the restore write so a test can interleave a writer.
func runConflictImport(t *testing.T, s *Server, archive []byte, store func(context.Context, string, storedVector) (error, error)) importConflictSummary {
	t.Helper()
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASS", "fixture-password")
	req := httptest.NewRequest(http.MethodPost, "/admin/vault/import?tenant_id=t1", bytes.NewReader(archive))
	req.SetBasicAuth("admin", "fixture-password")
	w := httptest.NewRecorder()
	if store == nil {
		s.handleVaultImport(w, req)
	} else {
		s.importVault(w, req, store)
	}
	var got importConflictSummary
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
		t.Fatalf("import reply (%d): %s", w.Code, w.Body)
	}
	return got
}

func checkImportSkips(t *testing.T, s *Server, count, conflicts int, store func(context.Context, string, storedVector) (error, error)) {
	t.Helper()
	got := runConflictImport(t, s, restoreFixtureArchive(t, count), store)
	if got.Imported != 0 || got.Failed != 0 || got.Skipped != count ||
		got.Conflicted == nil || *got.Conflicted != conflicts ||
		got.IDs == nil || len(got.IDs) != min(conflicts, documentedConflictIDs) {
		t.Fatalf("unexpected import receipt: %+v (conflicted=%v)", got, deref(got.Conflicted))
	}
	if conflicts > documentedConflictIDs {
		if got.Truncated == nil || !*got.Truncated {
			t.Fatal("missing truncation marker")
		}
	} else if got.Truncated != nil {
		t.Fatal("unexpected truncation marker")
	}
	for i, id := range got.IDs {
		if id != fmt.Sprintf("doc-%d", i) {
			t.Fatalf("conflict %d: %q", i, id)
		}
	}
	var charged int
	if err := s.db.QueryRow("SELECT COALESCE(SUM(vectors_stored),0) FROM usage_events WHERE event_type='store'").Scan(&charged); err != nil || charged != 0 {
		t.Fatalf("charged %d: %v", charged, err)
	}
}

func deref(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

// An active ID is never replaced by a restore. Only a different body counts as
// a conflict, compared byte for byte with the legacy metadata.text fallback.
func TestVaultImportConflictBody(t *testing.T) {
	for _, tc := range []struct {
		name, body, meta string
		member           bool
		conflicts        int
	}{
		{"same", "restored body doc-0", `{"text":"stale"}`, true, 0},
		{"whitespace", "restored body doc-0 ", `{}`, true, 1},
		{"legacy", "", `{"text":"restored body doc-0"}`, true, 0},
		{"legacy changed", "", `{"text":"original"}`, true, 1},
		{"missing membership", "original", `{}`, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecallFixture(t)
			ctx := context.Background()
			const id = "doc-0"
			seed := storedVector{ID: id, Text: tc.body, Metadata: json.RawMessage(tc.meta), AgentID: "writer", Embedding: []float32{1, 0}}
			if err, idx := f.s.storeWithIndexes(ctx, "t1", seed); err != nil || idx != nil {
				t.Fatalf("seed: %v %v", err, idx)
			}
			key := vecKey("t1", id)
			if !tc.member {
				if err := f.s.rdb.SRem(ctx, vecSetKey("t1"), id).Err(); err != nil {
					t.Fatal(err)
				}
			}
			before, err := f.s.rdb.HGetAll(ctx, key).Result()
			if err != nil {
				t.Fatal(err)
			}
			checkImportSkips(t, f.s, 1, tc.conflicts, nil)
			after, err := f.s.rdb.HGetAll(ctx, key).Result()
			if err != nil || !maps.Equal(before, after) {
				t.Fatal("active record changed")
			}
			requireMemoryKey(t, f.s, memoryVersionsKey("t1", id), 0)
		})
	}
}

func TestVaultImportConflictLimit(t *testing.T) {
	s := newRecallFixture(t).s
	ctx := context.Background()
	for i := 0; i <= documentedConflictIDs; i++ {
		id := fmt.Sprintf("doc-%d", i)
		seed := storedVector{ID: id, Text: "current", Embedding: []float32{1, 0}}
		if err, idx := s.storeWithIndexes(ctx, "t1", seed); err != nil || idx != nil {
			t.Fatalf("seed %s: %v %v", id, err, idx)
		}
	}
	checkImportSkips(t, s, documentedConflictIDs, documentedConflictIDs, nil)
	checkImportSkips(t, s, documentedConflictIDs+1, documentedConflictIDs+1, nil)
	// A replay on the last row does not push the conflict list over its limit.
	last := fmt.Sprintf("doc-%d", documentedConflictIDs)
	replay := storedVector{ID: last, Text: "restored body " + last, Embedding: []float32{1, 0}}
	if err, idx := s.storeWithIndexes(ctx, "t1", replay); err != nil || idx != nil {
		t.Fatalf("seed replay: %v %v", err, idx)
	}
	checkImportSkips(t, s, documentedConflictIDs+1, documentedConflictIDs, nil)
}

// A writer that wins the ID after the lookup, while the restore is embedding,
// keeps its record. The restore is reported as a skip either way.
func TestVaultImportConflictAfterLookup(t *testing.T) {
	for _, tc := range []struct {
		body      string
		conflicts int
	}{{"current", 1}, {"restored body doc-0", 0}} {
		t.Run(tc.body, func(t *testing.T) {
			s := newRecallFixture(t).s
			checkImportSkips(t, s, 1, tc.conflicts, func(ctx context.Context, tenant string, sv storedVector) (error, error) {
				winner := storedVector{ID: sv.ID, Text: tc.body, AgentID: "writer", Embedding: []float32{0, 1}}
				if err := storeVec(ctx, s.rdb, tenant, winner); err != nil {
					t.Fatal(err)
				}
				return s.restoreVaultRecord(ctx, tenant, sv)
			})
			fields, err := s.rdb.HGetAll(context.Background(), vecKey("t1", "doc-0")).Result()
			if err != nil || fields["text"] != tc.body || fields["revision"] != "1" || fields["agent_id"] != "writer" {
				t.Fatal("concurrent writer replaced")
			}
		})
	}
}

// Restoring a tenant's own export over its unchanged active records is a pure
// replay, whatever the bodies contain. Only records edited since export conflict.
func TestVaultImportConflictExportRoundTrip(t *testing.T) {
	f := newRecallFixture(t)
	ctx := context.Background()
	bodies := map[string]string{
		"plain":    "plain body",
		"spaces":   "  leading and trailing  ",
		"newlines": "line one\n\nline two\n",
		"markdown": "## Metadata\nnot the generated block\n---\n",
		"edited":   "original body",
	}
	for id, body := range bodies {
		seed := storedVector{ID: id, Text: body, AgentID: "writer", Embedding: []float32{1, 0}}
		if err, idx := f.s.storeWithIndexes(ctx, "t1", seed); err != nil || idx != nil {
			t.Fatalf("seed %s: %v %v", id, err, idx)
		}
	}
	// A legacy record keeps its body only in metadata.text.
	legacy := storedVector{ID: "legacy", Metadata: json.RawMessage(`{"text":"legacy body"}`), AgentID: "writer", Embedding: []float32{1, 0}}
	if err, idx := f.s.storeWithIndexes(ctx, "t1", legacy); err != nil || idx != nil {
		t.Fatalf("seed legacy: %v %v", err, idx)
	}
	entries := exportVault(t, f.s, "t1")
	edit := storedVector{ID: "edited", Text: "edited after export", AgentID: "writer", Embedding: []float32{1, 0}}
	if err, idx := f.s.storeWithIndexes(ctx, "t1", edit); err != nil || idx != nil {
		t.Fatalf("edit: %v %v", err, idx)
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	got := runConflictImport(t, f.s, buf.Bytes(), nil)
	if got.Imported != 0 || got.Failed != 0 || got.Skipped != len(bodies)+1 ||
		got.Conflicted == nil || *got.Conflicted != 1 || len(got.IDs) != 1 || got.IDs[0] != "edited" {
		t.Fatalf("round trip receipt: %+v (conflicted=%v)", got, deref(got.Conflicted))
	}
	if text, err := f.s.rdb.HGet(ctx, vecKey("t1", "edited"), "text").Result(); err != nil || text != "edited after export" {
		t.Fatalf("edited record: %q, %v", text, err)
	}
}

// Losing active membership must not let a restore of the same body replace the
// rest of the active record. The restore repairs membership and changes nothing else.
func TestVaultImportSameBodyKeepsActiveFields(t *testing.T) {
	const id, created = "doc-0", "2026-01-02T03:04:05Z"
	for _, tc := range []struct {
		name, kind string
		edit       func(*vaultMarkdownDoc)
	}{
		{"re-embedded vector", "", func(*vaultMarkdownDoc) {}},
		{"tags", "", func(d *vaultMarkdownDoc) { d.Tags = []string{"old"} }},
		{"metadata", "", func(d *vaultMarkdownDoc) { d.MetaJSON = []byte(`{"v":"old"}`) }},
		{"agent", "", func(d *vaultMarkdownDoc) { d.AgentID = "other" }},
		{"namespace", "", func(d *vaultMarkdownDoc) { d.Namespace = "self" }},
		{"creation time", "", func(d *vaultMarkdownDoc) { d.CreatedAt = "2020-01-01T00:00:00Z" }},
		{"checkpoint metadata", "checkpoint", func(d *vaultMarkdownDoc) { d.MetaJSON = []byte(`{"v":"old"}`) }},
		{"kind and metadata", "", func(d *vaultMarkdownDoc) {
			d.RecordKind, d.MetaJSON = "checkpoint", []byte(`{"v":"old"}`)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newRecallFixture(t).s
			ctx := context.Background()
			key := vecKey("t1", id)
			seed := storedVector{
				ID: id, Text: "same body", AgentID: "writer", Tags: []string{"new"}, Namespace: "notes",
				CreatedAt: created, Metadata: json.RawMessage(`{"v":"new"}`), RecordKind: tc.kind,
				Embedding: []float32{0, 1}, Model: "fixture",
			}
			if err, idx := s.storeWithIndexes(ctx, "t1", seed); err != nil || idx != nil {
				t.Fatalf("seed: %v %v", err, idx)
			}
			if err := s.rdb.SRem(ctx, vecSetKey("t1"), id).Err(); err != nil {
				t.Fatal(err)
			}
			before := s.rdb.HGetAll(ctx, key).Val()

			doc := vaultMarkdownDoc{
				ID: id, Tenant: "t1", AgentID: "writer", Tags: []string{"new"}, Namespace: "notes",
				CreatedAt: created, MetaJSON: []byte(`{"v":"new"}`), RecordKind: tc.kind, Text: "same body",
			}
			tc.edit(&doc)
			receipt := importArchive(t, s, "t1", map[string]string{"doc.md": doc.render()})
			if receipt["stored"] != 0 || receipt["skipped"] != 1 || receipt["repaired"] != 1 ||
				receipt["failed"] != 0 || receipt["conflicted"] != 0 {
				t.Errorf("receipt: %v", receipt)
			}
			after := s.rdb.HGetAll(ctx, key).Val()
			// Only the repair's own completion marker may be added.
			if after["completed_replay_revision"] == "" {
				t.Error("repair left no completion marker")
			}
			delete(after, "completed_replay_revision")
			if !maps.Equal(before, after) {
				t.Errorf("active record changed\nbefore %v\nafter  %v", before, after)
			}
			if !s.rdb.SIsMember(ctx, vecSetKey("t1"), id).Val() {
				t.Error("membership was not repaired")
			}
			requireMemoryKey(t, s, memoryVersionsKey("t1", id), 0)
			var charged int
			if err := s.db.QueryRow("SELECT COUNT(*) FROM usage_events WHERE event_type='store'").Scan(&charged); err != nil || charged != 0 {
				t.Errorf("charged %d: %v", charged, err)
			}
		})
	}
}
