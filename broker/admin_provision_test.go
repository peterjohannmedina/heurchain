package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A tenant is only usable through the API key POST /admin/tenants returns, and
// there is no admin route that issues a key for an existing tenant. If the
// tenant row could commit while the key row failed, every failed attempt
// would leave an active tenant that nobody can ever authenticate as. Make the
// key insert fail with a test-only trigger, retry several times, then let it
// succeed and onboard through the public routes.
func TestCreateTenantKeyFailureLeavesNoTenant(t *testing.T) {
	s := newRecallFixture(t).s
	s.db.SetMaxOpenConns(1) // production setting; the insert pair must not need a second connection
	t.Setenv("ADMIN_USER", "fixture-admin")
	t.Setenv("ADMIN_PASS", "fixture-admin-pass")
	router := brokerRoutes(s)

	countTenants := func() int {
		t.Helper()
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM tenants`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	create := func(email string) *httptest.ResponseRecorder {
		t.Helper()
		body := `{"name":"Bootstrap fixture","email":"` + email + `"}`
		req := httptest.NewRequest(http.MethodPost, "/admin/tenants", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.SetBasicAuth("fixture-admin", "fixture-admin-pass")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	before := countTenants()
	if _, err := s.db.Exec(`CREATE TRIGGER fail_key_insert BEFORE INSERT ON api_keys
		BEGIN SELECT RAISE(ABORT, 'synthetic key persistence failure'); END`); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		w := create("bootstrap@example.test")
		if w.Code == http.StatusOK {
			t.Fatalf("attempt %d: create succeeded while key persistence was failing: %s", i, w.Body)
		}
		if strings.Contains(w.Body.String(), "hc_") {
			t.Fatalf("attempt %d: failed create returned a key: %s", i, w.Body)
		}
		if got := countTenants(); got != before {
			t.Fatalf("attempt %d: tenants = %d after a failed create, want %d (orphan tenant without a key)", i, got, before)
		}
	}
	if _, err := s.db.Exec(`DROP TRIGGER fail_key_insert`); err != nil {
		t.Fatal(err)
	}

	w := create("bootstrap@example.test")
	if w.Code != http.StatusOK {
		t.Fatalf("create after recovery: %d %s", w.Code, w.Body)
	}
	var created struct {
		TenantID string `json:"tenant_id"`
		APIKey   string `json:"api_key"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || created.TenantID == "" || created.APIKey == "" {
		t.Fatalf("create response %s: %v", w.Body, err)
	}
	if got := countTenants(); got != before+1 {
		t.Fatalf("tenants = %d after one successful create, want %d", got, before+1)
	}
	var keys int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM api_keys WHERE tenant_id = ? AND revoked_at IS NULL`, created.TenantID).Scan(&keys); err != nil {
		t.Fatal(err)
	}
	if keys != 1 {
		t.Fatalf("new tenant has %d live keys, want 1", keys)
	}

	// Onboard with the returned key: write and read back a checkpoint.
	call := func(path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-HeurChain-API-Key", created.APIKey)
		req.Header.Set("X-HeurChain-Tenant", created.TenantID)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	if rec := call("/memory/checkpoint", `{"id":"bootstrap-cp","agent_id":"agent-1","summary":"first checkpoint"}`); rec.Code != http.StatusOK {
		t.Fatalf("checkpoint with new key: %d %s", rec.Code, rec.Body)
	}
	if rec := call("/memory/resume", `{"id":"bootstrap-cp"}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "first checkpoint") {
		t.Fatalf("resume with new key: %d %s", rec.Code, rec.Body)
	}
}
