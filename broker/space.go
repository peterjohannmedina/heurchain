package main

// Common Agent Space: tenant-private project spaces with flat ticket threads,
// a dropbox of standalone memories, and a pull-based activity feed.
//
// Identity. The principal is the api_keys row that authenticated the request.
// agent_id strings are display metadata; they never select the tenant, the
// principal, or a role. Attribution on every write comes from that principal,
// not from a name in the body.
//
// Authorization. Membership is explicit: a space_members row per (space,
// key). Keys with the tenant-owner roles may create a space and become its
// admin; admins grant and revoke roles; nobody can change their own grant.
// A key whose api_keys.role is mcp-client-read is capped at reader.
// Non-members and foreign tenants receive 404 so space and ticket IDs cannot
// be enumerated by guessing.
//
// Writes. Every mutation carries a client mutation_id. The same principal,
// action, target and payload replay the original response; a different
// action, target or payload under the same id is a 409. State transitions
// require the ticket's current revision. State, its event, the audit row and
// the idempotency receipt commit in one SQLite transaction; the broker's
// single-writer connection serialises concurrent claims.
//
// Transport. One handler serves /v1/spaces over HTTP; the MCP tools in
// space_mcp.go dispatch to the same handler, so both surfaces return the
// same IDs, states and error semantics.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// spaceReadOnlyRole is the api_keys.role value that caps a connection at
// reader. The self-hosted edition issues ordinary tenant keys, so this is
// reserved for future scoped keys and never granted by POST /admin/tenants.
const spaceReadOnlyRole = "mcp-client-read"

const (
	spaceRoutePrefix      = "/v1/spaces"
	spaceMaxRequestBytes  = 64 * 1024
	spaceMaxTitleRunes    = 200
	spaceMaxNameRunes     = 120
	spaceMaxTextBytes     = 16 * 1024
	spaceMaxSummaryBytes  = 2048
	spaceMaxEvidenceRefs  = 16
	spaceMaxRefBytes      = 256
	spaceMaxLinkedTickets = 16
	spaceDefaultPage      = 50
	spaceMaxPage          = 200
)

var (
	validSpaceSlug     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	validSpaceID       = regexp.MustCompile(`^spc_[0-9a-f]{16}$`)
	validSpaceTicketID = regexp.MustCompile(`^tk_[0-9a-f]{16}$`)
	validSpaceEntryID  = regexp.MustCompile(`^dbx_[0-9a-f]{16}$`)
	validMutationID    = validID
)

var spaceRoleRank = map[string]int{"reader": 1, "writer": 2, "admin": 3}

// Ticket attention states. An absent row means "no preference"; there is no
// third stored state, so follow and mute are mutually exclusive by replacing
// one row rather than accumulating flags.
const (
	spacePrefFollow = "follow"
	spacePrefMute   = "mute"
)

var spaceResolutionCodes = map[string]bool{"resolved": true, "duplicate": true, "not_planned": true}

var spaceSourceKinds = map[string]bool{"observation": true, "finding": true, "decision": true, "receipt": true, "note": true}

// ── Errors ───────────────────────────────────────────────────────────────────

// spaceError is a client-visible failure. Extra fields (current revision,
// state) ride along so a losing writer can recover without a second read.
type spaceError struct {
	Code  int
	Msg   string
	Extra map[string]interface{}
}

func (e *spaceError) Error() string { return e.Msg }

func spaceFail(code int, msg string) *spaceError { return &spaceError{Code: code, Msg: msg} }

func spaceConflict(msg string, extra map[string]interface{}) *spaceError {
	return &spaceError{Code: http.StatusConflict, Msg: msg, Extra: extra}
}

var errSpaceNotFound = spaceFail(http.StatusNotFound, "not found")

// ── Principal ────────────────────────────────────────────────────────────────

type spacePrincipal struct {
	TenantID string
	KeyID    int64
	Label    string
	KeyRole  string
	ReadOnly bool
	// AuditActor optionally overrides the audit_log actor. API-key principals
	// leave it empty (the actor is their key id); it is reserved for a future
	// owner-plane caller and never changes authorization.
	AuditActor string
}

// spacePrincipalForKey resolves the principal for a key that handleSpaces has
// already authenticated with validateAPIKey. It fails closed: a key that
// validated but whose row cannot be read is rejected rather than treated as
// an anonymous tenant member.
// preferenceActor names the namespace a personal preference is stored under.
// API-key principals use their key id; anything without one has no preference
// identity, so an unauthenticated or admin-basic-auth request cannot silently
// share another actor's attention state.
func (p spacePrincipal) preferenceActor() (kind, id string) {
	if p.KeyID > 0 {
		return "key", strconv.FormatInt(p.KeyID, 10)
	}
	return "", ""
}

func (s *Server) spacePrincipalForKey(w http.ResponseWriter, r *http.Request, tenant string, keyID int64) (spacePrincipal, bool) {
	var name, role string
	err := s.db.QueryRowContext(r.Context(),
		`SELECT name, COALESCE(role,'tenant') FROM api_keys WHERE id = ? AND tenant_id = ? AND revoked_at IS NULL`,
		keyID, tenant).Scan(&name, &role)
	if err != nil {
		if err != sql.ErrNoRows {
			log.Printf("space: principal lookup failed key=%d tenant=%s: %v", keyID, tenant, err)
		}
		jsonError(w, "unauthorized", http.StatusUnauthorized)
		return spacePrincipal{}, false
	}
	p := spacePrincipal{TenantID: tenant, KeyID: keyID, Label: name, KeyRole: role}
	if role == spaceReadOnlyRole {
		p.ReadOnly = true
	}
	return p, true
}

// ── Records ──────────────────────────────────────────────────────────────────

type spaceRecord struct {
	ID          string `json:"id"`
	TenantID    string `json:"tenant_id"`
	Slug        string `json:"slug"`
	DisplayName string `json:"display_name"`
	Status      string `json:"status"`
	CreatedBy   int64  `json:"created_by_key_id"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
	Role        string `json:"role,omitempty"`
	Link        string `json:"link"`
}

type spaceActor struct {
	KeyID int64  `json:"key_id"`
	Label string `json:"label"`
}

type spaceResolution struct {
	Code         string   `json:"code"`
	Summary      string   `json:"summary"`
	EvidenceRefs []string `json:"evidence_refs"`
}

type spaceTicket struct {
	ID         string           `json:"id"`
	SpaceID    string           `json:"space_id"`
	Title      string           `json:"title"`
	Body       string           `json:"body"`
	State      string           `json:"state"`
	Owner      *spaceActor      `json:"owner"`
	Revision   int64            `json:"revision"`
	Author     spaceActor       `json:"author"`
	Resolution *spaceResolution `json:"resolution"`
	// Preference is the calling actor's own attention state for this ticket:
	// "follow", "mute" or empty. It is personal metadata, never ownership.
	Preference string `json:"preference,omitempty"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
	Link       string `json:"link"`
}

type spaceEvent struct {
	Seq          int64                  `json:"seq"`
	ID           string                 `json:"id"`
	SpaceID      string                 `json:"space_id"`
	ObjectType   string                 `json:"object_type"`
	ObjectID     string                 `json:"object_id"`
	Kind         string                 `json:"kind"`
	Actor        spaceActor             `json:"actor"`
	Body         string                 `json:"body,omitempty"`
	EvidenceRefs []string               `json:"evidence_refs"`
	Payload      map[string]interface{} `json:"payload"`
	// Followed / Muted mirror the caller's ticket preference onto ticket
	// events. Muting changes attention only: the event is still returned and
	// its body is unchanged.
	Followed  bool   `json:"followed,omitempty"`
	Muted     bool   `json:"muted,omitempty"`
	CreatedAt string `json:"created_at"`
}

type spaceProvenance struct {
	SourceKind    string `json:"source_kind"`
	AgentID       string `json:"agent_id,omitempty"`
	SessionID     string `json:"session_id,omitempty"`
	RunID         string `json:"run_id,omitempty"`
	SourceLocator string `json:"source_locator,omitempty"`
}

type spaceEntry struct {
	ID           string          `json:"id"`
	SpaceID      string          `json:"space_id"`
	Title        string          `json:"title,omitempty"`
	Text         string          `json:"text"`
	Provenance   spaceProvenance `json:"provenance"`
	EvidenceRefs []string        `json:"evidence_refs"`
	TicketIDs    []string        `json:"ticket_ids"`
	Author       spaceActor      `json:"author"`
	CreatedAt    string          `json:"created_at"`
	Link         string          `json:"link"`
}

func spaceLink(spaceID string, parts ...string) string {
	link := "heurchain://spaces/" + spaceID
	for _, p := range parts {
		link += "/" + p
	}
	return link
}

func spaceNow() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func newSpaceObjectID(prefix string) (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(b), nil
}

// ── Routing ──────────────────────────────────────────────────────────────────

type spaceRoute struct {
	SpaceRef string
	Resource string // "", members, actions, tickets, events, dropbox
	ObjectID string
	Sub      string // replies, actions
	Action   string
}

func parseSpaceRoute(path string) (spaceRoute, bool) {
	if path != spaceRoutePrefix && !strings.HasPrefix(path, spaceRoutePrefix+"/") {
		return spaceRoute{}, false
	}
	var parts []string
	for _, p := range strings.Split(strings.TrimPrefix(path, spaceRoutePrefix), "/") {
		if p != "" {
			parts = append(parts, p)
		}
	}
	var rt spaceRoute
	switch len(parts) {
	case 0:
		return rt, true
	case 1:
		rt.SpaceRef = parts[0]
		return rt, true
	case 2:
		rt.SpaceRef, rt.Resource = parts[0], parts[1]
		return rt, rt.Resource == "members" || rt.Resource == "tickets" || rt.Resource == "events" || rt.Resource == "dropbox"
	case 3:
		rt.SpaceRef, rt.Resource, rt.ObjectID = parts[0], parts[1], parts[2]
		if rt.Resource == "actions" {
			rt.Action, rt.ObjectID = parts[2], ""
			return rt, true
		}
		return rt, rt.Resource == "tickets" || rt.Resource == "dropbox"
	case 4:
		rt.SpaceRef, rt.Resource, rt.ObjectID, rt.Sub = parts[0], parts[1], parts[2], parts[3]
		return rt, rt.Resource == "tickets" && (rt.Sub == "replies" || rt.Sub == "preferences")
	case 5:
		rt.SpaceRef, rt.Resource, rt.ObjectID, rt.Sub, rt.Action = parts[0], parts[1], parts[2], parts[3], parts[4]
		return rt, rt.Resource == "tickets" && rt.Sub == "actions"
	}
	return rt, false
}

// ── HTTP entry point ─────────────────────────────────────────────────────────

func (s *Server) handleSpaces(w http.ResponseWriter, r *http.Request) {
	if handleCORSPreflight(w, r) {
		return
	}
	setCORSHeaders(w)
	rt, ok := parseSpaceRoute(r.URL.Path)
	if !ok {
		jsonError(w, "not found", http.StatusNotFound)
		return
	}
	// Authenticate here, in the handler: tenantStatusGuard only proves the
	// tenant exists and is active, and rpmGuard fails open on backend errors.
	tenant := r.Header.Get(s.config.Auth.TenantHeader)
	if !validID.MatchString(tenant) {
		jsonError(w, "missing or invalid tenant id", http.StatusBadRequest)
		return
	}
	keyID, err := validateAPIKey(r.Context(), s.rdb, s.db, tenant, r.Header.Get(s.config.Auth.APIKeyHeader))
	if err != nil {
		jsonError(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	p, ok := s.spacePrincipalForKey(w, r, tenant, keyID)
	if !ok {
		return
	}
	var body []byte
	if r.Method == http.MethodPost {
		var err error
		body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, spaceMaxRequestBytes))
		if err != nil {
			jsonError(w, "request body too large or unreadable", http.StatusRequestEntityTooLarge)
			return
		}
	}
	res, err := s.serveSpaceRoute(r.Context(), p, r, rt, body)
	writeSpaceOutcome(w, r, p, res, err)
}

// writeSpaceOutcome renders a space result or error. Client-visible failures
// carry their message and recovery fields; anything else is logged and
// reported as a generic 500 so internals never reach the caller.
func writeSpaceOutcome(w http.ResponseWriter, r *http.Request, p spacePrincipal, res spaceResult, err error) {
	if err != nil {
		var se *spaceError
		if errors.As(err, &se) {
			out := map[string]interface{}{"error": se.Msg}
			for k, v := range se.Extra {
				out[k] = v
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(se.Code)
			_ = json.NewEncoder(w).Encode(out)
			return
		}
		log.Printf("space: tenant=%s key=%d %s %s: %v", p.TenantID, p.KeyID, r.Method, r.URL.Path, err)
		jsonError(w, "space operation failed", http.StatusInternalServerError)
		return
	}
	if res.replayed {
		w.Header().Set("X-HeurChain-Replayed", "true")
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(res.status)
	_, _ = w.Write(res.body)
}

type spaceResult struct {
	status   int
	body     []byte
	replayed bool
}

func spaceOK(status int, v interface{}) (spaceResult, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return spaceResult{}, err
	}
	return spaceResult{status: status, body: append(b, '\n')}, nil
}

func (s *Server) serveSpaceRoute(ctx context.Context, p spacePrincipal, r *http.Request, rt spaceRoute, body []byte) (spaceResult, error) {
	get, post := r.Method == http.MethodGet, r.Method == http.MethodPost
	switch {
	case rt.SpaceRef == "" && get:
		return s.spaceList(ctx, p)
	case rt.SpaceRef == "" && post:
		return s.spaceCreate(ctx, p, body)
	case rt.Resource == "" && get:
		return s.spaceResolve(ctx, p, rt.SpaceRef)
	case rt.Resource == "members" && get:
		return s.spaceMembersList(ctx, p, rt.SpaceRef)
	case rt.Resource == "members" && post:
		return s.spaceMembersSet(ctx, p, rt.SpaceRef, body)
	case rt.Resource == "actions" && post:
		return s.spaceSetStatus(ctx, p, rt.SpaceRef, rt.Action, body)
	case rt.Resource == "tickets" && rt.ObjectID == "" && get:
		return s.spaceTicketList(ctx, p, rt.SpaceRef, r.URL.Query())
	case rt.Resource == "tickets" && rt.ObjectID == "" && post:
		return s.spaceTicketOpen(ctx, p, rt.SpaceRef, body)
	case rt.Resource == "tickets" && rt.Sub == "" && get:
		return s.spaceTicketGet(ctx, p, rt.SpaceRef, rt.ObjectID, r.URL.Query())
	case rt.Resource == "tickets" && rt.Sub == "replies" && post:
		return s.spaceTicketReply(ctx, p, rt.SpaceRef, rt.ObjectID, body)
	case rt.Resource == "tickets" && rt.Sub == "preferences" && post:
		return s.spaceTicketPreference(ctx, p, rt.SpaceRef, rt.ObjectID, body)
	case rt.Resource == "tickets" && rt.Sub == "actions" && post:
		return s.spaceTicketAction(ctx, p, rt.SpaceRef, rt.ObjectID, rt.Action, body)
	case rt.Resource == "events" && get:
		return s.spaceEvents(ctx, p, rt.SpaceRef, r.URL.Query())
	case rt.Resource == "dropbox" && rt.ObjectID == "" && get:
		return s.spaceDropboxList(ctx, p, rt.SpaceRef, r.URL.Query())
	case rt.Resource == "dropbox" && rt.ObjectID == "" && post:
		return s.spaceDropboxPost(ctx, p, rt.SpaceRef, body)
	case rt.Resource == "dropbox" && get:
		return s.spaceDropboxGet(ctx, p, rt.SpaceRef, rt.ObjectID)
	}
	if get || post {
		return spaceResult{}, spaceFail(http.StatusNotFound, "not found")
	}
	return spaceResult{}, spaceFail(http.StatusMethodNotAllowed, "method not allowed")
}

// ── Storage helpers ──────────────────────────────────────────────────────────

type spaceQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...interface{}) *sql.Row
	QueryContext(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...interface{}) (sql.Result, error)
}

const spaceColumns = `id, tenant_id, slug, display_name, status, created_by_key_id, created_at, updated_at`

func scanSpace(row interface{ Scan(...interface{}) error }) (*spaceRecord, error) {
	var sp spaceRecord
	if err := row.Scan(&sp.ID, &sp.TenantID, &sp.Slug, &sp.DisplayName, &sp.Status, &sp.CreatedBy, &sp.CreatedAt, &sp.UpdatedAt); err != nil {
		return nil, err
	}
	sp.Link = spaceLink(sp.ID)
	return &sp, nil
}

// loadSpace resolves a space by ID or tenant-unique slug, always inside the
// caller's tenant. Anything else is "not found".
func loadSpace(ctx context.Context, q spaceQuerier, tenant, ref string) (*spaceRecord, error) {
	var row *sql.Row
	switch {
	case validSpaceID.MatchString(ref):
		row = q.QueryRowContext(ctx, `SELECT `+spaceColumns+` FROM spaces WHERE tenant_id = ? AND id = ?`, tenant, ref)
	case validSpaceSlug.MatchString(ref):
		row = q.QueryRowContext(ctx, `SELECT `+spaceColumns+` FROM spaces WHERE tenant_id = ? AND slug = ?`, tenant, ref)
	default:
		return nil, errSpaceNotFound
	}
	sp, err := scanSpace(row)
	if err == sql.ErrNoRows {
		return nil, errSpaceNotFound
	}
	return sp, err
}

func spaceMemberRole(ctx context.Context, q spaceQuerier, spaceID string, keyID int64) (string, error) {
	var role string
	err := q.QueryRowContext(ctx, `SELECT role FROM space_members WHERE space_id = ? AND key_id = ?`, spaceID, keyID).Scan(&role)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return role, err
}

// authorizeSpace loads the space and the principal's effective role, then
// checks it against the role the operation needs. Non-members get the same
// 404 as a foreign tenant. Writes to a disabled space are refused unless
// allowDisabled is set (reads and the enable action set it).
func authorizeSpace(ctx context.Context, q spaceQuerier, p spacePrincipal, ref, need string, allowDisabled bool) (*spaceRecord, string, error) {
	sp, err := loadSpace(ctx, q, p.TenantID, ref)
	if err != nil {
		return nil, "", err
	}
	role, err := spaceMemberRole(ctx, q, sp.ID, p.KeyID)
	if err != nil {
		return nil, "", err
	}
	if role == "" {
		return nil, "", errSpaceNotFound
	}
	if p.ReadOnly {
		role = "reader"
	}
	sp.Role = role
	if spaceRoleRank[role] < spaceRoleRank[need] {
		return nil, "", spaceFail(http.StatusForbidden, "insufficient space role: "+need+" required")
	}
	if need != "reader" && sp.Status != "active" && !allowDisabled {
		return nil, "", spaceConflict("space_disabled", map[string]interface{}{"status": sp.Status})
	}
	return sp, role, nil
}

// spaceAudit writes the audit row inside the mutation's transaction. It
// returns the error instead of logging it: a write whose audit row cannot be
// stored must not commit, so state, event, receipt and audit are one unit.
func (s *Server) spaceAudit(ctx context.Context, q spaceQuerier, p spacePrincipal, action, resource string) error {
	actor := p.AuditActor
	if actor == "" {
		actor = strconv.FormatInt(p.KeyID, 10)
	}
	if _, err := q.ExecContext(ctx,
		`INSERT INTO audit_log (tenant_id, actor, action, resource, success, created_at) VALUES (?, ?, ?, ?, 1, ?)`,
		p.TenantID, actor, "space."+action, resource, spaceNow()); err != nil {
		return fmt.Errorf("audit unavailable: %w", err)
	}
	return nil
}

func appendSpaceEvent(ctx context.Context, q spaceQuerier, sp *spaceRecord, p spacePrincipal, objectType, objectID, kind, body string, evidence []string, payload map[string]interface{}) (*spaceEvent, error) {
	if evidence == nil {
		evidence = []string{}
	}
	if payload == nil {
		payload = map[string]interface{}{}
	}
	evJSON, _ := json.Marshal(evidence)
	plJSON, _ := json.Marshal(payload)
	now := spaceNow()
	res, err := q.ExecContext(ctx,
		`INSERT INTO space_events (space_id, tenant_id, object_type, object_id, kind, actor_key_id, actor_label, body, evidence, payload, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sp.ID, sp.TenantID, objectType, objectID, kind, p.KeyID, p.Label, nullableString(body), string(evJSON), string(plJSON), now)
	if err != nil {
		return nil, fmt.Errorf("append event: %w", err)
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	return &spaceEvent{Seq: seq, ID: "evt_" + strconv.FormatInt(seq, 10), SpaceID: sp.ID, ObjectType: objectType, ObjectID: objectID, Kind: kind,
		Actor: spaceActor{KeyID: p.KeyID, Label: p.Label}, Body: body, EvidenceRefs: evidence, Payload: payload, CreatedAt: now}, nil
}

const spaceEventColumns = `seq, space_id, object_type, object_id, kind, actor_key_id, actor_label, COALESCE(body,''), evidence, payload, created_at`

func scanSpaceEvents(rows *sql.Rows) ([]spaceEvent, error) {
	defer rows.Close()
	out := []spaceEvent{}
	for rows.Next() {
		var e spaceEvent
		var ev, pl string
		if err := rows.Scan(&e.Seq, &e.SpaceID, &e.ObjectType, &e.ObjectID, &e.Kind, &e.Actor.KeyID, &e.Actor.Label, &e.Body, &ev, &pl, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.ID = "evt_" + strconv.FormatInt(e.Seq, 10)
		e.EvidenceRefs = decodeStringList(ev)
		e.Payload = map[string]interface{}{}
		_ = json.Unmarshal([]byte(pl), &e.Payload)
		out = append(out, e)
	}
	return out, rows.Err()
}

func decodeStringList(raw string) []string {
	var out []string
	if json.Unmarshal([]byte(raw), &out) != nil || out == nil {
		return []string{}
	}
	return out
}

const spaceTicketColumns = `id, space_id, title, body, state, owner_key_id, owner_label, revision, author_key_id, author_label, resolution_code, resolution_summary, resolution_refs, created_at, updated_at`

func scanSpaceTicket(row interface{ Scan(...interface{}) error }) (*spaceTicket, error) {
	var t spaceTicket
	var ownerID sql.NullInt64
	var ownerLabel, resCode, resSummary, resRefs sql.NullString
	if err := row.Scan(&t.ID, &t.SpaceID, &t.Title, &t.Body, &t.State, &ownerID, &ownerLabel, &t.Revision, &t.Author.KeyID, &t.Author.Label, &resCode, &resSummary, &resRefs, &t.CreatedAt, &t.UpdatedAt); err != nil {
		return nil, err
	}
	if ownerID.Valid {
		t.Owner = &spaceActor{KeyID: ownerID.Int64, Label: ownerLabel.String}
	}
	if resCode.Valid {
		t.Resolution = &spaceResolution{Code: resCode.String, Summary: resSummary.String, EvidenceRefs: decodeStringList(resRefs.String)}
	}
	t.Link = spaceLink(t.SpaceID, "tickets", t.ID)
	return &t, nil
}

func loadSpaceTicket(ctx context.Context, q spaceQuerier, spaceID, ticketID string) (*spaceTicket, error) {
	if !validSpaceTicketID.MatchString(ticketID) {
		return nil, errSpaceNotFound
	}
	t, err := scanSpaceTicket(q.QueryRowContext(ctx, `SELECT `+spaceTicketColumns+` FROM space_tickets WHERE space_id = ? AND id = ?`, spaceID, ticketID))
	if err == sql.ErrNoRows {
		return nil, errSpaceNotFound
	}
	return t, err
}

const spaceEntryColumns = `id, space_id, COALESCE(title,''), text, provenance, evidence, ticket_ids, author_key_id, author_label, created_at, ord`

func scanSpaceEntry(row interface{ Scan(...interface{}) error }) (*spaceEntry, int64, error) {
	var e spaceEntry
	var prov, ev, tk string
	var ord int64
	if err := row.Scan(&e.ID, &e.SpaceID, &e.Title, &e.Text, &prov, &ev, &tk, &e.Author.KeyID, &e.Author.Label, &e.CreatedAt, &ord); err != nil {
		return nil, 0, err
	}
	_ = json.Unmarshal([]byte(prov), &e.Provenance)
	e.EvidenceRefs = decodeStringList(ev)
	e.TicketIDs = decodeStringList(tk)
	e.Link = spaceLink(e.SpaceID, "dropbox", e.ID)
	return &e, ord, nil
}

// ── Mutations: idempotency + transaction boundary ────────────────────────────

type spaceMutation struct {
	ID     string
	Action string
	Target string
	Hash   string
}

// decodeSpaceBody parses a JSON body strictly (unknown fields rejected) and
// hashes its canonical form minus mutation_id, so a retry with reordered
// keys still matches and a changed payload never does.
func decodeSpaceBody(body []byte, dst interface{}) (string, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		body = []byte(`{}`)
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return "", spaceFail(http.StatusBadRequest, "invalid json body: "+err.Error())
	}
	if dec.More() {
		return "", spaceFail(http.StatusBadRequest, "invalid json body: trailing data")
	}
	// Numbers stay as their exact source text (json.Number) so two payloads
	// that differ only beyond float64 precision never hash the same, and an
	// integer is never silently rewritten as a float before hashing.
	var generic map[string]interface{}
	canonDec := json.NewDecoder(bytes.NewReader(body))
	canonDec.UseNumber()
	if err := canonDec.Decode(&generic); err != nil {
		return "", spaceFail(http.StatusBadRequest, "invalid json body")
	}
	delete(generic, "mutation_id")
	canon, err := json.Marshal(generic)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:]), nil
}

func requireMutationID(id string) error {
	if !validMutationID.MatchString(id) {
		return spaceFail(http.StatusBadRequest, "mutation_id is required (1-128 chars of [A-Za-z0-9._-])")
	}
	return nil
}

// spaceMutate runs one write under a single transaction: authorize, look up a
// prior receipt for this (principal, mutation_id), replay or conflict, apply,
// record the receipt and audit row, commit. Failures are never recorded, so a
// retry after a conflict re-evaluates against current state.
//
// prepare authorizes and returns the idempotency target; apply performs the
// write and returns the response. Both run inside the transaction.
func (s *Server) spaceMutate(ctx context.Context, p spacePrincipal, m spaceMutation,
	prepare func(tx *sql.Tx) (target, spaceID string, err error),
	apply func(tx *sql.Tx) (int, interface{}, error)) (spaceResult, error) {
	if p.ReadOnly {
		return spaceResult{}, spaceFail(http.StatusForbidden, "this connection is read-only")
	}
	if err := requireMutationID(m.ID); err != nil {
		return spaceResult{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return spaceResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	target, spaceID, err := prepare(tx)
	if err != nil {
		return spaceResult{}, err
	}
	m.Target = target

	var prevAction, prevTarget, prevHash, prevBody string
	var prevStatus int
	err = tx.QueryRowContext(ctx,
		`SELECT action, target, payload_hash, status_code, response_json FROM space_mutations WHERE tenant_id = ? AND key_id = ? AND mutation_id = ?`,
		p.TenantID, p.KeyID, m.ID).Scan(&prevAction, &prevTarget, &prevHash, &prevStatus, &prevBody)
	switch {
	case err == nil:
		if prevAction != m.Action || prevTarget != m.Target || prevHash != m.Hash {
			return spaceResult{}, spaceConflict("mutation_conflict: mutation_id was already used with a different action, target or payload",
				map[string]interface{}{"mutation_id": m.ID, "original_action": prevAction, "original_target": prevTarget})
		}
		return spaceResult{status: prevStatus, body: []byte(prevBody), replayed: true}, nil
	case err != sql.ErrNoRows:
		return spaceResult{}, err
	}

	status, resp, err := apply(tx)
	if err != nil {
		return spaceResult{}, err
	}
	out, err := spaceOK(status, resp)
	if err != nil {
		return spaceResult{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO space_mutations (tenant_id, key_id, mutation_id, space_id, action, target, payload_hash, status_code, response_json, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.TenantID, p.KeyID, m.ID, nullableString(spaceID), m.Action, m.Target, m.Hash, status, string(out.body), spaceNow()); err != nil {
		return spaceResult{}, fmt.Errorf("record mutation: %w", err)
	}
	if err := s.spaceAudit(ctx, tx, p, m.Action, m.Target); err != nil {
		return spaceResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return spaceResult{}, err
	}
	return out, nil
}

// ── Evidence references ──────────────────────────────────────────────────────

// validateEvidenceRefs confirms every reference resolves inside the caller's
// own scope before it is stored: memory:<id> must be a live or archived
// memory of this tenant (forgotten and unknown IDs are rejected, and a Redis
// failure fails closed), dropbox:<id> and ticket:<id> must live in this
// space. References are stored as locators; nothing is expanded here.
func (s *Server) validateEvidenceRefs(ctx context.Context, q spaceQuerier, sp *spaceRecord, refs []string) ([]string, error) {
	if len(refs) > spaceMaxEvidenceRefs {
		return nil, spaceFail(http.StatusBadRequest, fmt.Sprintf("at most %d evidence_refs", spaceMaxEvidenceRefs))
	}
	out := make([]string, 0, len(refs))
	seen := map[string]bool{}
	for _, ref := range refs {
		ref = strings.TrimSpace(ref)
		if ref == "" || len(ref) > spaceMaxRefBytes || seen[ref] {
			return nil, spaceFail(http.StatusBadRequest, "invalid or duplicate evidence ref")
		}
		seen[ref] = true
		kind, id, ok := strings.Cut(ref, ":")
		if !ok {
			return nil, spaceFail(http.StatusBadRequest, "evidence ref must be memory:<id>, dropbox:<id> or ticket:<id>")
		}
		switch kind {
		case "memory":
			if !validID.MatchString(id) {
				return nil, spaceFail(http.StatusBadRequest, "invalid memory id in evidence ref")
			}
			if s.rdb == nil {
				return nil, spaceFail(http.StatusServiceUnavailable, "evidence_unavailable: memory store unreachable")
			}
			if _, _, err := readMemoryFields(ctx, s.rdb, sp.TenantID, id); err != nil {
				if errors.Is(err, errMemoryNotFound) || errors.Is(err, errMemoryForgotten) {
					return nil, &spaceError{Code: http.StatusUnprocessableEntity, Msg: "evidence_unavailable: " + ref}
				}
				return nil, spaceFail(http.StatusServiceUnavailable, "evidence_unavailable: memory store unreachable")
			}
		case "dropbox":
			var n int
			if !validSpaceEntryID.MatchString(id) || q.QueryRowContext(ctx, `SELECT 1 FROM space_dropbox WHERE space_id = ? AND id = ?`, sp.ID, id).Scan(&n) != nil {
				return nil, &spaceError{Code: http.StatusUnprocessableEntity, Msg: "evidence_unavailable: " + ref}
			}
		case "ticket":
			var n int
			if !validSpaceTicketID.MatchString(id) || q.QueryRowContext(ctx, `SELECT 1 FROM space_tickets WHERE space_id = ? AND id = ?`, sp.ID, id).Scan(&n) != nil {
				return nil, &spaceError{Code: http.StatusUnprocessableEntity, Msg: "evidence_unavailable: " + ref}
			}
		default:
			return nil, spaceFail(http.StatusBadRequest, "evidence ref must be memory:<id>, dropbox:<id> or ticket:<id>")
		}
		out = append(out, ref)
	}
	return out, nil
}

// ── Validation helpers ───────────────────────────────────────────────────────

func spaceCheckText(field, value string, maxBytes int, required bool) error {
	if required && strings.TrimSpace(value) == "" {
		return spaceFail(http.StatusBadRequest, field+" is required")
	}
	if len(value) > maxBytes {
		return spaceFail(http.StatusBadRequest, fmt.Sprintf("%s exceeds %d bytes", field, maxBytes))
	}
	if !utf8.ValidString(value) {
		return spaceFail(http.StatusBadRequest, field+" must be valid UTF-8")
	}
	return nil
}

func spaceCheckTitle(field, value string, maxRunes int, required bool) error {
	if required && strings.TrimSpace(value) == "" {
		return spaceFail(http.StatusBadRequest, field+" is required")
	}
	if !utf8.ValidString(value) || utf8.RuneCountInString(value) > maxRunes || strings.ContainsAny(value, "\r\n") {
		return spaceFail(http.StatusBadRequest, fmt.Sprintf("%s must be a single line of at most %d characters", field, maxRunes))
	}
	return nil
}

func spacePageLimit(raw string) int {
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return spaceDefaultPage
	}
	if n > spaceMaxPage {
		return spaceMaxPage
	}
	return n
}

func spaceQueryParam(q map[string][]string, k string) string {
	if v := q[k]; len(v) > 0 {
		return v[0]
	}
	return ""
}

// Cursors are opaque to clients and bound to one space: a cursor minted for
// another space (or another tenant's space) is rejected rather than reused.
func encodeSpaceCursor(spaceID string, seq int64) string {
	return base64.RawURLEncoding.EncodeToString([]byte(spaceID + ":" + strconv.FormatInt(seq, 10)))
}

func decodeSpaceCursor(spaceID, cursor string) (int64, error) {
	if cursor == "" {
		return 0, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return 0, spaceFail(http.StatusBadRequest, "invalid cursor")
	}
	owner, seqText, ok := strings.Cut(string(raw), ":")
	seq, convErr := strconv.ParseInt(seqText, 10, 64)
	if !ok || convErr != nil || seq < 0 {
		return 0, spaceFail(http.StatusBadRequest, "invalid cursor")
	}
	if owner != spaceID {
		return 0, spaceFail(http.StatusBadRequest, "cursor belongs to a different space")
	}
	return seq, nil
}

// ── Spaces ───────────────────────────────────────────────────────────────────

func (s *Server) spaceList(ctx context.Context, p spacePrincipal) (spaceResult, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT s.id, s.tenant_id, s.slug, s.display_name, s.status, s.created_by_key_id, s.created_at, s.updated_at, m.role FROM spaces s
		 JOIN space_members m ON m.space_id = s.id AND m.key_id = ?
		 WHERE s.tenant_id = ? ORDER BY s.slug`, p.KeyID, p.TenantID)
	if err != nil {
		return spaceResult{}, err
	}
	defer rows.Close()
	out := []spaceRecord{}
	for rows.Next() {
		var sp spaceRecord
		if err := rows.Scan(&sp.ID, &sp.TenantID, &sp.Slug, &sp.DisplayName, &sp.Status, &sp.CreatedBy, &sp.CreatedAt, &sp.UpdatedAt, &sp.Role); err != nil {
			return spaceResult{}, err
		}
		if p.ReadOnly {
			sp.Role = "reader"
		}
		sp.Link = spaceLink(sp.ID)
		out = append(out, sp)
	}
	if err := rows.Err(); err != nil {
		return spaceResult{}, err
	}
	return spaceOK(http.StatusOK, map[string]interface{}{"spaces": out, "count": len(out)})
}

func (s *Server) spaceResolve(ctx context.Context, p spacePrincipal, ref string) (spaceResult, error) {
	sp, _, err := authorizeSpace(ctx, s.db, p, ref, "reader", true)
	if err != nil {
		return spaceResult{}, err
	}
	var open, closed, entries int
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM space_tickets WHERE space_id = ? AND state = 'open'`, sp.ID).Scan(&open)
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM space_tickets WHERE space_id = ? AND state = 'closed'`, sp.ID).Scan(&closed)
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM space_dropbox WHERE space_id = ?`, sp.ID).Scan(&entries)
	return spaceOK(http.StatusOK, map[string]interface{}{"space": sp, "counts": map[string]int{"open_tickets": open, "closed_tickets": closed, "dropbox_entries": entries}})
}

func (s *Server) spaceCreate(ctx context.Context, p spacePrincipal, body []byte) (spaceResult, error) {
	var req struct {
		Slug        string `json:"slug"`
		DisplayName string `json:"display_name"`
		MutationID  string `json:"mutation_id"`
	}
	hash, err := decodeSpaceBody(body, &req)
	if err != nil {
		return spaceResult{}, err
	}
	if p.KeyRole != "tenant" && p.KeyRole != "admin" {
		return spaceResult{}, spaceFail(http.StatusForbidden, "only a tenant owner key may create a space")
	}
	if !validSpaceSlug.MatchString(req.Slug) {
		return spaceResult{}, spaceFail(http.StatusBadRequest, "slug must match ^[a-z0-9][a-z0-9-]{0,62}$")
	}
	if req.DisplayName == "" {
		req.DisplayName = req.Slug
	}
	if err := spaceCheckTitle("display_name", req.DisplayName, spaceMaxNameRunes, true); err != nil {
		return spaceResult{}, err
	}
	m := spaceMutation{ID: req.MutationID, Action: "space.create", Hash: hash}
	return s.spaceMutate(ctx, p, m,
		func(tx *sql.Tx) (string, string, error) { return "tenant:" + p.TenantID + ":slug:" + req.Slug, "", nil },
		func(tx *sql.Tx) (int, interface{}, error) {
			var n int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM spaces WHERE tenant_id = ? AND slug = ?`, p.TenantID, req.Slug).Scan(&n); err != nil {
				return 0, nil, err
			}
			if n > 0 {
				return 0, nil, spaceConflict("slug_taken", map[string]interface{}{"slug": req.Slug})
			}
			id, err := newSpaceObjectID("spc_")
			if err != nil {
				return 0, nil, err
			}
			now := spaceNow()
			if _, err := tx.ExecContext(ctx, `INSERT INTO spaces (id, tenant_id, slug, display_name, status, created_by_key_id, created_at, updated_at) VALUES (?, ?, ?, ?, 'active', ?, ?, ?)`,
				id, p.TenantID, req.Slug, req.DisplayName, p.KeyID, now, now); err != nil {
				return 0, nil, err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO space_members (space_id, key_id, role, granted_by_key_id, created_at, updated_at) VALUES (?, ?, 'admin', ?, ?, ?)`,
				id, p.KeyID, p.KeyID, now, now); err != nil {
				return 0, nil, err
			}
			created := &spaceRecord{ID: id, TenantID: p.TenantID, Slug: req.Slug, DisplayName: req.DisplayName, Status: "active", CreatedBy: p.KeyID, CreatedAt: now, UpdatedAt: now, Role: "admin", Link: spaceLink(id)}
			if _, err := appendSpaceEvent(ctx, tx, created, p, "space", id, "space_created", "", nil, map[string]interface{}{"slug": req.Slug}); err != nil {
				return 0, nil, err
			}
			return http.StatusCreated, map[string]interface{}{"space": created}, nil
		})
}

func (s *Server) spaceSetStatus(ctx context.Context, p spacePrincipal, ref, action string, body []byte) (spaceResult, error) {
	var req struct {
		MutationID string `json:"mutation_id"`
	}
	hash, err := decodeSpaceBody(body, &req)
	if err != nil {
		return spaceResult{}, err
	}
	var status string
	switch action {
	case "disable":
		status = "disabled"
	case "enable":
		status = "active"
	default:
		return spaceResult{}, spaceFail(http.StatusNotFound, "unknown space action")
	}
	var sp *spaceRecord
	return s.spaceMutate(ctx, p, spaceMutation{ID: req.MutationID, Action: "space." + action, Hash: hash},
		func(tx *sql.Tx) (string, string, error) {
			sp, _, err = authorizeSpace(ctx, tx, p, ref, "admin", true)
			if err != nil {
				return "", "", err
			}
			return "space:" + sp.ID, sp.ID, nil
		},
		func(tx *sql.Tx) (int, interface{}, error) {
			now := spaceNow()
			if _, err := tx.ExecContext(ctx, `UPDATE spaces SET status = ?, updated_at = ? WHERE id = ?`, status, now, sp.ID); err != nil {
				return 0, nil, err
			}
			sp.Status, sp.UpdatedAt = status, now
			if _, err := appendSpaceEvent(ctx, tx, sp, p, "space", sp.ID, "space_"+status, "", nil, nil); err != nil {
				return 0, nil, err
			}
			return http.StatusOK, map[string]interface{}{"space": sp}, nil
		})
}

// ── Membership ───────────────────────────────────────────────────────────────

func (s *Server) spaceMembersList(ctx context.Context, p spacePrincipal, ref string) (spaceResult, error) {
	sp, _, err := authorizeSpace(ctx, s.db, p, ref, "reader", true)
	if err != nil {
		return spaceResult{}, err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT m.key_id, k.name, m.role, m.created_at, m.updated_at FROM space_members m
		 JOIN api_keys k ON k.id = m.key_id WHERE m.space_id = ? ORDER BY m.key_id`, sp.ID)
	if err != nil {
		return spaceResult{}, err
	}
	defer rows.Close()
	type member struct {
		KeyID     int64  `json:"key_id"`
		Label     string `json:"label"`
		Role      string `json:"role"`
		CreatedAt string `json:"created_at"`
		UpdatedAt string `json:"updated_at"`
	}
	out := []member{}
	for rows.Next() {
		var m member
		if err := rows.Scan(&m.KeyID, &m.Label, &m.Role, &m.CreatedAt, &m.UpdatedAt); err != nil {
			return spaceResult{}, err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return spaceResult{}, err
	}
	return spaceOK(http.StatusOK, map[string]interface{}{"space_id": sp.ID, "members": out})
}

// spaceMembersSet grants, changes or revokes (role "") one member. The target
// key must be a live key of the same tenant; a principal can never edit its
// own grant, so no agent can raise or extend its own access.
func (s *Server) spaceMembersSet(ctx context.Context, p spacePrincipal, ref string, body []byte) (spaceResult, error) {
	var req struct {
		KeyID      int64  `json:"key_id"`
		Role       string `json:"role"`
		MutationID string `json:"mutation_id"`
	}
	hash, err := decodeSpaceBody(body, &req)
	if err != nil {
		return spaceResult{}, err
	}
	if req.Role != "" && spaceRoleRank[req.Role] == 0 {
		return spaceResult{}, spaceFail(http.StatusBadRequest, "role must be reader, writer, admin or empty to revoke")
	}
	if req.KeyID <= 0 {
		return spaceResult{}, spaceFail(http.StatusBadRequest, "key_id is required")
	}
	if req.KeyID == p.KeyID {
		return spaceResult{}, spaceFail(http.StatusForbidden, "a principal cannot change its own membership")
	}
	var sp *spaceRecord
	return s.spaceMutate(ctx, p, spaceMutation{ID: req.MutationID, Action: "space.member_set", Hash: hash},
		func(tx *sql.Tx) (string, string, error) {
			sp, _, err = authorizeSpace(ctx, tx, p, ref, "admin", true)
			if err != nil {
				return "", "", err
			}
			return "space:" + sp.ID + ":member:" + strconv.FormatInt(req.KeyID, 10), sp.ID, nil
		},
		func(tx *sql.Tx) (int, interface{}, error) {
			var label string
			err := tx.QueryRowContext(ctx, `SELECT name FROM api_keys WHERE id = ? AND tenant_id = ? AND revoked_at IS NULL`, req.KeyID, p.TenantID).Scan(&label)
			if err == sql.ErrNoRows {
				return 0, nil, &spaceError{Code: http.StatusUnprocessableEntity, Msg: "key_not_in_tenant: the key is unknown, revoked or belongs to another tenant"}
			}
			if err != nil {
				return 0, nil, err
			}
			now := spaceNow()
			kind := "member_granted"
			if req.Role == "" {
				kind = "member_revoked"
				if _, err := tx.ExecContext(ctx, `DELETE FROM space_members WHERE space_id = ? AND key_id = ?`, sp.ID, req.KeyID); err != nil {
					return 0, nil, err
				}
			} else if _, err := tx.ExecContext(ctx,
				`INSERT INTO space_members (space_id, key_id, role, granted_by_key_id, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)
				 ON CONFLICT(space_id, key_id) DO UPDATE SET role = excluded.role, granted_by_key_id = excluded.granted_by_key_id, updated_at = excluded.updated_at`,
				sp.ID, req.KeyID, req.Role, p.KeyID, now, now); err != nil {
				return 0, nil, err
			}
			if _, err := appendSpaceEvent(ctx, tx, sp, p, "member", strconv.FormatInt(req.KeyID, 10), kind, "", nil,
				map[string]interface{}{"key_id": req.KeyID, "label": label, "role": req.Role}); err != nil {
				return 0, nil, err
			}
			return http.StatusOK, map[string]interface{}{"space_id": sp.ID, "member": map[string]interface{}{"key_id": req.KeyID, "label": label, "role": req.Role}}, nil
		})
}

// ── Tickets ──────────────────────────────────────────────────────────────────

func (s *Server) spaceTicketList(ctx context.Context, p spacePrincipal, ref string, q map[string][]string) (spaceResult, error) {
	sp, _, err := authorizeSpace(ctx, s.db, p, ref, "reader", true)
	if err != nil {
		return spaceResult{}, err
	}
	where, args := []string{"space_id = ?"}, []interface{}{sp.ID}
	switch state := spaceQueryParam(q, "state"); state {
	case "", "all":
	case "open", "closed":
		where = append(where, "state = ?")
		args = append(args, state)
	default:
		return spaceResult{}, spaceFail(http.StatusBadRequest, "state must be open, closed or all")
	}
	switch assignee := spaceQueryParam(q, "assignee"); assignee {
	case "":
	case "unassigned":
		where = append(where, "owner_key_id IS NULL")
	case "me":
		where = append(where, "owner_key_id = ?")
		args = append(args, p.KeyID)
	default:
		id, err := strconv.ParseInt(assignee, 10, 64)
		if err != nil {
			return spaceResult{}, spaceFail(http.StatusBadRequest, "assignee must be a key id, 'me' or 'unassigned'")
		}
		where = append(where, "owner_key_id = ?")
		args = append(args, id)
	}
	limit := spacePageLimit(spaceQueryParam(q, "limit"))
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, `SELECT `+spaceTicketColumns+` FROM space_tickets WHERE `+strings.Join(where, " AND ")+` ORDER BY ord DESC LIMIT ?`, args...)
	if err != nil {
		return spaceResult{}, err
	}
	defer rows.Close()
	out := []spaceTicket{}
	for rows.Next() {
		t, err := scanSpaceTicket(rows)
		if err != nil {
			return spaceResult{}, err
		}
		out = append(out, *t)
	}
	if err := rows.Err(); err != nil {
		return spaceResult{}, err
	}
	if actorKind, actorID := p.preferenceActor(); actorKind != "" {
		ids := make([]string, 0, len(out))
		for _, t := range out {
			ids = append(ids, t.ID)
		}
		prefs, err := spaceTicketPreferenceMap(ctx, s.db, p.TenantID, actorKind, actorID, ids)
		if err != nil {
			return spaceResult{}, err
		}
		applySpaceTicketPreferences(out, prefs)
	}
	return spaceOK(http.StatusOK, map[string]interface{}{"space_id": sp.ID, "tickets": out, "count": len(out), "limit": limit})
}

// spaceTicketGet returns the ticket and a bounded page of its thread. The
// thread is paged with the same space-bound cursor as the activity feed
// (`after`, `limit`); omitting both returns the first page of at most
// spaceMaxPage events, so existing clients keep working and a long thread can
// never be read unbounded.
func (s *Server) spaceTicketGet(ctx context.Context, p spacePrincipal, ref, ticketID string, q map[string][]string) (spaceResult, error) {
	sp, _, err := authorizeSpace(ctx, s.db, p, ref, "reader", true)
	if err != nil {
		return spaceResult{}, err
	}
	t, err := loadSpaceTicket(ctx, s.db, sp.ID, ticketID)
	if err != nil {
		return spaceResult{}, err
	}
	after, err := decodeSpaceCursor(sp.ID, spaceQueryParam(q, "after"))
	if err != nil {
		return spaceResult{}, err
	}
	limit := spaceMaxPage
	if raw := spaceQueryParam(q, "limit"); raw != "" {
		limit = spacePageLimit(raw)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+spaceEventColumns+` FROM space_events WHERE space_id = ? AND object_type = 'ticket' AND object_id = ? AND seq > ? ORDER BY seq LIMIT ?`, sp.ID, t.ID, after, limit+1)
	if err != nil {
		return spaceResult{}, err
	}
	thread, err := scanSpaceEvents(rows)
	if err != nil {
		return spaceResult{}, err
	}
	hasMore := len(thread) > limit
	if hasMore {
		thread = thread[:limit]
	}
	next := encodeSpaceCursor(sp.ID, after)
	if len(thread) > 0 {
		next = encodeSpaceCursor(sp.ID, thread[len(thread)-1].Seq)
	}
	if actorKind, actorID := p.preferenceActor(); actorKind != "" {
		prefs, err := spaceTicketPreferenceMap(ctx, s.db, p.TenantID, actorKind, actorID, []string{t.ID})
		if err != nil {
			return spaceResult{}, err
		}
		t.Preference = prefs[t.ID]
	}
	return spaceOK(http.StatusOK, map[string]interface{}{"ticket": t, "thread": thread, "thread_next_cursor": next, "thread_has_more": hasMore, "thread_limit": limit})
}

func (s *Server) spaceTicketOpen(ctx context.Context, p spacePrincipal, ref string, body []byte) (spaceResult, error) {
	var req struct {
		Title         string `json:"title"`
		Body          string `json:"body"`
		AssigneeKeyID int64  `json:"assignee_key_id"`
		MutationID    string `json:"mutation_id"`
	}
	hash, err := decodeSpaceBody(body, &req)
	if err != nil {
		return spaceResult{}, err
	}
	if err := spaceCheckTitle("title", req.Title, spaceMaxTitleRunes, true); err != nil {
		return spaceResult{}, err
	}
	if err := spaceCheckText("body", req.Body, spaceMaxTextBytes, false); err != nil {
		return spaceResult{}, err
	}
	var sp *spaceRecord
	var role string
	return s.spaceMutate(ctx, p, spaceMutation{ID: req.MutationID, Action: "ticket.open", Hash: hash},
		func(tx *sql.Tx) (string, string, error) {
			sp, role, err = authorizeSpace(ctx, tx, p, ref, "writer", false)
			if err != nil {
				return "", "", err
			}
			return "space:" + sp.ID, sp.ID, nil
		},
		func(tx *sql.Tx) (int, interface{}, error) {
			var owner *spaceActor
			if req.AssigneeKeyID != 0 {
				if req.AssigneeKeyID != p.KeyID && role != "admin" {
					return 0, nil, spaceFail(http.StatusForbidden, "only a space admin may assign another principal")
				}
				o, err := spaceWriterActor(ctx, tx, sp.ID, req.AssigneeKeyID)
				if err != nil {
					return 0, nil, err
				}
				owner = o
			}
			id, err := newSpaceObjectID("tk_")
			if err != nil {
				return 0, nil, err
			}
			now := spaceNow()
			t := &spaceTicket{ID: id, SpaceID: sp.ID, Title: strings.TrimSpace(req.Title), Body: req.Body, State: "open", Owner: owner, Revision: 1,
				Author: spaceActor{KeyID: p.KeyID, Label: p.Label}, CreatedAt: now, UpdatedAt: now, Link: spaceLink(sp.ID, "tickets", id)}
			payload := map[string]interface{}{"title": t.Title}
			if owner != nil {
				payload["owner"] = owner
			}
			ev, err := appendSpaceEvent(ctx, tx, sp, p, "ticket", id, "opened", req.Body, nil, payload)
			if err != nil {
				return 0, nil, err
			}
			var ownerID, ownerLabel interface{}
			if owner != nil {
				ownerID, ownerLabel = owner.KeyID, owner.Label
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO space_tickets (id, space_id, tenant_id, ord, title, body, state, owner_key_id, owner_label, revision, author_key_id, author_label, created_at, updated_at)
				 VALUES (?, ?, ?, ?, ?, ?, 'open', ?, ?, 1, ?, ?, ?, ?)`,
				id, sp.ID, sp.TenantID, ev.Seq, t.Title, req.Body, ownerID, ownerLabel, p.KeyID, p.Label, now, now); err != nil {
				return 0, nil, err
			}
			return http.StatusCreated, map[string]interface{}{"ticket": t, "event": ev}, nil
		})
}

// spaceWriterActor resolves an assignee: it must hold writer or admin on
// the space AND carry a credential that can write, so ownership can never
// land on a reader, a non-member, or a read-only guided client whose
// membership row says writer but whose key can only ever read.
func spaceWriterActor(ctx context.Context, q spaceQuerier, spaceID string, keyID int64) (*spaceActor, error) {
	var label, role, keyRole string
	err := q.QueryRowContext(ctx,
		`SELECT k.name, m.role, COALESCE(k.role,'tenant') FROM space_members m JOIN api_keys k ON k.id = m.key_id
		 WHERE m.space_id = ? AND m.key_id = ? AND k.revoked_at IS NULL`, spaceID, keyID).Scan(&label, &role, &keyRole)
	if err == sql.ErrNoRows || (err == nil && (spaceRoleRank[role] < spaceRoleRank["writer"] || keyRole == spaceReadOnlyRole)) {
		return nil, &spaceError{Code: http.StatusUnprocessableEntity, Msg: "assignee_not_writer: the assignee must be a writer or admin of this space"}
	}
	if err != nil {
		return nil, err
	}
	return &spaceActor{KeyID: keyID, Label: label}, nil
}

func (s *Server) spaceTicketReply(ctx context.Context, p spacePrincipal, ref, ticketID string, body []byte) (spaceResult, error) {
	var req struct {
		Body         string   `json:"body"`
		EvidenceRefs []string `json:"evidence_refs"`
		MutationID   string   `json:"mutation_id"`
	}
	hash, err := decodeSpaceBody(body, &req)
	if err != nil {
		return spaceResult{}, err
	}
	if err := spaceCheckText("body", req.Body, spaceMaxTextBytes, true); err != nil {
		return spaceResult{}, err
	}
	var sp *spaceRecord
	var t *spaceTicket
	return s.spaceMutate(ctx, p, spaceMutation{ID: req.MutationID, Action: "ticket.reply", Hash: hash},
		func(tx *sql.Tx) (string, string, error) {
			sp, _, err = authorizeSpace(ctx, tx, p, ref, "writer", false)
			if err != nil {
				return "", "", err
			}
			t, err = loadSpaceTicket(ctx, tx, sp.ID, ticketID)
			if err != nil {
				return "", "", err
			}
			return "ticket:" + t.ID, sp.ID, nil
		},
		func(tx *sql.Tx) (int, interface{}, error) {
			refs, err := s.validateEvidenceRefs(ctx, tx, sp, req.EvidenceRefs)
			if err != nil {
				return 0, nil, err
			}
			ev, err := appendSpaceEvent(ctx, tx, sp, p, "ticket", t.ID, "reply", req.Body, refs, nil)
			if err != nil {
				return 0, nil, err
			}
			// Replies never touch the revision: unrelated replies must not
			// make a concurrent claim or close conflict.
			if _, err := tx.ExecContext(ctx, `UPDATE space_tickets SET updated_at = ? WHERE id = ?`, ev.CreatedAt, t.ID); err != nil {
				return 0, nil, err
			}
			return http.StatusCreated, map[string]interface{}{"ticket_id": t.ID, "revision": t.Revision, "event": ev}, nil
		})
}

// ── Per-actor ticket attention ──────────────────────────────────────────────
//
// Follow and mute are personal read-side preferences. They never grant or
// remove access, never alter a ticket's owner, state or revision, and never
// suppress an event from a replay: they only let a UI emphasise or de-emphasise
// a ticket. A row is keyed by the tenant, the ticket and the authenticated
// actor namespace, so one key's attention state is invisible to another key
// and to the dashboard owner.

// spaceTicketPreferenceMap loads the caller's preferences for a page of
// tickets in one query. Ticket ids are tenant-unique, but the tenant filter is
// kept in the predicate so a malformed id can never read across tenants.
func spaceTicketPreferenceMap(ctx context.Context, q spaceQuerier, tenantID, actorKind, actorID string, ticketIDs []string) (map[string]string, error) {
	out := map[string]string{}
	if actorKind == "" || actorID == "" || len(ticketIDs) == 0 {
		return out, nil
	}
	seen := map[string]bool{}
	unique := make([]string, 0, len(ticketIDs))
	for _, id := range ticketIDs {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return out, nil
	}
	args := []interface{}{tenantID, actorKind, actorID}
	for _, id := range unique {
		args = append(args, id)
	}
	rows, err := q.QueryContext(ctx,
		`SELECT ticket_id, state FROM space_ticket_prefs
		 WHERE tenant_id = ? AND actor_kind = ? AND actor_id = ? AND ticket_id IN (`+
			strings.TrimSuffix(strings.Repeat("?,", len(unique)), ",")+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, state string
		if err := rows.Scan(&id, &state); err != nil {
			return nil, err
		}
		out[id] = state
	}
	return out, rows.Err()
}

// applySpaceTicketPreferences projects a preference map onto ticket records.
func applySpaceTicketPreferences(tickets []spaceTicket, prefs map[string]string) {
	for i := range tickets {
		tickets[i].Preference = prefs[tickets[i].ID]
	}
}

// applySpaceEventPreferences marks ticket events the caller follows or mutes.
// The event itself is never removed or rewritten.
func applySpaceEventPreferences(events []spaceEvent, prefs map[string]string) {
	for i := range events {
		if events[i].ObjectType != "ticket" {
			continue
		}
		switch prefs[events[i].ObjectID] {
		case spacePrefFollow:
			events[i].Followed = true
		case spacePrefMute:
			events[i].Muted = true
		}
	}
}

func spaceTicketEventIDs(events []spaceEvent) []string {
	ids := make([]string, 0, len(events))
	for _, e := range events {
		if e.ObjectType == "ticket" {
			ids = append(ids, e.ObjectID)
		}
	}
	return ids
}

// spaceTicketPreference handles POST
// /v1/spaces/{space}/tickets/{ticket}/preferences for an API-key principal.
func (s *Server) spaceTicketPreference(ctx context.Context, p spacePrincipal, ref, ticketID string, body []byte) (spaceResult, error) {
	var req struct {
		State      string `json:"state"`
		MutationID string `json:"mutation_id"`
	}
	hash, err := decodeSpaceBody(body, &req)
	if err != nil {
		return spaceResult{}, err
	}
	state, err := normalizeSpacePreference(req.State)
	if err != nil {
		return spaceResult{}, err
	}
	return s.spaceTicketPreferenceMutation(ctx, p, ref, ticketID, state, req.MutationID, hash)
}

func normalizeSpacePreference(state string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "", "none", "clear":
		return "", nil
	case spacePrefFollow:
		return spacePrefFollow, nil
	case spacePrefMute:
		return spacePrefMute, nil
	}
	return "", spaceFail(http.StatusBadRequest, "state must be follow, mute or none")
}

// spaceTicketPreferenceMutation stores or clears one preference. It always
// uses the space membership check; preference is personal metadata, never an
// authorization grant.
func (s *Server) spaceTicketPreferenceMutation(ctx context.Context, p spacePrincipal, ref, ticketID, state, mutationID, hash string) (spaceResult, error) {
	actorKind, actorID := p.preferenceActor()
	if actorKind == "" {
		return spaceResult{}, spaceFail(http.StatusForbidden, "this credential has no ticket preference identity")
	}
	var sp *spaceRecord
	var t *spaceTicket
	return s.spaceMutate(ctx, p, spaceMutation{ID: mutationID, Action: "ticket.preference", Hash: hash},
		func(tx *sql.Tx) (string, string, error) {
			var err error
			sp, _, err = authorizeSpace(ctx, tx, p, ref, "reader", true)
			if err != nil {
				return "", "", err
			}
			t, err = loadSpaceTicket(ctx, tx, sp.ID, ticketID)
			if err != nil {
				return "", "", err
			}
			return "ticket:" + t.ID + ":preference:" + actorKind + ":" + actorID, sp.ID, nil
		},
		func(tx *sql.Tx) (int, interface{}, error) {
			now := spaceNow()
			if state == "" {
				if _, err := tx.ExecContext(ctx,
					`DELETE FROM space_ticket_prefs WHERE tenant_id = ? AND space_id = ? AND ticket_id = ? AND actor_kind = ? AND actor_id = ?`,
					p.TenantID, sp.ID, t.ID, actorKind, actorID); err != nil {
					return 0, nil, err
				}
			} else if _, err := tx.ExecContext(ctx,
				`INSERT INTO space_ticket_prefs (space_id, tenant_id, ticket_id, actor_kind, actor_id, state, updated_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?)
				 ON CONFLICT(space_id, ticket_id, actor_kind, actor_id) DO UPDATE SET state = excluded.state, updated_at = excluded.updated_at`,
				sp.ID, p.TenantID, t.ID, actorKind, actorID, state, now); err != nil {
				return 0, nil, err
			}
			return http.StatusOK, map[string]interface{}{
				"space_id": sp.ID, "ticket_id": t.ID, "preference": state,
			}, nil
		})
}

// spaceTicketAction applies claim, assign, close or reopen under a revision
// precondition. The UPDATE itself re-checks state, owner and revision, so two
// writers racing on the same revision cannot both succeed even if their
// transactions were ever interleaved.
func (s *Server) spaceTicketAction(ctx context.Context, p spacePrincipal, ref, ticketID, action string, body []byte) (spaceResult, error) {
	var req struct {
		ExpectedRevision int64    `json:"expected_revision"`
		AssigneeKeyID    int64    `json:"assignee_key_id"`
		ResolutionCode   string   `json:"resolution_code"`
		Summary          string   `json:"summary"`
		Reason           string   `json:"reason"`
		EvidenceRefs     []string `json:"evidence_refs"`
		MutationID       string   `json:"mutation_id"`
	}
	hash, err := decodeSpaceBody(body, &req)
	if err != nil {
		return spaceResult{}, err
	}
	switch action {
	case "claim", "assign", "close", "reopen":
	default:
		return spaceResult{}, spaceFail(http.StatusNotFound, "unknown ticket action")
	}
	if req.ExpectedRevision <= 0 {
		return spaceResult{}, spaceFail(http.StatusBadRequest, "expected_revision is required")
	}
	if err := spaceCheckText("summary", req.Summary, spaceMaxSummaryBytes, false); err != nil {
		return spaceResult{}, err
	}
	if err := spaceCheckText("reason", req.Reason, spaceMaxSummaryBytes, false); err != nil {
		return spaceResult{}, err
	}
	var sp *spaceRecord
	var t *spaceTicket
	var role string
	return s.spaceMutate(ctx, p, spaceMutation{ID: req.MutationID, Action: "ticket." + action, Hash: hash},
		func(tx *sql.Tx) (string, string, error) {
			need := "writer"
			if action == "assign" {
				need = "admin"
			}
			sp, role, err = authorizeSpace(ctx, tx, p, ref, need, false)
			if err != nil {
				return "", "", err
			}
			t, err = loadSpaceTicket(ctx, tx, sp.ID, ticketID)
			if err != nil {
				return "", "", err
			}
			return "ticket:" + t.ID, sp.ID, nil
		},
		func(tx *sql.Tx) (int, interface{}, error) {
			conflict := func(msg string) error {
				return spaceConflict(msg, map[string]interface{}{"ticket_id": t.ID, "revision": t.Revision, "state": t.State, "owner": t.Owner})
			}
			if t.Revision != req.ExpectedRevision {
				return 0, nil, conflict("revision_conflict: ticket changed since expected_revision")
			}
			isOwner := t.Owner != nil && t.Owner.KeyID == p.KeyID
			now := spaceNow()
			var (
				kind     string
				evidence []string
				payload  = map[string]interface{}{}
				set      string
				args     []interface{}
				where    string
			)
			switch action {
			case "claim":
				if t.State != "open" {
					return 0, nil, conflict("ticket_closed: reopen it before claiming")
				}
				if t.Owner != nil {
					return 0, nil, conflict("already_claimed")
				}
				kind = "claimed"
				set, args = `owner_key_id = ?, owner_label = ?`, []interface{}{p.KeyID, p.Label}
				where = ` AND state = 'open' AND owner_key_id IS NULL`
				t.Owner = &spaceActor{KeyID: p.KeyID, Label: p.Label}
				payload["owner"] = t.Owner
			case "assign":
				if t.State != "open" {
					return 0, nil, conflict("ticket_closed: reopen it before assigning")
				}
				kind = "assigned"
				where = ` AND state = 'open'`
				if req.AssigneeKeyID == 0 {
					set, args = `owner_key_id = NULL, owner_label = NULL`, nil
					t.Owner = nil
					payload["owner"] = nil
				} else {
					o, err := spaceWriterActor(ctx, tx, sp.ID, req.AssigneeKeyID)
					if err != nil {
						return 0, nil, err
					}
					set, args = `owner_key_id = ?, owner_label = ?`, []interface{}{o.KeyID, o.Label}
					t.Owner = o
					payload["owner"] = o
				}
			case "close":
				if t.State != "open" {
					return 0, nil, conflict("already_closed")
				}
				if !isOwner && role != "admin" {
					return 0, nil, spaceFail(http.StatusForbidden, "only the ticket owner or a space admin may close it")
				}
				if !spaceResolutionCodes[req.ResolutionCode] {
					return 0, nil, spaceFail(http.StatusBadRequest, "resolution_code must be resolved, duplicate or not_planned")
				}
				refs, err := s.validateEvidenceRefs(ctx, tx, sp, req.EvidenceRefs)
				if err != nil {
					return 0, nil, err
				}
				switch req.ResolutionCode {
				case "resolved":
					if len(refs) == 0 {
						return 0, nil, &spaceError{Code: http.StatusUnprocessableEntity, Msg: "evidence_required: a resolved closure needs at least one accessible evidence ref"}
					}
				case "duplicate":
					if len(refs) != 1 || !strings.HasPrefix(refs[0], "ticket:") || refs[0] == "ticket:"+t.ID {
						return 0, nil, &spaceError{Code: http.StatusUnprocessableEntity, Msg: "duplicate_requires_surviving_ticket: give exactly one ticket:<id> ref to another ticket in this space"}
					}
				case "not_planned":
					if strings.TrimSpace(req.Summary) == "" {
						return 0, nil, spaceFail(http.StatusBadRequest, "not_planned requires a summary explaining why")
					}
				}
				kind, evidence = "closed", refs
				refJSON, _ := json.Marshal(refs)
				set, args = `state = 'closed', resolution_code = ?, resolution_summary = ?, resolution_refs = ?`, []interface{}{req.ResolutionCode, req.Summary, string(refJSON)}
				where = ` AND state = 'open'`
				t.State = "closed"
				t.Resolution = &spaceResolution{Code: req.ResolutionCode, Summary: req.Summary, EvidenceRefs: refs}
				payload["resolution_code"], payload["summary"] = req.ResolutionCode, req.Summary
			case "reopen":
				if t.State != "closed" {
					return 0, nil, conflict("already_open")
				}
				if !isOwner && role != "admin" {
					return 0, nil, spaceFail(http.StatusForbidden, "only the ticket owner or a space admin may reopen it")
				}
				if strings.TrimSpace(req.Reason) == "" {
					return 0, nil, spaceFail(http.StatusBadRequest, "reason is required to reopen")
				}
				kind = "reopened"
				set, args = `state = 'open', resolution_code = NULL, resolution_summary = NULL, resolution_refs = NULL`, nil
				where = ` AND state = 'closed'`
				t.State, t.Resolution = "open", nil
				payload["reason"] = req.Reason
				if t.Owner != nil {
					payload["owner"] = t.Owner
				}
			}
			args = append(args, now, t.ID, req.ExpectedRevision)
			res, err := tx.ExecContext(ctx, `UPDATE space_tickets SET `+set+`, revision = revision + 1, updated_at = ? WHERE id = ? AND revision = ?`+where, args...)
			if err != nil {
				return 0, nil, err
			}
			if n, _ := res.RowsAffected(); n != 1 {
				return 0, nil, conflict("revision_conflict: ticket changed since expected_revision")
			}
			t.Revision++
			t.UpdatedAt = now
			payload["revision"] = t.Revision
			evBody := req.Summary
			if action == "reopen" {
				evBody = req.Reason
			}
			ev, err := appendSpaceEvent(ctx, tx, sp, p, "ticket", t.ID, kind, evBody, evidence, payload)
			if err != nil {
				return 0, nil, err
			}
			return http.StatusOK, map[string]interface{}{"ticket": t, "event": ev}, nil
		})
}

// ── Activity feed ────────────────────────────────────────────────────────────

func (s *Server) spaceEvents(ctx context.Context, p spacePrincipal, ref string, q map[string][]string) (spaceResult, error) {
	sp, _, err := authorizeSpace(ctx, s.db, p, ref, "reader", true)
	if err != nil {
		return spaceResult{}, err
	}
	after, err := decodeSpaceCursor(sp.ID, spaceQueryParam(q, "after"))
	if err != nil {
		return spaceResult{}, err
	}
	limit := spacePageLimit(spaceQueryParam(q, "limit"))
	rows, err := s.db.QueryContext(ctx, `SELECT `+spaceEventColumns+` FROM space_events WHERE space_id = ? AND seq > ? ORDER BY seq LIMIT ?`, sp.ID, after, limit+1)
	if err != nil {
		return spaceResult{}, err
	}
	events, err := scanSpaceEvents(rows)
	if err != nil {
		return spaceResult{}, err
	}
	hasMore := len(events) > limit
	if hasMore {
		events = events[:limit]
	}
	next := encodeSpaceCursor(sp.ID, after)
	if len(events) > 0 {
		next = encodeSpaceCursor(sp.ID, events[len(events)-1].Seq)
	}
	if actorKind, actorID := p.preferenceActor(); actorKind != "" {
		prefs, err := spaceTicketPreferenceMap(ctx, s.db, p.TenantID, actorKind, actorID, spaceTicketEventIDs(events))
		if err != nil {
			return spaceResult{}, err
		}
		applySpaceEventPreferences(events, prefs)
	}
	return spaceOK(http.StatusOK, map[string]interface{}{"space_id": sp.ID, "events": events, "next_cursor": next, "has_more": hasMore})
}

// ── Dropbox ──────────────────────────────────────────────────────────────────

func (s *Server) spaceDropboxList(ctx context.Context, p spacePrincipal, ref string, q map[string][]string) (spaceResult, error) {
	sp, _, err := authorizeSpace(ctx, s.db, p, ref, "reader", true)
	if err != nil {
		return spaceResult{}, err
	}
	before, err := decodeSpaceCursor(sp.ID, spaceQueryParam(q, "cursor"))
	if err != nil {
		return spaceResult{}, err
	}
	if before == 0 {
		before = 1<<62 - 1
	}
	limit := spacePageLimit(spaceQueryParam(q, "limit"))
	rows, err := s.db.QueryContext(ctx, `SELECT `+spaceEntryColumns+` FROM space_dropbox WHERE space_id = ? AND ord < ? ORDER BY ord DESC LIMIT ?`, sp.ID, before, limit+1)
	if err != nil {
		return spaceResult{}, err
	}
	defer rows.Close()
	out := []spaceEntry{}
	var ords []int64
	for rows.Next() {
		e, ord, err := scanSpaceEntry(rows)
		if err != nil {
			return spaceResult{}, err
		}
		out = append(out, *e)
		ords = append(ords, ord)
	}
	if err := rows.Err(); err != nil {
		return spaceResult{}, err
	}
	hasMore := len(out) > limit
	next := ""
	if hasMore {
		out = out[:limit]
		next = encodeSpaceCursor(sp.ID, ords[limit-1])
	}
	return spaceOK(http.StatusOK, map[string]interface{}{"space_id": sp.ID, "entries": out, "next_cursor": next, "has_more": hasMore})
}

func (s *Server) spaceDropboxGet(ctx context.Context, p spacePrincipal, ref, entryID string) (spaceResult, error) {
	sp, _, err := authorizeSpace(ctx, s.db, p, ref, "reader", true)
	if err != nil {
		return spaceResult{}, err
	}
	if !validSpaceEntryID.MatchString(entryID) {
		return spaceResult{}, errSpaceNotFound
	}
	e, _, err := scanSpaceEntry(s.db.QueryRowContext(ctx, `SELECT `+spaceEntryColumns+` FROM space_dropbox WHERE space_id = ? AND id = ?`, sp.ID, entryID))
	if err == sql.ErrNoRows {
		return spaceResult{}, errSpaceNotFound
	}
	if err != nil {
		return spaceResult{}, err
	}
	return spaceOK(http.StatusOK, map[string]interface{}{"entry": e})
}

// spaceDropboxPost stores a standalone memory with provenance. It never
// creates a ticket or changes one's state; linking only appends a
// memory_linked event to each named ticket's thread.
func (s *Server) spaceDropboxPost(ctx context.Context, p spacePrincipal, ref string, body []byte) (spaceResult, error) {
	var req struct {
		Title        string          `json:"title"`
		Text         string          `json:"text"`
		Provenance   spaceProvenance `json:"provenance"`
		EvidenceRefs []string        `json:"evidence_refs"`
		TicketIDs    []string        `json:"ticket_ids"`
		MutationID   string          `json:"mutation_id"`
	}
	hash, err := decodeSpaceBody(body, &req)
	if err != nil {
		return spaceResult{}, err
	}
	if err := spaceCheckTitle("title", req.Title, spaceMaxTitleRunes, false); err != nil {
		return spaceResult{}, err
	}
	if err := spaceCheckText("text", req.Text, spaceMaxTextBytes, true); err != nil {
		return spaceResult{}, err
	}
	if !spaceSourceKinds[req.Provenance.SourceKind] {
		return spaceResult{}, spaceFail(http.StatusBadRequest, "provenance.source_kind must be observation, finding, decision, receipt or note")
	}
	for name, v := range map[string]string{"agent_id": req.Provenance.AgentID, "session_id": req.Provenance.SessionID, "run_id": req.Provenance.RunID} {
		if v != "" && !validID.MatchString(v) {
			return spaceResult{}, spaceFail(http.StatusBadRequest, "provenance."+name+" is not a valid identifier")
		}
	}
	if err := spaceCheckTitle("provenance.source_locator", req.Provenance.SourceLocator, 512, false); err != nil {
		return spaceResult{}, err
	}
	if len(req.TicketIDs) > spaceMaxLinkedTickets {
		return spaceResult{}, spaceFail(http.StatusBadRequest, fmt.Sprintf("at most %d ticket_ids", spaceMaxLinkedTickets))
	}
	var sp *spaceRecord
	return s.spaceMutate(ctx, p, spaceMutation{ID: req.MutationID, Action: "dropbox.post", Hash: hash},
		func(tx *sql.Tx) (string, string, error) {
			sp, _, err = authorizeSpace(ctx, tx, p, ref, "writer", false)
			if err != nil {
				return "", "", err
			}
			return "space:" + sp.ID, sp.ID, nil
		},
		func(tx *sql.Tx) (int, interface{}, error) {
			refs, err := s.validateEvidenceRefs(ctx, tx, sp, req.EvidenceRefs)
			if err != nil {
				return 0, nil, err
			}
			tickets := []string{}
			seen := map[string]bool{}
			for _, id := range req.TicketIDs {
				if seen[id] {
					continue
				}
				seen[id] = true
				if _, err := loadSpaceTicket(ctx, tx, sp.ID, id); err != nil {
					if errors.Is(err, errSpaceNotFound) {
						return 0, nil, &spaceError{Code: http.StatusUnprocessableEntity, Msg: "ticket_not_in_space: " + id}
					}
					return 0, nil, err
				}
				tickets = append(tickets, id)
			}
			id, err := newSpaceObjectID("dbx_")
			if err != nil {
				return 0, nil, err
			}
			e := &spaceEntry{ID: id, SpaceID: sp.ID, Title: strings.TrimSpace(req.Title), Text: req.Text, Provenance: req.Provenance, EvidenceRefs: refs, TicketIDs: tickets,
				Author: spaceActor{KeyID: p.KeyID, Label: p.Label}, Link: spaceLink(sp.ID, "dropbox", id)}
			payload := map[string]interface{}{"title": e.Title, "ticket_ids": tickets, "source_kind": req.Provenance.SourceKind}
			ev, err := appendSpaceEvent(ctx, tx, sp, p, "dropbox", id, "posted", "", refs, payload)
			if err != nil {
				return 0, nil, err
			}
			e.CreatedAt = ev.CreatedAt
			provJSON, _ := json.Marshal(req.Provenance)
			refJSON, _ := json.Marshal(refs)
			tkJSON, _ := json.Marshal(tickets)
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO space_dropbox (id, space_id, tenant_id, ord, title, text, provenance, evidence, ticket_ids, author_key_id, author_label, created_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				id, sp.ID, sp.TenantID, ev.Seq, nullableString(e.Title), req.Text, string(provJSON), string(refJSON), string(tkJSON), p.KeyID, p.Label, e.CreatedAt); err != nil {
				return 0, nil, err
			}
			for _, tid := range tickets {
				if _, err := appendSpaceEvent(ctx, tx, sp, p, "ticket", tid, "memory_linked", "", []string{"dropbox:" + id}, map[string]interface{}{"entry_id": id, "title": e.Title}); err != nil {
					return 0, nil, err
				}
			}
			return http.StatusCreated, map[string]interface{}{"entry": e, "event": ev}, nil
		})
}
