package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// errSweepIncomplete reports a threshold pass that ended with work left: its
// context ended, Redis stopped answering, or a selected record could not be
// archived. It also reports a pass whose completion could not be confirmed.
// The count beside it is what this call confirmed as archived: a move Redis
// made just as the context ended may be missing from it.
var errSweepIncomplete = errors.New("consolidation pass incomplete")

func sweepIncomplete(cause error) error {
	return fmt.Errorf("%w: %w", errSweepIncomplete, cause)
}

// sweepScope names who is running a threshold pass. The worker and the flush
// endpoint keep separate progress, so a flush never reports completion on the
// strength of records the worker scored hours ago.
type sweepScope string

const (
	sweepWorker sweepScope = "worker"
	sweepFlush  sweepScope = "flush"
)

// flushMaxPassAge is the oldest pass a flush reports as completed. One begun
// earlier, by a flush nobody retried, says little about the working set now.
const flushMaxPassAge = time.Hour

// sweepProgressTTL outlives several worker intervals. It only clears up after
// tenants that are no longer swept.
func sweepProgressTTL() time.Duration {
	return max(7*24*time.Hour, 4*consolidationCfg.Interval)
}

// sweepResult is what one call did, and when the pass it worked on began.
type sweepResult struct {
	promoted int
	started  time.Time
}

// sweepProgress is where an unfinished pass over a tenant's active set
// continues. It is written after each fully handled page, so every record that
// was active throughout the pass is either behind Cursor and scored, or ahead
// of it. A cursor means nothing under another Redis process, which hashes the
// set with a new seed, and records scored under another policy have to be
// scored again. RunID and Policy detect both.
type sweepProgress struct {
	RunID   string    `json:"run_id"`
	Policy  string    `json:"policy"`
	Cursor  uint64    `json:"cursor"`
	Started time.Time `json:"started"`
	Failed  int       `json:"failed"` // selected records this pass could not archive
}

func sweepProgressKey(tenantID string, scope sweepScope) string {
	return fmt.Sprintf("tenant:%s:consolidation:%s", tenantID, scope)
}

// sweepPolicy identifies the settings that decide what a threshold pass moves.
// fmt prints maps in key order, so equal settings always compare equal.
func sweepPolicy() string {
	c := consolidationCfg
	return fmt.Sprintf("live=%t threshold=%v default=%v rates=%v", c.PromoteLive, c.PromotionThreshold, c.DecayDefault, c.DecayRates)
}

// redisRunID returns the identity of the running Redis process. It changes on
// every restart and on failover to a replica.
func redisRunID(ctx context.Context, rdb *redis.Client) (string, error) {
	info, err := rdb.Info(ctx, "server").Result()
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(info, "\n") {
		if id, ok := strings.CutPrefix(strings.TrimSpace(line), "run_id:"); ok && id != "" {
			return id, nil
		}
	}
	return "", errors.New("INFO server has no run_id")
}

// resumeSweep returns the tenant's saved progress, or a fresh pass when there
// is none that is still valid. The run ID is read before the first page, so
// progress is never labelled with a process that did not produce its cursor.
func resumeSweep(ctx context.Context, rdb *redis.Client, tenantID string, scope sweepScope) (sweepProgress, error) {
	fresh := sweepProgress{Policy: sweepPolicy(), Started: time.Now().UTC()}
	runID, err := redisRunID(ctx, rdb)
	if err != nil {
		if ctx.Err() != nil {
			return fresh, ctx.Err()
		}
		// INFO can be denied by an ACL. The pass still runs, from the start.
		log.Printf("consolidation: Redis run ID unavailable, progress will not be kept and completion may not be confirmed for tenant %s: %v", tenantID, err)
		return fresh, nil
	}
	fresh.RunID = runID
	raw, err := rdb.Get(ctx, sweepProgressKey(tenantID, scope)).Bytes()
	if errors.Is(err, redis.Nil) || redis.HasErrorPrefix(err, "WRONGTYPE") {
		return fresh, nil // saving replaces a key of any type
	}
	if err != nil {
		return fresh, fmt.Errorf("read progress: %w", err)
	}
	var saved sweepProgress
	if json.Unmarshal(raw, &saved) != nil || saved.RunID != fresh.RunID || saved.Policy != fresh.Policy {
		return fresh, nil
	}
	if saved.Started.After(fresh.Started) {
		return fresh, nil // the clock was set back, so the age of this pass is unknown
	}
	return saved, nil
}

// saveSweep keeps progress even when the pass has just run out of time.
// Failing to save only costs the next pass a repeat of these pages.
func saveSweep(ctx context.Context, rdb *redis.Client, tenantID string, scope sweepScope, pass sweepProgress) {
	if pass.RunID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	raw, err := json.Marshal(pass)
	if err == nil {
		err = rdb.Set(ctx, sweepProgressKey(tenantID, scope), raw, sweepProgressTTL()).Err()
	}
	if err != nil {
		log.Printf("consolidation: save progress for tenant %s: %v", tenantID, err)
	}
}

// finishSweep ends a pass whose cursor has come back to zero. It returns nil
// only when that means every active record was handled. Without a run ID it
// cannot tell whether Redis restarted between two pages, so only a pass of one
// page counts as finished.
func finishSweep(ctx context.Context, rdb *redis.Client, tenantID string, scope sweepScope, pass sweepProgress) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	restarted := false
	if pass.RunID != "" {
		// The client reconnects on its own, so a Redis restart between two
		// pages shows up only here.
		runID, err := redisRunID(ctx, rdb)
		if err != nil {
			return sweepIncomplete(fmt.Errorf("confirm pass: %w", err))
		}
		restarted = runID != pass.RunID
	}
	if err := rdb.Del(ctx, sweepProgressKey(tenantID, scope)).Err(); err != nil {
		// The next pass may continue from the leftover cursor, so this one
		// cannot be called finished.
		return sweepIncomplete(fmt.Errorf("clear progress: %w", err))
	}
	if restarted {
		return sweepIncomplete(errors.New("Redis restarted during the pass"))
	}
	if pass.Failed > 0 {
		return sweepIncomplete(fmt.Errorf("%d selected records could not be archived", pass.Failed))
	}
	if pass.RunID == "" && pass.Cursor != 0 {
		return sweepIncomplete(errors.New("completion cannot be confirmed because Redis INFO is unavailable"))
	}
	return nil
}

// consolidationLastTenantKey holds the tenant the worker most recently began.
// It is outside every tenant: prefix because it belongs to no tenant.
const consolidationLastTenantKey = "consolidation:last_tenant"

// tenantsAfterLast orders tenants by ID, beginning after the one the worker
// last began. A round cut short by a restart or a panic then continues with
// the tenants it had not reached instead of the first ones again.
func tenantsAfterLast(ctx context.Context, rdb *redis.Client, tenants []string) []string {
	sort.Strings(tenants)
	last, err := rdb.Get(ctx, consolidationLastTenantKey).Result()
	if err != nil {
		if !errors.Is(err, redis.Nil) {
			log.Printf("consolidation: read last tenant: %v", err)
		}
		return tenants
	}
	next := sort.Search(len(tenants), func(i int) bool { return tenants[i] > last })
	return append(append(make([]string, 0, len(tenants)), tenants[next:]...), tenants[:next]...)
}
