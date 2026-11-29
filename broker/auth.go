package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"runtime"
	"time"

	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/bcrypt"
)

var errUnauthorized = errors.New("unauthorized")

// errAuthThrottled is returned instead of running bcrypt when every
// slow-path slot stayed busy for authSlotWait.
var errAuthThrottled = errors.New("authentication is busy, retry shortly")

// writeAuthThrottled answers a throttled key check with 429 and Retry-After
// instead of 401, so a legitimate client is told to retry rather than to
// re-authenticate. It reports whether it wrote a response.
func writeAuthThrottled(w http.ResponseWriter, err error) bool {
	if !errors.Is(err, errAuthThrottled) {
		return false
	}
	w.Header().Set("Retry-After", "5")
	jsonError(w, err.Error(), http.StatusTooManyRequests)
	return true
}

const authCacheTTL = 5 * time.Minute

// A cache miss runs one bcrypt compare per active key of the tenant, and the
// failure is never cached, so junk keys are an unauthenticated CPU amplifier.
// The slow path is bounded process-wide rather than per client: behind a shared
// reverse-proxy edge a per-IP bucket would let junk traffic lock out every
// tenant, while a global bound cannot be aimed at one tenant and keeps bcrypt
// off at least half the cores. Cache hits never wait for a slot.
var authBcryptSlots = make(chan struct{}, max(1, runtime.GOMAXPROCS(0)/2))

// authSlotWait is how long a slow-path check queues for a slot before the
// request is answered 429. A var so tests can shorten it.
var authSlotWait = 5 * time.Second

// onAuthSlotWait is a test seam, called when a check has to queue for a slot.
var onAuthSlotWait = func() {}

// bcryptCompare is a seam for tests that count compares.
var bcryptCompare = bcrypt.CompareHashAndPassword

// acquireAuthSlot takes one slow-path slot and returns its release func, or
// errAuthThrottled when none frees up within authSlotWait.
func acquireAuthSlot(ctx context.Context) (func(), error) {
	slots := authBcryptSlots
	release := func() { <-slots }
	select {
	case slots <- struct{}{}:
		return release, nil
	default:
	}
	onAuthSlotWait()
	t := time.NewTimer(authSlotWait)
	defer t.Stop()
	select {
	case slots <- struct{}{}:
		return release, nil
	case <-t.C:
		return nil, errAuthThrottled
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type cachedAuth struct {
	KeyID    int64  `json:"key_id"`
	TenantID string `json:"tenant_id"`
	Epoch    int64  `json:"epoch"`
}

func authCacheKey(rawKey string) string {
	h := sha256.Sum256([]byte(rawKey))
	return fmt.Sprintf("hc:auth:%x", h)
}

func authEpochKey(tenantID string) string {
	return "hc:auth:epoch:" + tenantID
}

// authEpoch returns the tenant's auth-cache epoch (0 when unset). Cached
// entries minted under an older epoch are ignored, so bumping the epoch
// invalidates every cached key for the tenant at once.
func authEpoch(ctx context.Context, rdb *redis.Client, tenantID string) int64 {
	v, err := rdb.Get(ctx, authEpochKey(tenantID)).Int64()
	if err != nil {
		return 0
	}
	return v
}

// bumpAuthEpoch invalidates all cached auth entries for a tenant. MUST be
// called whenever any of the tenant's keys is revoked or rotated — without
// it, a revoked key keeps authenticating from cache for up to authCacheTTL.
func bumpAuthEpoch(ctx context.Context, rdb *redis.Client, tenantID string) {
	if err := rdb.Incr(ctx, authEpochKey(tenantID)).Err(); err != nil {
		log.Printf("auth epoch bump failed tenant=%s: %v (cached keys may persist up to %s)", tenantID, err, authCacheTTL)
	}
}

// validateAPIKey checks rawKey against bcrypt-hashed keys in SQLite for the given tenant.
// Cache: on success, the key_id is stored in Redis for authCacheTTL to skip bcrypt on
// subsequent requests. Failures are never cached (prevents timing-based enumeration).
func validateAPIKey(ctx context.Context, rdb *redis.Client, db *sql.DB, tenantID, rawKey string) (int64, error) {
	// No stored key is empty, so an empty key cannot match: skip bcrypt.
	if rawKey == "" {
		return 0, errUnauthorized
	}
	ck := authCacheKey(rawKey)
	epoch := authEpoch(ctx, rdb, tenantID)

	// Fast path — cache hit skips bcrypt entirely. Entries from an older
	// epoch (i.e. minted before the last rotation/revocation) are ignored.
	cacheHit := func() (int64, bool, error) {
		cached, err := rdb.Get(ctx, ck).Result()
		if err != nil {
			return 0, false, nil
		}
		var ca cachedAuth
		if json.Unmarshal([]byte(cached), &ca) != nil || ca.TenantID != tenantID || ca.Epoch != epoch {
			return 0, false, nil
		}
		// SQLite is authoritative for revocation. An epoch bump can fail,
		// or race an in-flight cache fill; neither may revive a revoked key.
		var active int
		err = db.QueryRowContext(ctx, `SELECT 1 FROM api_keys WHERE id=? AND tenant_id=? AND revoked_at IS NULL`, ca.KeyID, tenantID).Scan(&active)
		if err == nil {
			return ca.KeyID, true, nil
		}
		if err == sql.ErrNoRows {
			return 0, true, errUnauthorized
		}
		return 0, true, fmt.Errorf("check cached key: %w", err)
	}
	if id, hit, err := cacheHit(); hit {
		return id, err
	}

	// Slow path — bcrypt validation against SQLite.
	// Read all candidates first and close rows BEFORE any further db calls,
	// because main.go sets MaxOpenConns=1 (modernc.org/sqlite single-writer).
	// Holding rows open while calling db.ExecContext would deadlock.
	rows, err := db.QueryContext(ctx,
		`SELECT id, key_hash FROM api_keys WHERE tenant_id = ? AND revoked_at IS NULL`,
		tenantID)
	if err != nil {
		return 0, fmt.Errorf("query keys: %w", err)
	}
	type keyRow struct {
		id   int64
		hash string
	}
	var candidates []keyRow
	for rows.Next() {
		var k keyRow
		if err := rows.Scan(&k.id, &k.hash); err == nil {
			candidates = append(candidates, k)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("scan keys: %w", err)
	}

	// The slot is taken after the SQLite read so a busy single connection
	// cannot hold slots while no bcrypt is running.
	release, err := acquireAuthSlot(ctx)
	if err != nil {
		return 0, err
	}
	defer release()
	// A concurrent request with the same key may have filled the cache while
	// this one queued for a slot; use it instead of repeating the compares.
	if id, hit, err := cacheHit(); hit {
		return id, err
	}

	for _, k := range candidates {
		if bcryptCompare([]byte(k.hash), []byte(rawKey)) == nil {
			// Fire-and-forget: don't block the auth path on the single SQLite writer.
			// Bare goroutine with no handler recover() above it, so a panic here
			// would take down the whole process.
			go func(keyID int64) {
				defer func() {
					if rec := recover(); rec != nil {
						log.Printf("auth: PANIC recovered updating last_used_at key=%d: %v", keyID, rec)
					}
				}()
				_, _ = db.ExecContext(context.Background(),
					"UPDATE api_keys SET last_used_at = CURRENT_TIMESTAMP WHERE id = ?",
					keyID)
			}(k.id)
			if b, err := json.Marshal(cachedAuth{KeyID: k.id, TenantID: tenantID, Epoch: epoch}); err == nil {
				_ = rdb.Set(ctx, ck, b, authCacheTTL).Err()
			}
			return k.id, nil
		}
	}
	return 0, errUnauthorized
}

// revokeAuthCache removes a key's cache entry immediately when the key is revoked.
// Call this whenever api_keys.revoked_at is set.
func revokeAuthCache(ctx context.Context, rdb *redis.Client, rawKey string) {
	_ = rdb.Del(ctx, authCacheKey(rawKey)).Err()
}
