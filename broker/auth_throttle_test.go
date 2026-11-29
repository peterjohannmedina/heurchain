package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func countBcryptCompares(t *testing.T) *atomic.Int64 {
	t.Helper()
	var n atomic.Int64
	orig := bcryptCompare
	bcryptCompare = func(hash, password []byte) error {
		n.Add(1)
		return orig(hash, password)
	}
	t.Cleanup(func() { bcryptCompare = orig })
	return &n
}

func seedThrottleKeys(t *testing.T, s *Server) string {
	t.Helper()
	const raw = "hc_throttle_fixture_valid_key"
	for _, key := range []string{"hc_other_one", "hc_other_two", raw} {
		hash, err := bcrypt.GenerateFromPassword([]byte(key), bcrypt.MinCost)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`INSERT INTO api_keys(tenant_id,key_hash) VALUES('t1',?)`, string(hash)); err != nil {
			t.Fatal(err)
		}
	}
	return raw
}

// withAuthSlots gives the test a private slow-path slot pool of size n and a
// short queue wait, restoring the package defaults afterwards.
func withAuthSlots(t *testing.T, n int, wait time.Duration) chan struct{} {
	t.Helper()
	origSlots, origWait, origHook := authBcryptSlots, authSlotWait, onAuthSlotWait
	authBcryptSlots = make(chan struct{}, n)
	authSlotWait = wait
	t.Cleanup(func() { authBcryptSlots, authSlotWait, onAuthSlotWait = origSlots, origWait, origHook })
	return authBcryptSlots
}

func fillAuthSlots(slots chan struct{}) {
	for len(slots) < cap(slots) {
		slots <- struct{}{}
	}
}

func TestEmptyKeySkipsBcrypt(t *testing.T) {
	s := newRecallFixture(t).s
	seedThrottleKeys(t, s)
	compares := countBcryptCompares(t)
	if _, err := validateAPIKey(context.Background(), s.rdb, s.db, "t1", ""); err != errUnauthorized {
		t.Fatalf("empty key: %v, want errUnauthorized", err)
	}
	if compares.Load() != 0 {
		t.Fatalf("empty key ran %d bcrypt compares", compares.Load())
	}
}

func TestSlowPathThrottledWhenAllSlotsBusy(t *testing.T) {
	s := newRecallFixture(t).s
	raw := seedThrottleKeys(t, s)
	slots := withAuthSlots(t, 1, 20*time.Millisecond)
	compares := countBcryptCompares(t)
	ctx := context.Background()

	fillAuthSlots(slots)
	if _, err := validateAPIKey(ctx, s.rdb, s.db, "t1", "junk-key"); err != errAuthThrottled {
		t.Fatalf("all slots busy: %v, want errAuthThrottled", err)
	}
	if compares.Load() != 0 {
		t.Fatal("throttled attempt still ran bcrypt")
	}

	<-slots
	if _, err := validateAPIKey(ctx, s.rdb, s.db, "t1", "junk-key"); err != errUnauthorized {
		t.Fatalf("junk key with a free slot: %v, want errUnauthorized", err)
	}
	if _, err := validateAPIKey(ctx, s.rdb, s.db, "t1", raw); err != nil {
		t.Fatalf("valid key with a free slot: %v", err)
	}
	if len(slots) != 0 {
		t.Fatalf("slots not released: %d held", len(slots))
	}

	// A cached key never needs a slot, so a flood of junk cannot lock it out.
	fillAuthSlots(slots)
	before := compares.Load()
	if _, err := validateAPIKey(ctx, s.rdb, s.db, "t1", raw); err != nil {
		t.Fatalf("cached key while slots busy: %v", err)
	}
	if compares.Load() != before {
		t.Fatal("cached key ran bcrypt")
	}
}

func TestQueuedCheckUsesCacheFilledWhileWaiting(t *testing.T) {
	s := newRecallFixture(t).s
	raw := seedThrottleKeys(t, s)
	slots := withAuthSlots(t, 1, 5*time.Second)
	compares := countBcryptCompares(t)
	ctx := context.Background()

	var keyID int64
	if err := s.db.QueryRow(`SELECT id FROM api_keys WHERE tenant_id='t1' ORDER BY id DESC LIMIT 1`).Scan(&keyID); err != nil {
		t.Fatal(err)
	}

	fillAuthSlots(slots)
	queued := make(chan struct{})
	onAuthSlotWait = func() { close(queued) }
	type result struct {
		id  int64
		err error
	}
	done := make(chan result, 1)
	go func() {
		id, err := validateAPIKey(ctx, s.rdb, s.db, "t1", raw)
		done <- result{id, err}
	}()
	<-queued

	// Another request with the same key finishes first and fills the cache.
	b, _ := json.Marshal(cachedAuth{KeyID: keyID, TenantID: "t1", Epoch: authEpoch(ctx, s.rdb, "t1")})
	if err := s.rdb.Set(ctx, authCacheKey(raw), b, authCacheTTL).Err(); err != nil {
		t.Fatal(err)
	}
	<-slots

	r := <-done
	if r.err != nil || r.id != keyID {
		t.Fatalf("queued check: id=%d err=%v, want id=%d", r.id, r.err, keyID)
	}
	if compares.Load() != 0 {
		t.Fatalf("queued check ran %d bcrypt compares despite the cache fill", compares.Load())
	}
}

func TestRPMGuardReturns429WhenAuthThrottled(t *testing.T) {
	s := newRecallFixture(t).s
	seedThrottleKeys(t, s)
	slots := withAuthSlots(t, 1, 20*time.Millisecond)
	fillAuthSlots(slots)
	h := s.rpmGuard(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	r := httptest.NewRequest(http.MethodPost, "/search", nil)
	r.Header.Set("X-HeurChain-API-Key", "junk-key")
	r.Header.Set("X-HeurChain-Tenant", "t1")
	w := httptest.NewRecorder()
	h(w, r)
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Fatalf("throttled: %d (Retry-After %q), want 429", w.Code, w.Header().Get("Retry-After"))
	}
}

// A throttled key check on the MCP HTTP transport must tell the client to
// retry (429), not to re-authorize (401).
func TestMCPHTTPReturns429WhenAuthThrottled(t *testing.T) {
	s := newRecallFixture(t).s
	seedThrottleKeys(t, s)
	slots := withAuthSlots(t, 1, 20*time.Millisecond)
	fillAuthSlots(slots)
	r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("X-HeurChain-API-Key", "junk-key")
	r.Header.Set("X-HeurChain-Tenant", "t1")
	w := httptest.NewRecorder()
	s.handleMCPHTTP(w, r)
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Fatalf("throttled MCP: %d (Retry-After %q) %s, want 429", w.Code, w.Header().Get("Retry-After"), w.Body)
	}
	if w.Header().Get("WWW-Authenticate") != "" {
		t.Fatal("throttled MCP request was sent an authentication challenge")
	}
}
