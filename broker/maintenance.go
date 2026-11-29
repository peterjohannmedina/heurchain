package main

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// Maintenance mode is the write fence for an operator window — for example an
// index drain before a Qdrant upgrade or restore. The flag is read once at boot
// from broker.yaml (see Config.MaintenanceMode), so enabling it is a config
// change plus a restart, never a request that a bug or an attacker can flip at
// runtime.
//
// While it is on:
//   - the semantic index, consolidation, heurgraph and pending-key workers do
//     not start (main.go), so nothing moves the index in the background;
//   - routes that mutate memory, index or account state return 503;
//   - both MCP transports are covered: /mcp/sse and /mcp/message are wrapped in
//     maintenanceFence, and invokeMCPTool additionally refuses any tool that is
//     not read-only (mcpToolBlockedByMaintenance below), so an in-process
//     dispatch that never crosses the route cannot write either;
//   - /health, /ready and read routes keep serving, so the broker stays
//     observable and retrievable without accepting new writes.
//
// Default off: when the flag is false every wrapped route runs its handler
// immediately and the broker behaves exactly as it did before this file existed.

// maintenanceMode reports whether the operator has fenced the broker.
func (s *Server) maintenanceMode() bool {
	return s != nil && s.config != nil && s.config.MaintenanceMode
}

// closedDoneChan is the shutdown channel handed to code that waits for a worker
// maintenance mode never starts, so graceful shutdown does not block waiting on
// a goroutine that does not exist.
func closedDoneChan() <-chan struct{} {
	done := make(chan struct{})
	close(done)
	return done
}

// maintenanceFence rejects state-changing requests while maintenance mode is on.
// Read methods pass through so a route that serves both keeps its read half. It is wrapped only around routes that can
// mutate; read-only POST routes such as /query and /search are not wrapped, and
// admin tooling (including the drain endpoints below) stays reachable.
//
// The rejection is deliberately unauthenticated: it contains no data, and
// refusing before any DB/Redis work keeps the fence cheap while the index is
// drained. It is never reached when maintenance mode is off.
func (s *Server) maintenanceFence(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.maintenanceMode() {
			next(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			next(w, r)
			return
		}
		// Same reason as tenantStatusGuard: a cross-origin client must
		// be able to read the 503 instead of seeing an opaque network error.
		setCORSHeaders(w)
		w.Header().Set("Retry-After", "60")
		jsonError(w, "maintenance in progress", http.StatusServiceUnavailable)
	}
}

// mcpToolBlockedByMaintenance is the second half of the MCP fence. The route
// middleware stops network requests, but invokeMCPTool dispatches tools through
// synthetic httptest requests internally, so a tool call that never crosses a
// fenced route (for example the POST half of /mcp/sse before it was wrapped, or
// any future in-process caller) would otherwise still write. This gate closes
// that gap: while the fence is up only read-only tools are callable, and it is
// evaluated before authentication or scope checks so no tool state is touched.
func (s *Server) mcpToolBlockedByMaintenance(tool string) bool {
	return s.maintenanceMode() && !mcpReadOnlyTool(tool)
}

// indexOutboxStats is the depth of the semantic index outbox. The outbox is one
// global sorted set keyed by due time, so per-tenant depth cannot be reported
// without an O(corpus) scan; total depth is what an operator needs to decide
// whether a drain is complete.
type indexOutboxStats struct {
	Pending  int64 `json:"pending"`
	Due      int64 `json:"due"`
	Deferred int64 `json:"deferred"`
}

// indexOutboxDepth reads the outbox without mutating it. Due counts entries
// whose score (due time) has passed; deferred counts the rest, which a failed
// attempt has pushed into its retry backoff.
func indexOutboxDepth(ctx context.Context, rdb *redis.Client) (indexOutboxStats, error) {
	now := strconv.FormatInt(time.Now().UnixMilli(), 10)
	pipe := rdb.Pipeline()
	pending := pipe.ZCard(ctx, semanticPendingKey)
	due := pipe.ZCount(ctx, semanticPendingKey, "-inf", now)
	if _, err := pipe.Exec(ctx); err != nil && err != redis.Nil {
		return indexOutboxStats{}, err
	}
	p := pending.Val()
	d := due.Val()
	if d > p {
		d = p
	}
	return indexOutboxStats{Pending: p, Due: d, Deferred: p - d}, nil
}

// GET /admin/index/outbox — read-only depth of the semantic index outbox.
// Auth: admin basic auth.
func (s *Server) handleAdminIndexOutbox(w http.ResponseWriter, r *http.Request) {
	if !s.checkAdminAuth(r) {
		jsonError(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		jsonError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	stats, err := indexOutboxDepth(r.Context(), s.rdb)
	if err != nil {
		jsonError(w, "index outbox unavailable", http.StatusServiceUnavailable)
		return
	}
	respondJSON(w, map[string]interface{}{
		"maintenance_mode": s.maintenanceMode(),
		"pending":          stats.Pending,
		"due":              stats.Due,
		"deferred":         stats.Deferred,
	})
}

const (
	// indexDrainMaxDuration stays under the server's WriteTimeout (30s by
	// default) so a slow drain reports a receipt instead of a severed
	// connection. The per-document deadline inside drainSemanticIndex is
	// shorter still.
	indexDrainMaxDuration = 20 * time.Second
	indexDrainMaxPasses   = 100
)

// indexDrainResult is the receipt of a force drain. Before/After make the
// effect auditable: After.Pending == 0 with Complete true is the completion
// signal, and a non-empty Error means the outbox was NOT proven empty.
type indexDrainResult struct {
	Before   indexOutboxStats
	After    indexOutboxStats
	Passes   int
	Complete bool
	Error    string
}

// forceDrainSemanticIndex drains due outbox entries through the normal
// indexSemanticDocument path until the outbox is empty, no pass makes progress,
// or the deadline expires. It never deletes work: an entry that cannot be
// indexed stays queued (drainSemanticIndex defers it by its retry backoff), and
// this returns Complete=false rather than acknowledging it. A nil Qdrant client
// is refused rather than treated as "nothing to drain".
func forceDrainSemanticIndex(ctx context.Context, rdb *redis.Client, q *QdrantClient) indexDrainResult {
	result := indexDrainResult{}
	before, err := indexOutboxDepth(ctx, rdb)
	if err != nil {
		result.Error = err.Error()
		return result
	}
	result.Before, result.After = before, before
	if q == nil {
		result.Error = "qdrant is not configured"
		return result
	}
	for pass := 0; pass < indexDrainMaxPasses; pass++ {
		if err := ctx.Err(); err != nil {
			result.Error = err.Error()
			break
		}
		current, err := indexOutboxDepth(ctx, rdb)
		if err != nil {
			result.Error = err.Error()
			break
		}
		if current.Due == 0 {
			break
		}
		if err := drainSemanticIndex(ctx, rdb, q); err != nil {
			result.Error = err.Error()
			break
		}
		result.Passes++
		after, err := indexOutboxDepth(ctx, rdb)
		if err != nil {
			result.Error = err.Error()
			break
		}
		result.After = after
		if after.Due >= current.Due {
			// No forward progress: the remaining due work either failed and was
			// deferred by its retry backoff, or another writer holds its lease.
			// Stop instead of spinning against the deadline.
			break
		}
	}
	after, err := indexOutboxDepth(ctx, rdb)
	if err != nil {
		if result.Error == "" {
			result.Error = err.Error()
		}
		return result
	}
	result.After = after
	result.Complete = after.Pending == 0
	// If the outbox is still not empty the drain did not prove it empty, and it
	// must say why rather than returning a silent partial result. This holds even
	// when no pass ran: a backlog that an earlier failed attempt deferred has
	// nothing due, so the loop breaks on its first depth read with Passes == 0.
	if !result.Complete && result.Error == "" && result.After.Pending > 0 && result.After.Due == 0 {
		result.Error = "index outbox not empty: remaining entries are deferred by retry backoff"
	}
	// Due work can also remain without an error: another writer holds the lease,
	// or the pass cap was reached. Report it too, so a caller gating on the HTTP
	// status (curl -f) cannot read an incomplete drain as success.
	if !result.Complete && result.Error == "" {
		result.Error = "index outbox not empty: due entries remain after drain"
	}
	return result
}

// POST /admin/index/drain — operator force-drain of the semantic index outbox.
// Works whether or not maintenance mode is on: the per-document lease makes it
// safe beside the running worker, and this is the tool an operator uses to
// flush the outbox before stopping the broker for a Qdrant change.
// Auth: admin basic auth.
func (s *Server) handleAdminIndexDrain(w http.ResponseWriter, r *http.Request) {
	if !s.checkAdminAuth(r) {
		jsonError(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		jsonError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), indexDrainMaxDuration)
	defer cancel()
	result := forceDrainSemanticIndex(ctx, s.rdb, defaultQdrantClient)
	body := map[string]interface{}{
		"maintenance_mode": s.maintenanceMode(),
		"before":           result.Before,
		"after":            result.After,
		"passes":           result.Passes,
		"complete":         result.Complete,
		"error":            result.Error,
	}
	if result.Error != "" {
		// Set Content-Type before WriteHeader: respondJSON's header would arrive
		// too late once the status line is on the wire.
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	respondJSON(w, body)
}
