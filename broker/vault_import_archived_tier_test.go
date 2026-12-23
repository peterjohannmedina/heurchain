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
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/redis/go-redis/v9"
)

// archivedRestoreFixture restores into a broker that already holds records in
// the archived tier. It counts embedding calls and can interleave a writer
// while a restore is waiting for one.
type archivedRestoreFixture struct {
	*recallFixture
	embeds      atomic.Int32
	duringEmbed func()
}

func newArchivedRestoreFixture(t *testing.T) *archivedRestoreFixture {
	t.Helper()
	f := &archivedRestoreFixture{recallFixture: newRecallFixture(t)}
	embed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		f.embeds.Add(1)
		if f.duringEmbed != nil {
			f.duringEmbed()
		}
		respondJSON(w, map[string]interface{}{"embedding": []float32{1, 0}})
	}))
	t.Cleanup(embed.Close)
	f.s.config.Embed.OllamaURL = embed.URL
	return f
}

func (f *archivedRestoreFixture) put(t *testing.T, tenant string, sv storedVector) {
	t.Helper()
	if sv.Embedding == nil {
		sv.Embedding = []float32{0, 1}
	}
	if err, idx := f.s.storeWithIndexes(context.Background(), tenant, sv); err != nil || idx != nil {
		t.Fatalf("store %s: %v %v", sv.ID, err, idx)
	}
}

func (f *archivedRestoreFixture) archive(t *testing.T, tenant, id string) {
	t.Helper()
	if err := vaultDoc(context.Background(), f.s.rdb, tenant, id); err != nil {
		t.Fatalf("archive %s: %v", id, err)
	}
	requireMemoryKey(t, f.s, vecKey(tenant, id), 0)
	requireMemoryKey(t, f.s, memoryVaultKey(tenant, id), 1)
}

// recordState is everything a restore could disturb about one ID.
type recordState struct {
	active, archived map[string]string
	history          []string
	member           bool
	pending          int64
}

func (f *archivedRestoreFixture) state(t *testing.T, tenant, id string) recordState {
	t.Helper()
	ctx, rdb := context.Background(), f.s.rdb
	return recordState{
		active:   rdb.HGetAll(ctx, vecKey(tenant, id)).Val(),
		archived: rdb.HGetAll(ctx, memoryVaultKey(tenant, id)).Val(),
		history:  rdb.LRange(ctx, memoryVersionsKey(tenant, id), 0, -1).Val(),
		member:   rdb.SIsMember(ctx, vecSetKey(tenant), id).Val(),
		pending:  rdb.ZCard(ctx, semanticPendingKey).Val(),
	}
}

func (f *archivedRestoreFixture) requireState(t *testing.T, tenant, id string, want recordState) {
	t.Helper()
	got := f.state(t, tenant, id)
	if !maps.Equal(got.active, want.active) || !maps.Equal(got.archived, want.archived) {
		t.Errorf("%s/%s changed: active text %d to %d bytes, revision %q to %q; archived text %d to %d bytes, revision %q to %q",
			tenant, id, len(want.active["text"]), len(got.active["text"]), want.active["revision"], got.active["revision"],
			len(want.archived["text"]), len(got.archived["text"]), want.archived["revision"], got.archived["revision"])
	}
	if !slices.Equal(got.history, want.history) {
		t.Errorf("%s/%s history changed: %d to %d entries", tenant, id, len(want.history), len(got.history))
	}
	if got.member != want.member || got.pending != want.pending {
		t.Errorf("%s/%s membership %v to %v, pending index work %d to %d", tenant, id, want.member, got.member, want.pending, got.pending)
	}
}

func (f *archivedRestoreFixture) requireCharged(t *testing.T, embeds int32, vectors int) {
	t.Helper()
	var charged int
	if err := f.s.db.QueryRow(`SELECT COALESCE(SUM(vectors_stored),0) FROM usage_events WHERE event_type='store'`).Scan(&charged); err != nil {
		t.Fatal(err)
	}
	if charged != vectors || f.embeds.Load() != embeds {
		t.Errorf("charged %d vectors and %d embeddings, want %d and %d", charged, f.embeds.Load(), vectors, embeds)
	}
}

func backupDoc(id, text string) vaultMarkdownDoc {
	return vaultMarkdownDoc{
		ID: id, Tenant: "t1", AgentID: "writer", Tags: []string{"backup"}, Namespace: "notes",
		CreatedAt: "2026-01-02T03:04:05Z", MetaJSON: []byte(`{"v":"backup"}`), Text: text,
	}
}

type tierReceipt struct {
	Imported, Stored, Skipped, Failed, Repaired int
	Conflicted                                  int
	IDs                                         []string `json:"conflicted_ids"`
	Truncated                                   bool     `json:"conflicted_ids_truncated"`
}

func (f *archivedRestoreFixture) restore(t *testing.T, tenant string, docs ...vaultMarkdownDoc) tierReceipt {
	t.Helper()
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASS", "fixture-password")
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, doc := range docs {
		doc.Tenant = tenant
		w, err := zw.Create(doc.ID + ".md")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(doc.render())); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/vault/import?tenant_id="+tenant, &buf)
	req.SetBasicAuth("admin", "fixture-password")
	w := httptest.NewRecorder()
	f.s.handleVaultImport(w, req)
	var got tierReceipt
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
		t.Fatalf("restore reply (%d): %s", w.Code, w.Body)
	}
	return got
}

// requireSkips checks a receipt in which every record was skipped and only the
// listed IDs, in archive order, conflicted.
func requireSkips(t *testing.T, got tierReceipt, skipped int, conflicts ...string) {
	t.Helper()
	if got.Imported != 0 || got.Stored != 0 || got.Failed != 0 || got.Repaired != 0 ||
		got.Skipped != skipped || got.Conflicted != len(conflicts) || got.IDs == nil || !slices.Equal(got.IDs, conflicts) || got.Truncated {
		t.Errorf("receipt %+v, want %d skipped with conflicts %v", got, skipped, conflicts)
	}
}

// A restore never replaces, moves or re-dates a record in the archived tier.
// Only a different body is a conflict, by the same comparison as an active ID.
func TestVaultRestoreKeepsArchivedRecord(t *testing.T) {
	const id = "doc"
	big := strings.Repeat("newer archived body ", memoryRevisionByteLimit/20+1024)
	vectorOnly := func(d *vaultMarkdownDoc) {
		d.Text, d.Embedding, d.EmbeddingModel = "", "[0.25,0.5]", "elsewhere"
	}
	for _, tc := range []struct {
		name     string
		first    string // an earlier revision, when set
		current  storedVector
		backup   func(*vaultMarkdownDoc)
		conflict bool
	}{
		{name: "newer body", first: "body", current: storedVector{Text: "newer body"}, conflict: true},
		{name: "body over the history limit", first: "body", current: storedVector{Text: big}, conflict: true},
		{name: "trailing whitespace", current: storedVector{Text: "body "}, conflict: true},
		{name: "same body", current: storedVector{Text: "body"}},
		{name: "same body, newer tags and metadata", first: "earlier", current: storedVector{
			Text: "body", Tags: []string{"new"}, AgentID: "other", Namespace: "self", Metadata: json.RawMessage(`{"v":"new"}`)}},
		{name: "legacy metadata body", current: storedVector{Metadata: json.RawMessage(`{"text":"body"}`)}},
		{name: "legacy metadata body differs", current: storedVector{Metadata: json.RawMessage(`{"text":"newer body"}`)}, conflict: true},
		{name: "text wins over stale metadata text", current: storedVector{Text: "body", Metadata: json.RawMessage(`{"text":"stale"}`)}},
		{name: "checkpoint", current: storedVector{Text: "newer body", RecordKind: "checkpoint"}, conflict: true},
		{name: "vector-only on both sides", backup: vectorOnly},
		{name: "vector-only backup", current: storedVector{Text: "newer body"}, backup: vectorOnly, conflict: true},
		{name: "vector-only archived record", conflict: true},
		{name: "known time against unknown backup", current: storedVector{Text: "body", CreatedAt: "2025-05-06T07:08:09Z"},
			backup: func(d *vaultMarkdownDoc) { d.CreatedAt, d.CreatedAtState = "", "unknown" }},
		{name: "unknown time against known backup", current: storedVector{Text: "body", CreatedAtState: "unknown"}},
		{name: "subsecond time", current: storedVector{Text: "newer body", CreatedAt: "2025-05-06T07:08:09.123456789Z"}, conflict: true},
	} {
		for _, dangling := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/dangling membership %v", tc.name, dangling), func(t *testing.T) {
				f := newArchivedRestoreFixture(t)
				if tc.first != "" {
					f.put(t, "t1", storedVector{ID: id, Text: tc.first})
				}
				sv := tc.current
				sv.ID = id
				f.put(t, "t1", sv)
				f.archive(t, "t1", id)
				if dangling {
					if err := f.s.rdb.SAdd(context.Background(), vecSetKey("t1"), id).Err(); err != nil {
						t.Fatal(err)
					}
				}
				before := f.state(t, "t1", id)
				if before.archived["text"] != sv.Text || (sv.CreatedAt != "" && before.archived["created_at"] != sv.CreatedAt) ||
					before.archived["created_at_state"] != sv.CreatedAtState {
					t.Fatal("archived fixture does not hold the seeded record")
				}

				doc := backupDoc(id, "body")
				if tc.backup != nil {
					tc.backup(&doc)
				}
				var conflicts []string
				if tc.conflict {
					conflicts = []string{id}
				}
				requireSkips(t, f.restore(t, "t1", doc), 1, conflicts...)
				f.requireState(t, "t1", id, before)
				f.requireCharged(t, 0, 0)
			})
		}
	}
}

// History that is already at its count or byte limit loses nothing to a restore.
func TestVaultRestoreKeepsArchivedHistoryAtItsLimits(t *testing.T) {
	const id = "doc"
	for _, tc := range []struct {
		name               string
		revisions, padding int
		entries            int
	}{
		{"revision count", memoryRevisionRetention + 1, 0, memoryRevisionRetention},
		{"byte limit", 4, 340 << 10, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newArchivedRestoreFixture(t)
			for i := 0; i < tc.revisions; i++ {
				f.put(t, "t1", storedVector{ID: id, Text: fmt.Sprintf("revision %d %s", i, strings.Repeat("x", tc.padding))})
			}
			f.archive(t, "t1", id)
			before := f.state(t, "t1", id)
			if len(before.history) != tc.entries {
				t.Fatalf("history holds %d entries, want %d", len(before.history), tc.entries)
			}
			requireSkips(t, f.restore(t, "t1", backupDoc(id, "body")), 1, id)
			f.requireState(t, "t1", id, before)
		})
	}
}

func TestVaultRestoreKeepsForgottenArchivedID(t *testing.T) {
	const id = "doc"
	for _, residue := range []bool{false, true} {
		t.Run(fmt.Sprintf("residue %v", residue), func(t *testing.T) {
			f := newArchivedRestoreFixture(t)
			ctx := context.Background()
			f.put(t, "t1", storedVector{ID: id, Text: "newer body"})
			f.archive(t, "t1", id)
			if _, _, err := forgetMemory(ctx, f.s.rdb, "t1", id, 1); err != nil {
				t.Fatal(err)
			}
			if residue {
				if err := f.s.rdb.HSet(ctx, memoryVaultKey("t1", id), "text", "newer body", "metadata", "{}").Err(); err != nil {
					t.Fatal(err)
				}
			}
			before := f.state(t, "t1", id)
			got := f.restore(t, "t1", backupDoc(id, "body"))
			if got.Failed != 1 || got.Skipped != 0 || got.Conflicted != 0 || got.Stored != 0 {
				t.Errorf("forgotten ID receipt: %+v", got)
			}
			f.requireState(t, "t1", id, before)
			requireMemoryKey(t, f.s, memoryTombstoneKey("t1", id), 1)
			f.requireCharged(t, 0, 0)
		})
	}

	// Forgotten while the restore is embedding.
	t.Run("during embedding", func(t *testing.T) {
		f := newArchivedRestoreFixture(t)
		f.duringEmbed = func() {
			ctx := context.Background()
			err := storeVec(ctx, f.s.rdb, "t1", storedVector{ID: id, Text: "newer body", Embedding: []float32{0, 1}})
			if err == nil {
				err = vaultDoc(ctx, f.s.rdb, "t1", id)
			}
			if err == nil {
				_, _, err = forgetMemory(ctx, f.s.rdb, "t1", id, 1)
			}
			if err != nil {
				t.Error(err)
			}
		}
		if got := f.restore(t, "t1", backupDoc(id, "body")); got.Failed != 1 || got.Stored != 0 || got.Skipped != 0 {
			t.Errorf("forgotten ID receipt: %+v", got)
		}
		requireMemoryKey(t, f.s, vecKey("t1", id), 0)
		requireMemoryKey(t, f.s, memoryVaultKey("t1", id), 0)
	})
}

// Another tenant's archived record with the same ID neither blocks a restore
// nor is touched by it.
func TestVaultRestoreArchivedIDIsTenantScoped(t *testing.T) {
	f := newArchivedRestoreFixture(t)
	if _, err := f.s.db.Exec(`INSERT INTO tenants (id, name, email) VALUES ('t2', 'Other fixture', 'other@example.test')`); err != nil {
		t.Fatal(err)
	}
	const id = "doc"
	f.put(t, "t1", storedVector{ID: id, Text: "newer body"})
	f.archive(t, "t1", id)
	before := f.state(t, "t1", id)

	got := f.restore(t, "t2", backupDoc(id, "body"))
	if got.Imported != 1 || got.Stored != 1 || got.Skipped != 0 || got.Conflicted != 0 {
		t.Errorf("other tenant receipt: %+v", got)
	}
	other := f.state(t, "t2", id)
	if other.active["text"] != "body" || !other.member || len(other.archived) != 0 {
		t.Errorf("other tenant record: %+v", other)
	}
	requireSkips(t, f.restore(t, "t1", backupDoc(id, "body")), 1, id)
	f.requireState(t, "t1", id, before)
	f.requireState(t, "t2", id, other)
	f.requireCharged(t, 1, 1)
}

// The active record decides when both tiers hold the ID, and neither copy is
// written. A checkpoint upgrade of the active record still leaves the archived
// copy alone.
func TestVaultRestoreBothTiers(t *testing.T) {
	const id = "doc"
	seed := func(t *testing.T, active, archived string) *archivedRestoreFixture {
		f := newArchivedRestoreFixture(t)
		f.put(t, "t1", storedVector{ID: id, Text: archived})
		f.archive(t, "t1", id)
		copied := f.state(t, "t1", id).archived
		f.put(t, "t1", storedVector{ID: id, Text: active, AgentID: "writer", Tags: []string{"backup"},
			Metadata: json.RawMessage(`{"v":"backup"}`)})
		if err := f.s.rdb.HSet(context.Background(), memoryVaultKey("t1", id), copied).Err(); err != nil {
			t.Fatal(err)
		}
		return f
	}
	t.Run("active replay", func(t *testing.T) {
		f := seed(t, "body", "newer body")
		before := f.state(t, "t1", id)
		requireSkips(t, f.restore(t, "t1", backupDoc(id, "body")), 1)
		f.requireState(t, "t1", id, before)
	})
	t.Run("active conflict", func(t *testing.T) {
		f := seed(t, "newer body", "body")
		before := f.state(t, "t1", id)
		requireSkips(t, f.restore(t, "t1", backupDoc(id, "body")), 1, id)
		f.requireState(t, "t1", id, before)
	})
	t.Run("checkpoint upgrade", func(t *testing.T) {
		f := seed(t, "body", "newer body")
		if err := f.s.rdb.SRem(context.Background(), vecSetKey("t1"), id).Err(); err != nil {
			t.Fatal(err)
		}
		before := f.state(t, "t1", id)
		doc := backupDoc(id, "body")
		doc.RecordKind, doc.CreatedAt = "checkpoint", before.active["created_at"]
		if got := f.restore(t, "t1", doc); got.Stored != 1 || got.Conflicted != 0 {
			t.Errorf("upgrade receipt: %+v", got)
		}
		after := f.state(t, "t1", id)
		if after.active["record_kind"] != "checkpoint" || !maps.Equal(after.archived, before.archived) {
			t.Errorf("active kind %q, archived text %q", after.active["record_kind"], after.archived["text"])
		}
	})
}

// The early check cannot settle a race, so the write decides again: whatever
// tier the winner is in when the write runs, it is kept.
func TestVaultRestoreRacesWithTierMoves(t *testing.T) {
	const id = "doc"
	ctx := context.Background()
	for _, step := range []string{"archived", "reactivated", "reactivation in progress"} {
		for _, body := range []string{"body", "newer body"} {
			t.Run(step+"/"+body, func(t *testing.T) {
				f := newArchivedRestoreFixture(t)
				var before recordState
				f.duringEmbed = func() {
					sv := storedVector{ID: id, Text: body, Embedding: []float32{0, 1}}
					err, idx := f.s.storeWithIndexes(ctx, "t1", sv)
					if err == nil && idx == nil {
						err = vaultDoc(ctx, f.s.rdb, "t1", id)
					}
					if err == nil && step == "reactivated" {
						err = rehydrateVaultDoc(ctx, f.s.rdb, "t1", id)
					}
					if err == nil && step == "reactivation in progress" {
						err = restoreActiveFromVault(ctx, f.s.rdb, "t1", id, f.s.rdb.HGetAll(ctx, memoryVaultKey("t1", id)).Val())
					}
					if err != nil || idx != nil {
						t.Errorf("interleaved writer: %v %v", err, idx)
					}
					before = f.state(t, "t1", id)
				}
				var conflicts []string
				if body != "body" {
					conflicts = []string{id}
				}
				requireSkips(t, f.restore(t, "t1", backupDoc(id, "body")), 1, conflicts...)
				f.requireState(t, "t1", id, before)
				f.requireCharged(t, 1, 0)
			})
		}
	}

	// A same-body active record without membership passes the early check so its
	// membership can be repaired. A sweep then archives it.
	t.Run("lost membership, then archived", func(t *testing.T) {
		f := newArchivedRestoreFixture(t)
		f.put(t, "t1", storedVector{ID: id, Text: "body", Tags: []string{"new"}})
		if err := f.s.rdb.SRem(ctx, vecSetKey("t1"), id).Err(); err != nil {
			t.Fatal(err)
		}
		var before recordState
		f.duringEmbed = func() {
			if err := vaultDoc(ctx, f.s.rdb, "t1", id); err != nil {
				t.Error(err)
			}
			before = f.state(t, "t1", id)
		}
		requireSkips(t, f.restore(t, "t1", backupDoc(id, "body")), 1)
		f.requireState(t, "t1", id, before)
		f.requireCharged(t, 1, 0)
	})

	// The sweep lands between the early check and the active-record read.
	t.Run("archived after the early check", func(t *testing.T) {
		f := newArchivedRestoreFixture(t)
		f.put(t, "t1", storedVector{ID: id, Text: "body", Tags: []string{"new"}})
		var before recordState
		f.s.rdb.AddHook(&afterScriptOnce{key: vecKey("t1", id), do: func(redis.Cmder) {
			if err := vaultDoc(ctx, f.s.rdb, "t1", id); err != nil {
				t.Error(err)
			}
			before = f.state(t, "t1", id)
		}})
		requireSkips(t, f.restore(t, "t1", backupDoc(id, "body")), 1)
		f.requireState(t, "t1", id, before)
	})
}

// afterScriptOnce runs do once, after the first successful script whose first
// key is key.
type afterScriptOnce struct {
	key string
	do  func(redis.Cmder)
}

func (h *afterScriptOnce) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *afterScriptOnce) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (h *afterScriptOnce) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		if args := cmd.Args(); err == nil && h.do != nil && strings.HasPrefix(cmd.Name(), "eval") && len(args) > 3 && args[3] == h.key {
			do := h.do
			h.do = nil
			do(cmd)
			return cmd.Err()
		}
		return err
	}
}

// Redis may run a write whose reply is lost, and the client then sends it
// again. If a sweep archived the record in between, the restore did store it.
func TestVaultRestoreResentWriteAfterSweep(t *testing.T) {
	f := newArchivedRestoreFixture(t)
	ctx := context.Background()
	const id = "doc"
	var before recordState
	f.duringEmbed = func() {
		f.s.rdb.AddHook(&afterScriptOnce{key: vecKey("t1", id), do: func(cmd redis.Cmder) {
			if _, err := moveSelectedToVault(ctx, f.s.rdb, "t1", id, 0, nil); err != nil {
				t.Error(err)
			}
			before = f.state(t, "t1", id)
			if err := f.s.rdb.Process(ctx, cmd); err != nil {
				t.Error(err)
			}
		}})
	}
	got := f.restore(t, "t1", backupDoc(id, "body"))
	if got.Stored != 1 || got.Imported != 0 || got.Skipped != 0 || got.Conflicted != 0 || got.Failed != 0 {
		t.Errorf("resent write receipt: %+v", got)
	}
	if before.archived["text"] != "body" {
		t.Fatal("the first write was not archived")
	}
	after := f.state(t, "t1", id)
	if !maps.Equal(after.archived, before.archived) || len(after.active) != 0 || after.member || len(after.history) != 0 {
		t.Errorf("resent write changed the archived record: %+v", after)
	}
	f.requireCharged(t, 1, 1)
}

// Restores running against live sweeps and reactivations never win.
func TestVaultRestoreConcurrentTierMoves(t *testing.T) {
	f := newArchivedRestoreFixture(t)
	ctx := context.Background()
	const id = "doc"
	f.put(t, "t1", storedVector{ID: id, Text: "newer body"})
	stop := make(chan struct{})
	var moves sync.WaitGroup
	moves.Add(1)
	go func() {
		defer moves.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if err := vaultDoc(ctx, f.s.rdb, "t1", id); err != nil {
				t.Errorf("sweep: %v", err)
				return
			}
			if err := rehydrateVaultDoc(ctx, f.s.rdb, "t1", id); err != nil {
				t.Errorf("reactivate: %v", err)
				return
			}
		}
	}()
	for i := 0; i < 40; i++ {
		requireSkips(t, f.restore(t, "t1", backupDoc(id, "body")), 1, id)
	}
	close(stop)
	moves.Wait()
	after := f.state(t, "t1", id)
	if after.active["text"] != "newer body" || after.active["revision"] != "1" || len(after.history) != 0 {
		t.Errorf("record after concurrent restores: text=%q revision=%q history=%d", after.active["text"], after.active["revision"], len(after.history))
	}
	f.requireCharged(t, 0, 0)
}

// Conflicts in both tiers share one bounded list.
func TestVaultRestoreArchivedConflictLimit(t *testing.T) {
	f := newArchivedRestoreFixture(t)
	var docs []vaultMarkdownDoc
	var ids []string
	for i := 0; i <= documentedConflictIDs; i++ {
		id := fmt.Sprintf("doc-%d", i)
		f.put(t, "t1", storedVector{ID: id, Text: "newer body"})
		if i != 1 {
			f.archive(t, "t1", id)
		}
		docs, ids = append(docs, backupDoc(id, "body")), append(ids, id)
	}
	requireSkips(t, f.restore(t, "t1", docs[:documentedConflictIDs]...), documentedConflictIDs, ids[:documentedConflictIDs]...)
	got := f.restore(t, "t1", docs...)
	if got.Skipped != len(docs) || got.Conflicted != len(docs) || !got.Truncated || !slices.Equal(got.IDs, ids[:documentedConflictIDs]) {
		t.Errorf("truncated receipt: skipped=%d conflicted=%d listed=%d truncated=%v", got.Skipped, got.Conflicted, len(got.IDs), got.Truncated)
	}
	f.requireCharged(t, 0, 0)
}

// Strict embedding input must not refuse an archive over a record that will be
// skipped without embedding.
func TestVaultRestoreStrictInputSkipsArchivedRecord(t *testing.T) {
	f := newArchivedRestoreFixture(t)
	f.s.config.Embed.StrictInput = true
	const id = "doc"
	f.put(t, "t1", storedVector{ID: id, Text: "newer body"})
	f.archive(t, "t1", id)
	before := f.state(t, "t1", id)
	requireSkips(t, f.restore(t, "t1", backupDoc(id, strings.Repeat("x", maxEmbedTextBytes+1))), 1, id)
	f.requireState(t, "t1", id, before)
	f.requireCharged(t, 0, 0)
}

// Restoring into an empty tenant is unchanged: entries exported from either
// tier become active records and keep their creation times.
func TestVaultRestoreIntoEmptyTenantFromBothTiers(t *testing.T) {
	f := newArchivedRestoreFixture(t)
	ctx := context.Background()
	seeds := map[string]storedVector{
		"known":     {Text: "known body", CreatedAt: "2025-05-06T07:08:09Z"},
		"unknown":   {Text: "unknown body", CreatedAtState: "unknown"},
		"subsecond": {Text: "subsecond body", CreatedAt: "2025-05-06T07:08:09.123456789Z"},
	}
	want := map[string]storedVector{}
	for name, sv := range seeds {
		for _, tier := range []string{"active", "archived"} {
			sv.ID = tier + "-" + name
			f.put(t, "t1", sv)
			if tier == "archived" {
				f.archive(t, "t1", sv.ID)
			}
			want[sv.ID] = sv
		}
	}
	backup := exportVault(t, f.s, "t1")
	for id := range want {
		if err := f.s.rdb.Del(ctx, vecKey("t1", id), memoryVaultKey("t1", id)).Err(); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.s.rdb.Del(ctx, vecSetKey("t1")).Err(); err != nil {
		t.Fatal(err)
	}

	got := importArchive(t, f.s, "t1", backup)
	if got["imported"] != len(want) || got["stored"] != len(want) || got["skipped"] != 0 || got["conflicted"] != 0 || got["failed"] != 0 {
		t.Errorf("receipt: %v", got)
	}
	for id, sv := range want {
		state := f.state(t, "t1", id)
		if state.active["text"] != sv.Text || state.active["created_at"] != sv.CreatedAt || state.active["created_at_state"] != sv.CreatedAtState ||
			!state.member || len(state.archived) != 0 {
			t.Errorf("%s restored as %+v", id, state)
		}
	}
	f.requireCharged(t, int32(len(want)), len(want))
}

// Only a restore defers to the archived tier. An ordinary store still
// reactivates the ID with a new revision and keeps the old body in history.
func TestOrdinaryStoreStillReactivatesArchivedID(t *testing.T) {
	for _, text := range []string{"body", "newer body"} {
		t.Run(text, func(t *testing.T) {
			f := newArchivedRestoreFixture(t)
			const id = "doc"
			f.store(t, id, "body", "writer", []string{"fixture"}, 1)
			f.archive(t, "t1", id)
			f.store(t, id, text, "writer", []string{"fixture"}, 1)
			after := f.state(t, "t1", id)
			if after.active["text"] != text || after.active["revision"] != "2" || !after.member || len(after.archived) != 0 || len(after.history) != 1 {
				t.Errorf("after store: %+v", after)
			}
		})
	}
}
