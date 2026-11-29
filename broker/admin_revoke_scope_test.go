package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// A key ID from another tenant must be reported as not found and must not be
// revoked: the admin route takes both the tenant path segment and the key ID.
func TestRevokeKeyIsTenantScoped(t *testing.T) {
	db := newTestDB(t)
	var keyID int64
	if err := db.QueryRow(`SELECT id FROM api_keys WHERE tenant_id = 't1' LIMIT 1`).Scan(&keyID); err != nil {
		t.Fatal(err)
	}
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", DialTimeout: 50 * time.Millisecond})
	defer rdb.Close()
	err := revokeKey(context.Background(), db, rdb, "t2", keyID, "")
	if !errors.Is(err, errKeyNotFound) {
		t.Fatalf("cross-tenant revoke = %v, want errKeyNotFound", err)
	}
	var revoked *string
	if err := db.QueryRow(`SELECT revoked_at FROM api_keys WHERE id = ?`, keyID).Scan(&revoked); err != nil {
		t.Fatal(err)
	}
	if revoked != nil {
		t.Fatal("cross-tenant revoke marked the key revoked")
	}
}
