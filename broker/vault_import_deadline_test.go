package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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
