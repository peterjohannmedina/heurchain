package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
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
	archive := restoreFixtureArchive(t, records)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(f.s.handleVaultImport))
	srv.Config.ReadTimeout = time.Second
	srv.Config.WriteTimeout = time.Second
	srv.Start()
	t.Cleanup(srv.Close)

	req, err := http.NewRequest(http.MethodPost, srv.URL+"/admin/vault/import?tenant_id=t1", bytes.NewReader(archive))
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

func restoreFixtureArchive(t *testing.T, records int) []byte {
	t.Helper()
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

	return archive.Bytes()
}

func TestVaultImportPartialReceiptAndAccounting(t *testing.T) {
	for _, mode := range []string{"deadline", "disconnect"} {
		t.Run(mode, func(t *testing.T) {
			f := newRecallFixture(t)
			f.s.config.Server.VaultExportTimeout = 2
			t.Setenv("ADMIN_USER", "admin")
			t.Setenv("ADMIN_PASS", "fixture-password")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			releaseLock := make(chan struct{})
			defer close(releaseLock)
			var calls atomic.Int32
			embed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					respondJSON(w, map[string]interface{}{"embedding": []float32{1, 0}})
					return
				}
				if mode == "deadline" {
					// A store queued behind a concurrent writer must stop when
					// its work budget expires and still return the receipt.
					unlock := lockMemoryTenant("t1")
					go func() {
						<-releaseLock
						unlock()
					}()
					respondJSON(w, map[string]interface{}{"embedding": []float32{0, 1}})
					return
				}
				cancel()
				// Consume the small request before awaiting cancellation so the
				// server can notice the client's connection closing.
				var payload map[string]interface{}
				_ = json.NewDecoder(r.Body).Decode(&payload)
				<-r.Context().Done()
			}))
			t.Cleanup(embed.Close)
			f.s.config.Embed.OllamaURL = embed.URL
			done := make(chan struct{})
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				f.s.handleVaultImport(w, r)
			})
			srv := httptest.NewUnstartedServer(handler)
			srv.Config.ReadTimeout = time.Second
			srv.Config.WriteTimeout = time.Second
			srv.Start()
			t.Cleanup(srv.Close)

			req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/admin/vault/import?tenant_id=t1", bytes.NewReader(restoreFixtureArchive(t, 3)))
			if err != nil {
				t.Fatal(err)
			}
			req.SetBasicAuth("admin", "fixture-password")
			resp, err := srv.Client().Do(req)
			reason := "context deadline exceeded"
			wantFailed := 0
			if mode == "deadline" {
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				var receipt struct {
					Imported, Skipped, Failed int
					Interruption              string
				}
				if err := json.NewDecoder(resp.Body).Decode(&receipt); err != nil {
					t.Fatal(err)
				}
				if resp.StatusCode != http.StatusGatewayTimeout || receipt.Imported != 1 ||
					receipt.Skipped != 0 || receipt.Failed != wantFailed || receipt.Interruption != reason {
					t.Fatalf("status %d receipt %+v", resp.StatusCode, receipt)
				}
			} else {
				if err == nil {
					resp.Body.Close()
					t.Fatal("expected the client request to be canceled")
				}
				reason = "context canceled"
				wantFailed = 1
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("restore did not finish")
			}
			if n := f.s.rdb.SCard(context.Background(), vecSetKey("t1")).Val(); n != 1 {
				t.Fatalf("active restore count %d, want 1", n)
			}
			var success, accounted int
			var details string
			if err := f.s.db.QueryRow(`SELECT success, details FROM audit_log WHERE action='vault.import'`).Scan(&success, &details); err != nil {
				t.Fatal(err)
			}
			if success != 0 || !strings.Contains(details, fmt.Sprintf("imported=1 skipped=0 failed=%d unconfirmed=0", wantFailed)) || !strings.Contains(details, reason) {
				t.Fatalf("audit success=%d details=%q", success, details)
			}
			if err := f.s.db.QueryRow(`SELECT SUM(vectors_stored) FROM usage_events WHERE tenant_id='t1' AND event_type='store'`).Scan(&accounted); err != nil || accounted != 1 {
				t.Fatalf("usage count=%d err=%v", accounted, err)
			}
		})
	}
}

func TestVaultImportAccountsForUnconfirmedWritesWithLiveContext(t *testing.T) {
	s := newRecallFixture(t).s
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASS", "fixture-password")
	store := func(ctx context.Context, tenant string, sv storedVector) (error, error) {
		if ctx.Err() != nil {
			t.Fatalf("mock outcome must occur within the restore budget: %v", ctx.Err())
		}
		switch sv.ID {
		case "doc-0":
			return s.storeWithIndexes(ctx, tenant, sv)
		case "doc-1":
			return &memoryWriteUnconfirmed{cause: io.EOF, indexRevision: "fixture-no-reply"}, nil
		case "doc-2":
			return errMemoryForgotten, nil
		default:
			// Seed a normal record. The fixture supplies the lost-reply
			// outcome locally, without dropping any actual Redis responses.
			if err := storeVec(ctx, s.rdb, tenant, sv); err != nil {
				t.Fatal(err)
			}
			field, _, err := readMemoryFields(ctx, s.rdb, tenant, sv.ID)
			if err != nil {
				t.Fatal(err)
			}
			revision := "different-fixture-revision"
			if sv.ID == "doc-3" {
				revision = field["index_revision"]
			}
			outcome := &memoryWriteUnconfirmed{cause: io.ErrUnexpectedEOF, indexRevision: revision}
			return s.reconcileVaultWrite(ctx, tenant, sv, outcome)
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/vault/import?tenant_id=t1", bytes.NewReader(restoreFixtureArchive(t, 5)))
	req.SetBasicAuth("admin", "fixture-password")
	resp := httptest.NewRecorder()
	s.importVault(resp, req, store)
	var receipt struct{ Imported, Failed, Skipped, Unconfirmed int }
	if err := json.Unmarshal(resp.Body.Bytes(), &receipt); err != nil {
		t.Fatal(err)
	}
	if resp.Code != http.StatusOK || receipt.Imported != 2 || receipt.Failed != 1 || receipt.Skipped != 0 || receipt.Unconfirmed != 2 {
		t.Fatalf("status=%d receipt=%+v", resp.Code, receipt)
	}
	var success, accounted int
	var details string
	if err := s.db.QueryRow(`SELECT success, details FROM audit_log WHERE action='vault.import'`).Scan(&success, &details); err != nil {
		t.Fatal(err)
	}
	if success != 0 || !strings.Contains(details, "imported=2 skipped=0 failed=1 unconfirmed=2") {
		t.Fatalf("audit success=%d details=%q", success, details)
	}
	if err := s.db.QueryRow(`SELECT SUM(vectors_stored) FROM usage_events WHERE tenant_id='t1' AND event_type='store'`).Scan(&accounted); err != nil || accounted != 2 {
		t.Fatalf("usage count=%d err=%v", accounted, err)
	}
}

func TestVaultWriteBoundaryRecognizesCancellationBeforeDispatch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := storeMemoryFields(ctx, nil, "t1", storedVector{ID: "doc-1"}, map[string]interface{}{})
	var uncertain *memoryWriteUnconfirmed
	if !errors.Is(err, errMemoryWriteNotStarted) || !errors.Is(err, context.Canceled) || errors.As(err, &uncertain) {
		t.Fatalf("pre-dispatch outcome: %v", err)
	}
}

func TestVaultImportReconcilesOnlyCompletedExactWrites(t *testing.T) {
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASS", "fixture-password")
	for _, tc := range []struct {
		name      string
		confirmed bool
	}{
		{"complete", true},
		{"missing membership", false},
		{"missing completion stamp", false},
		{"archived", true},
		{"rehydrated", true},
		{"rehydration in progress", false},
		{"superseded", false},
		{"forgotten", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newRecallFixture(t).s
			req := httptest.NewRequest(http.MethodPost, "/admin/vault/import?tenant_id=t1", bytes.NewReader(restoreFixtureArchive(t, 1)))
			req.SetBasicAuth("admin", "fixture-password")
			resp := httptest.NewRecorder()
			s.importVault(resp, req, func(ctx context.Context, tenant string, sv storedVector) (error, error) {
				if err := storeVec(ctx, s.rdb, tenant, sv); err != nil {
					t.Fatal(err)
				}
				key := vecKey(tenant, sv.ID)
				op, err := s.rdb.HGet(ctx, key, "index_revision").Result()
				if err != nil || op == "" {
					t.Fatalf("fixture operation: %q %v", op, err)
				}
				// Model ordinary lifecycle transitions or an incomplete fixture
				// state directly. The acknowledgement outcome is always mocked.
				switch tc.name {
				case "complete":
					member := semanticMember(tenant, sv.ID)
					if err := s.rdb.ZScore(ctx, semanticPendingKey, member).Err(); err != nil {
						t.Fatal("committed store did not enqueue indexing:", err)
					}
					if err := reindexActiveDoc(ctx, s.rdb, tenant, sv.ID); err != nil {
						t.Fatal(err)
					}
					if pending := s.rdb.ZCard(ctx, semanticPendingKey).Val(); pending != 0 {
						t.Fatalf("indexing work still pending: %d", pending)
					}
				case "missing membership":
					err = s.rdb.SRem(ctx, vecSetKey(tenant), sv.ID).Err()
				case "missing completion stamp":
					err = s.rdb.HDel(ctx, key, "completed_index_revision").Err()
				case "archived", "rehydrated", "rehydration in progress":
					err = vaultDoc(ctx, s.rdb, tenant, sv.ID)
					if err == nil && tc.name == "rehydrated" {
						err = rehydrateVaultDoc(ctx, s.rdb, tenant, sv.ID)
					}
					if err == nil && tc.name == "rehydration in progress" {
						var archived map[string]string
						archived, err = s.rdb.HGetAll(ctx, memoryVaultKey(tenant, sv.ID)).Result()
						if err == nil {
							err = restoreActiveFromVault(ctx, s.rdb, tenant, sv.ID, archived)
						}
					}
				case "superseded":
					sv.Text = "A newer fixture revision"
					err = storeVec(ctx, s.rdb, tenant, sv)
				case "forgotten":
					_, _, err = forgetMemory(ctx, s.rdb, tenant, sv.ID, 1)
				}
				if err != nil {
					t.Fatal(err)
				}
				return s.reconcileVaultWrite(ctx, tenant, sv, &memoryWriteUnconfirmed{cause: io.EOF, indexRevision: op})
			})

			imported, stored, unconfirmed := 0, 0, 1
			if tc.confirmed {
				imported, stored, unconfirmed = 1, 1, 0
			}
			if tc.name == "archived" {
				// Confirmed storage in the cold vault is not an active index.
				imported = 0
			}
			var receipt struct{ Imported, Stored, Failed, Skipped, Unconfirmed int }
			if err := json.Unmarshal(resp.Body.Bytes(), &receipt); err != nil {
				t.Fatal(err)
			}
			if resp.Code != http.StatusOK || receipt.Imported != imported || receipt.Stored != stored ||
				receipt.Unconfirmed != unconfirmed || receipt.Failed != 0 || receipt.Skipped != 0 {
				t.Fatalf("status=%d receipt=%+v", resp.Code, receipt)
			}
			var success, accounted int
			var details string
			if err := s.db.QueryRow(`SELECT success, details FROM audit_log WHERE action='vault.import'`).Scan(&success, &details); err != nil {
				t.Fatal(err)
			}
			wantDetails := fmt.Sprintf("imported=%d skipped=0 failed=0 unconfirmed=%d", imported, unconfirmed)
			wantSuccess := 0
			if tc.confirmed {
				wantSuccess = 1
			}
			if success != wantSuccess || !strings.Contains(details, wantDetails) {
				t.Fatalf("audit success=%d want=%d details=%q", success, wantSuccess, details)
			}
			if err := s.db.QueryRow(`SELECT COALESCE(SUM(vectors_stored), 0) FROM usage_events WHERE tenant_id='t1' AND event_type='store'`).Scan(&accounted); err != nil || accounted != stored {
				t.Fatalf("usage count=%d err=%v", accounted, err)
			}
		})
	}
}

func TestVaultImportRepairDoesNotConfirmEarlierUncertainWrite(t *testing.T) {
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASS", "fixture-password")
	ctx := context.Background()
	for _, mockedReplyLoss := range []bool{false, true} {
		t.Run(fmt.Sprintf("lost reply=%t", mockedReplyLoss), func(t *testing.T) {
			s := newRecallFixture(t).s
			const tenant, id = "t1", "doc-0"
			key := vecKey(tenant, id)
			archive := restoreFixtureArchive(t, 1)
			newRequest := func() *http.Request {
				req := httptest.NewRequest(http.MethodPost, "/admin/vault/import?tenant_id="+tenant, bytes.NewReader(archive))
				req.SetBasicAuth("admin", "fixture-password")
				return req
			}
			// Seed the original record without publishing a confirmed import.
			var original string
			s.importVault(httptest.NewRecorder(), newRequest(), func(ctx context.Context, tenant string, sv storedVector) (error, error) {
				if err := storeVec(ctx, s.rdb, tenant, sv); err != nil {
					t.Fatal(err)
				}
				original = s.rdb.HGet(ctx, key, "index_revision").Val()
				if err := s.rdb.HDel(ctx, key, "completed_index_revision").Err(); err != nil {
					t.Fatal(err)
				}
				if err := s.rdb.SRem(ctx, vecSetKey(tenant), id).Err(); err != nil {
					t.Fatal(err)
				}
				return &memoryWriteUnconfirmed{cause: io.EOF, indexRevision: original}, nil
			})

			resp := httptest.NewRecorder()
			s.importVault(resp, newRequest(), func(ctx context.Context, tenant string, sv storedVector) (error, error) {
				storeErr, indexErr := s.storeWithIndexes(ctx, tenant, sv)
				if storeErr != nil || indexErr != nil || sv.Receipt.Changed {
					t.Fatalf("repair result %+v store=%v index=%v", sv.Receipt, storeErr, indexErr)
				}
				repair := s.rdb.HGet(ctx, key, "completed_replay_revision").Val()
				if original == "" || repair == "" || repair == original {
					t.Fatalf("original=%q repair=%q", original, repair)
				}
				prior := &memoryWriteUnconfirmed{cause: io.EOF, indexRevision: original}
				if err, _ := s.reconcileVaultWrite(ctx, tenant, sv, prior); !errors.Is(err, prior) {
					t.Fatalf("repair confirmed the earlier write: %v", err)
				}
				if mockedReplyLoss {
					return s.reconcileVaultWrite(ctx, tenant, sv, &memoryWriteUnconfirmed{cause: io.EOF, indexRevision: repair})
				}
				return nil, nil
			})
			var receipt struct{ Imported, Failed, Skipped, Unconfirmed int }
			if err := json.Unmarshal(resp.Body.Bytes(), &receipt); err != nil || resp.Code != http.StatusOK ||
				receipt.Imported != 0 || receipt.Failed != 0 || receipt.Skipped != 1 || receipt.Unconfirmed != 0 {
				t.Fatalf("status=%d receipt=%+v err=%v", resp.Code, receipt, err)
			}
			if n := s.rdb.SIsMember(ctx, vecSetKey(tenant), id).Val(); !n {
				t.Fatal("repair left the record outside the active set")
			}
			if revision := s.rdb.HGet(ctx, key, "revision").Val(); revision != "1" {
				t.Fatalf("repair created revision %s", revision)
			}
			var imports, successful, charged int
			if err := s.db.QueryRow(`SELECT COUNT(*), SUM(success) FROM audit_log WHERE action='vault.import'`).Scan(&imports, &successful); err != nil || imports != 2 || successful != 1 {
				t.Fatalf("audit attempts=%d successful=%d err=%v", imports, successful, err)
			}
			if err := s.db.QueryRow(`SELECT COUNT(*) FROM usage_events WHERE event_type='store'`).Scan(&charged); err != nil || charged != 0 {
				t.Fatalf("restore repair added usage: count=%d err=%v", charged, err)
			}
		})
	}
}
