package main

import "database/sql"

// Common Agent Space schema (v13). Additive only: the release policy is
// "compatible", so a broker rolled back to the previous binary simply
// ignores these tables and nothing it owns changes shape.
//
// Every table carries tenant_id or hangs off spaces(tenant_id) so that one
// query can never cross a tenant boundary by accident, and the legacy
// incident-report `tickets` table (tickets.go) is left untouched: the two
// systems share a word, not a schema.
var spaceSchemaMigration = migration{
	version:     13,
	description: "Common Agent Space: spaces, membership, tickets, events, dropbox, mutation receipts, api_keys.role",
	stmts: []string{
		`CREATE TABLE IF NOT EXISTS spaces (
			id                TEXT PRIMARY KEY,
			tenant_id         TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
			slug              TEXT NOT NULL,
			display_name      TEXT NOT NULL,
			status            TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','disabled')),
			created_by_key_id INTEGER NOT NULL,
			created_at        TEXT NOT NULL,
			updated_at        TEXT NOT NULL,
			UNIQUE(tenant_id, slug))`,
		`CREATE TABLE IF NOT EXISTS space_members (
			space_id          TEXT NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
			key_id            INTEGER NOT NULL REFERENCES api_keys(id) ON DELETE CASCADE,
			role              TEXT NOT NULL CHECK (role IN ('reader','writer','admin')),
			granted_by_key_id INTEGER NOT NULL,
			created_at        TEXT NOT NULL,
			updated_at        TEXT NOT NULL,
			PRIMARY KEY (space_id, key_id))`,
		`CREATE INDEX IF NOT EXISTS idx_space_members_key ON space_members(key_id)`,
		`CREATE TABLE IF NOT EXISTS space_tickets (
			id                 TEXT PRIMARY KEY,
			space_id           TEXT NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
			tenant_id          TEXT NOT NULL,
			ord                INTEGER NOT NULL,
			title              TEXT NOT NULL,
			body               TEXT NOT NULL DEFAULT '',
			state              TEXT NOT NULL CHECK (state IN ('open','closed')),
			owner_key_id       INTEGER,
			owner_label        TEXT,
			revision           INTEGER NOT NULL DEFAULT 1,
			author_key_id      INTEGER NOT NULL,
			author_label       TEXT NOT NULL,
			resolution_code    TEXT,
			resolution_summary TEXT,
			resolution_refs    TEXT,
			created_at         TEXT NOT NULL,
			updated_at         TEXT NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS idx_space_tickets_space ON space_tickets(space_id, state, owner_key_id, ord)`,
		`CREATE TABLE IF NOT EXISTS space_events (
			seq          INTEGER PRIMARY KEY AUTOINCREMENT,
			space_id     TEXT NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
			tenant_id    TEXT NOT NULL,
			object_type  TEXT NOT NULL,
			object_id    TEXT NOT NULL,
			kind         TEXT NOT NULL,
			actor_key_id INTEGER NOT NULL,
			actor_label  TEXT NOT NULL,
			body         TEXT,
			evidence     TEXT NOT NULL DEFAULT '[]',
			payload      TEXT NOT NULL DEFAULT '{}',
			created_at   TEXT NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS idx_space_events_space ON space_events(space_id, seq)`,
		`CREATE INDEX IF NOT EXISTS idx_space_events_object ON space_events(space_id, object_type, object_id, seq)`,
		`CREATE TABLE IF NOT EXISTS space_dropbox (
			id            TEXT PRIMARY KEY,
			space_id      TEXT NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
			tenant_id     TEXT NOT NULL,
			ord           INTEGER NOT NULL,
			title         TEXT,
			text          TEXT NOT NULL,
			provenance    TEXT NOT NULL,
			evidence      TEXT NOT NULL DEFAULT '[]',
			ticket_ids    TEXT NOT NULL DEFAULT '[]',
			author_key_id INTEGER NOT NULL,
			author_label  TEXT NOT NULL,
			created_at    TEXT NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS idx_space_dropbox_space ON space_dropbox(space_id, ord)`,
		`CREATE TABLE IF NOT EXISTS space_mutations (
			tenant_id     TEXT NOT NULL,
			key_id        INTEGER NOT NULL,
			mutation_id   TEXT NOT NULL,
			space_id      TEXT,
			action        TEXT NOT NULL,
			target        TEXT NOT NULL,
			payload_hash  TEXT NOT NULL,
			status_code   INTEGER NOT NULL,
			response_json TEXT NOT NULL,
			created_at    TEXT NOT NULL,
			PRIMARY KEY (tenant_id, key_id, mutation_id))`,
	},
	apply: func(tx *sql.Tx) error {
		present, err := columnExists(tx, "api_keys", "role")
		if err != nil || present {
			return err
		}
		_, err = tx.Exec(`ALTER TABLE api_keys ADD COLUMN role TEXT NOT NULL DEFAULT 'tenant'`)
		return err
	},
}

// Per-actor ticket attention (follow / mute). This is deliberately not a
// membership or authorization table: it records only what one already-
// authorized actor wants emphasised. A row can never grant access, change a
// ticket's owner or state, or hide an event from replay. `actor_kind` names
// the credential namespace ("key" for api_keys, "user" reserved for a future
// owner plane) so the two cannot collide.
var spacePreferenceMigration = migration{
	version:     14,
	description: "Common Agent Space: per-actor ticket follow/mute preferences (additive)",
	stmts: []string{
		`CREATE TABLE IF NOT EXISTS space_ticket_prefs (
			space_id   TEXT NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
			tenant_id  TEXT NOT NULL,
			ticket_id  TEXT NOT NULL REFERENCES space_tickets(id) ON DELETE CASCADE,
			actor_kind TEXT NOT NULL CHECK (actor_kind IN ('key','user')),
			actor_id   TEXT NOT NULL,
			state      TEXT NOT NULL CHECK (state IN ('follow','mute')),
			updated_at TEXT NOT NULL,
			PRIMARY KEY (space_id, ticket_id, actor_kind, actor_id))`,
		`CREATE INDEX IF NOT EXISTS idx_space_ticket_prefs_actor ON space_ticket_prefs(tenant_id, actor_kind, actor_id, ticket_id)`,
	},
}

// v12 is reserved for the mainline heurgraph schema, which the self-hosted
// edition does not ship. Keeping the number reserved means an OSS database and
// a mainline database advance through the same version sequence without
// skipping or re-running a step.
var ossReservedGraphMigration = migration{
	version:     12,
	description: "reserved (mainline heurgraph, not in the OSS edition)",
}

// Registered from its own init so it follows the baseline audit-index append
// (v11). Go initialises files in the order the toolchain sorts them.
func init() {
	migrations = append(migrations, ossReservedGraphMigration, spaceSchemaMigration, spacePreferenceMigration)
}

// columnExists reports whether table has the named column, so an additive
// migration can run against a database that already has it.
func columnExists(tx *sql.Tx, table, column string) (bool, error) {
	rows, err := tx.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}
