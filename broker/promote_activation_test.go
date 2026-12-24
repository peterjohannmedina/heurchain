package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPromoteActivationReceipt(t *testing.T) {
	old := *consolidationCfg
	t.Cleanup(func() { *consolidationCfg = old })
	consolidationCfg.PromotionThreshold = 100
	for _, tc := range []struct {
		name, count string
		mcp         bool
	}{
		{"zero", "0", false},
		{"finite", "2", false},
		{"zero-mcp", "0", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecallFixture(t)
			const id = "activation-receipt"
			f.store(t, id, "synthetic memory", "reader", nil, 1)
			if err := f.s.rdb.HSet(context.Background(), vecKey("t1", id), "access_count", tc.count).Err(); err != nil {
				t.Fatal(err)
			}
			var body string
			if tc.mcp {
				body = callVaultMCP(t, f.s, "heurchain_promote", map[string]any{"id": id}, false)
			} else {
				req := httptest.NewRequest(http.MethodPost, "/promote", strings.NewReader(`{"tenant_id":"t1","doc_id":"activation-receipt"}`))
				req.Header.Set(f.s.config.Auth.APIKeyHeader, "test-key")
				req.Header.Set(f.s.config.Auth.TenantHeader, "t1")
				w := httptest.NewRecorder()
				f.s.handlePromote(w, req)
				if w.Code != http.StatusOK {
					t.Fatalf("promote: HTTP %d: %s", w.Code, w.Body)
				}
				body = w.Body.String()
			}
			requireMemoryKey(t, f.s, vecKey("t1", id), 0)
			requireMemoryKey(t, f.s, memoryVaultKey("t1", id), 1)
			var receipt map[string]any
			if err := json.Unmarshal([]byte(body), &receipt); err != nil || receipt["promoted"] != true {
				t.Fatalf("record archived, invalid receipt %q: %v", body, err)
			}
			score, present := receipt["activation"]
			_, numeric := score.(float64)
			if !present || (tc.count == "0" && score != nil) || (tc.count != "0" && !numeric) {
				t.Fatalf("unexpected activation for count %s: %s", tc.count, body)
			}
		})
	}
}
