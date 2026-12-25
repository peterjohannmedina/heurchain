# HeurChain API — Agent Onboarding

**Base URL:** `http://localhost:8080`

You are an AI agent connecting to HeurChain — a persistent vector memory broker.
Read this once at the start of any new session. It answers: what to store, when
to store it, how to retrieve it, and how sessions work.

---

## Authentication

Memory endpoints require two headers (discovery, health and readiness are public):

```
X-HeurChain-API-Key: hc_<32-hex>
X-HeurChain-Tenant: <uuid>
```

**If these are not configured:** use the client secret store or ask the user to
configure the connection. Never log credentials or save secret values in memories.

---

## First-run checklist

Run these steps in order at the start of every new session:

1. **`GET /memory/manifest`** — see what's already stored (tag counts, agent
   counts, 10 most-recent items). Do this BEFORE asking the user for anything
   that might already be in memory (credentials, project context, decisions).
2. **Use the configured connection.** Recall credential locations and purposes,
   never copy secret values into agent memory.
3. **`POST /session/start`** — open a session. Save the returned `session_id`
   and pass it in `metadata.session_id` on every `/store` call this conversation.
4. **`GET /agent/{your_agent_id}`** — recall your agent's own recent memories.
   Review before starting work.
5. **At conversation end:** store a concise summary tagged `conversation`
   with `metadata.session_id`. Leave the session open until it expires if you
   want to replay its context.

---

## Inspect, correct, forget and checkpoint

POST /memory/get and /memory/list inspect exact records, including archives.
POST /memory/update requires expected_revision and a correction reason. Retained
superseded versions are explicit history, not ordinary recall.
POST /memory/forget requires expected_revision and confirm=true. Verify the
cleanup_complete receipt. It covers that ID and its retained versions, not
backups, independent copies or previously returned client context.
POST /memory/checkpoint saves concise working context; /memory/resume reads it by
ID without dense indexing. Retain checkpoint_id in the harness handoff and verify
stored=true. A host hook or proactive agent call must invoke it; MCP does not
intercept automatic compaction. New snapshots need new IDs.
List/search/query accept conjunctive structured filters for author, namespace,
tags, lifecycle dates and scalar metadata. Search/query return active records.
Keep secrets/private reasoning out of all memories and checkpoints.

## Core write/read endpoints

### `POST /store` — write a memory item

This example uses fictional IDs. Choose a unique ID for the new memory and
use your own agent and session IDs.

```json
{
  "id":       "example-orchard-map-001",
  "text":     "The orchard map uses blue markers for pear trees.",
  "agent_id": "example-map-editor",
  "tags":     ["decision", "project-context"],
  "metadata": {
    "session_id": "ses_example_001",
    "source":     "design-note",
    "project":    "example-orchard"
  }
}
```

Optional top-level fields:
- `id` — stable key for this item. If omitted, the server assigns a UUID.
- `embedding` (float[]) — bring your own 768-dim vector. Omit to let the server embed via BAAI/bge-base-en-v1.5.
- `namespace` — decay tier: `ops` | `notes` | `self`. Default `notes`.

#### Choosing a namespace

Memories lose activation as they age and gain it each time they are retrieved.
Below a threshold an item is moved to the cold vault, where it is preserved but
**stops appearing in `/search` and `/query` results**. The namespace sets how
fast that clock runs:

| namespace | decays | use for |
|-----------|--------|---------|
| `ops` | fastest | transient operational detail — job output, retry chatter, one-off status |
| `notes` (default) | medium | ordinary working memory |
| `self` | slowest | durable facts about the user, the agent, or the project you want kept |

Pick `self` for anything you would be annoyed to lose in a month. An
unrecognised value returns `400` rather than silently falling back, so a typo
cannot quietly retier your memories.

#### Verify the write and read it back

Check that `stored` is `true` and the returned `id` matches the one you sent.
These examples show selected response fields.

HTTP `200` means the memory was stored and indexed.

```json
{ "id": "example-orchard-map-001", "stored": true, "indexed": true }
```

HTTP `202` means the memory was stored but indexing is incomplete.
There is no need to resend the write.

```json
{ "id": "example-orchard-map-001", "stored": true, "indexed": false }
```

Use `POST /memory/get` with the same ID to check the saved text against the
original decision and inspect the current revision.

```json
{ "id": "example-orchard-map-001" }
```

If the write times out, look up that ID first. Retry only if needed, using
the same ID and content.
For corrections, use `POST /memory/update` with the reviewed revision in
`expected_revision` and a reason.

---

### `POST /query` — semantic similarity search

```json
{
  "text":      "what should I retrieve",
  "agent_id":  "kimi",
  "tags":      ["credential"],
  "top_k":     5,
  "threshold": 0.6
}
```

- `agent_id` — optional. By default, matches that agent's writes. With
  `features.cross_agent_visibility` enabled, it identifies the requesting agent
  for cooperative visibility.
- `tags` — optional. A memory matches if it has any requested tag.
- `top_k` — default 10, max 100
- `threshold` — cosine similarity floor, default 0.0

Response `200`:
```json
{
  "count": 2,
  "results": [
    {
      "id":         "uuid",
      "score":      0.87,
      "text":       "the stored content",
      "agent_id":   "kimi",
      "tags":       ["credential"],
      "metadata":   { "session_id": "ses_abc123" },
      "created_at": "2026-05-13T18:00:00Z"
    }
  ]
}
```

---

### `POST /search` — hybrid BM25 + dense search (RRF fusion)

Send text, limit (default 10, maximum 50), qdrant_candidates (default 50,
maximum 200), and optional agent_id/tags. The broker embeds the text and fuses
positive BM25 matches with dense results. Agent matching is exact; tags match
any requested tag. These filters apply before the final result limit.

Results contain source text, metadata, canonical document IDs, and available
BM25/dense ranks and scores. The retrieval object reports backend status,
candidate limits, unresolved IDs and missing text. A failed leg may return a
degraded result, including an empty result; inspect bm25_status/dense_status.

/store projects into both indexes. HTTP 200 with indexed=true
confirms completed indexing. HTTP 202 with stored=true and indexed=false means
the memory is durable and the background worker will retry dense indexing.
Use the same document ID if you retry the write yourself.

---

### `POST /embed` — embed without storing

```json
{ "text": "..." }
```

Response: `{ "embedding": [...768 floats...] }`. Use when you control storage yourself.

---

## Session lifecycle

Sessions group recent writes for replay until the session expires or is ended.
Any authorized key in the tenant can use a session.

### `POST /session/start`

```json
{ "agent_id": "kimi", "ttl_seconds": 3600 }
```

Response: `{ "session_id": "ses_..." }`

Save `session_id` and pass it in `metadata.session_id` on every `/store` call
this conversation. `ttl_seconds` defaults to 3600 (1 hour). A linked store
refreshes the session TTL.

### `POST /session/end`

```json
{ "session_id": "ses_..." }
```

Response: `{ "ok": true }`

Use this when you want to discard replay context immediately. Store your summary
first. Ending the session removes it from session recall and clears its context
list. Stored memories, including the summary, remain available through normal
memory retrieval.

### `GET /session/{session_id}/context?n=20`

Returns recent memory text from an active session in newest-first order.
The default is 20 items and the maximum is 50.

```json
{
  "items": ["A recent memory from this session"]
}
```

Use `GET /agent/{agent_id}/recall` or `heurchain_agent_recall` to find open
session IDs. Use `GET /agent/{agent_id}` or `POST /search` to find stored summaries
after a session ends or expires.

---

## Agent recall

### `GET /agent/{agent_id}` — your agent's recent memories

Returns recent memories written by this `agent_id`. Call at session start to
re-orient before starting any task.

### `GET /agents` — list active agents

Returns distinct `agent_id` values from the last 7 days. Use to discover what
other agents have contributed to this tenant's memory.

---

## Memory manifest

### `GET /memory/manifest`

```json
{
  "total":  42,
  "tags":   [{ "tag": "credential", "count": 3 }],
  "agents": [{ "agent_id": "kimi", "count": 18 }],
  "recent": [{ "id": "...", "agent_id": "...", "tags": [...], "created_at": "..." }],
  "tag_taxonomy": ["credential","decision","fact","project-context","system-config","conversation","code"],
  "generated_at": "2026-05-13T18:00:00Z"
}
```

**Always call this at the start of any non-trivial task.**

---

## Vault

### `GET /vault/stats`

Vector count, byte estimate, oldest/newest item timestamps for this tenant.

### `POST /promote` (MCP: `heurchain_promote`)

Conditionally archives one active memory if its activation is below the configured
threshold. It is not a retrieval boost: archived memories are not returned by active
search or query. Use this only to explicitly archive a memory, not to confirm a fact.
The explicit single-memory operation is not subject to the consolidation dry-run setting.
A missing or forgotten ID returns 404. Retrying an archived ID returns HTTP 200 with
`promoted: false`, `reason: already_vaulted` and `activation: null`, and moves nothing.
A memory that keeps changing during the request returns 409, stays active and can be retried.
A memory whose creation time is unknown returns 409 and stays active.

### `POST /vault/flush-working-memory`

Runs one consolidation pass across the tenant's active memories. It respects the
configured archive policy and dry-run setting. `flushed: true` reports a completed pass.
`promoted` counts archived memories and is zero in dry-run mode.
A large tenant can need several requests. With the threshold policy, a request that runs
out of time returns 503 with `flushed: false` and `incomplete: true`, and the next one continues
the same pass. The same reply reports a selected memory that could not be archived.
`promoted` counts what one request confirmed. Memories stored or changed after `pass_started_at` may
wait for the next pass. If a retry gets the same error naming Redis INFO, the operator has to allow
that command.

### `GET /vault/export`

A zip archive containing every vector item for this tenant, one Markdown file
per item (YAML frontmatter: id, tenant, agent_id, created_at, tags; then the
body text; then the item's metadata as a fenced JSON block). Embeddings are not
included, so a restore re-embeds each body server-side. Use for backup or
migration.

### `POST /admin/vault/rehydrate?tenant_id=...`

Admin-only recovery of one vaulted document. Send a JSON body with a `doc_id` field; the
broker restores Redis, BM25, and Qdrant from the preserved embedding and
returns `duration_ms`. A newer active record returns `409 Conflict`.

### `heurchain_vault_rehydrate` (opt-in MCP tool)

Restore one archived memory to active retrieval by passing its `doc_id`. The tool
appears in `tools/list` only when the operator enables `features.mcp_vault_rehydrate`.
It uses your authenticated tenant and takes no tenant ID or admin credentials. Use
exact memory inspection first if you only need to read an archived memory. If the tool
is unavailable, ask the operator to restore the memory using the admin endpoint.

---

## What to store and when

**What goes in `text`:** anything that should survive past this conversation.

| Content | Tag | Example |
|---|---|---|
| Credential location | system-config | Which secret store holds the configured connection, without its value |
| Architecture decision | `decision` | `"Chose PostgreSQL over MySQL — reason: JSON operators"` |
| User-stated fact | `fact` | `"The user's email is alex@example.com"` |
| Project layout | `project-context` | `"OpenClaw: VM 242, user rm, pnpm monorepo at ~/openclaw"` |
| Server / env config | `system-config` | `"HeurChain tenant abc-123, key rotated 2026-05-13"` |
| Session summary | `conversation` | One-paragraph summary of what was done and what's pending |
| Code snippet | `code` | Small, self-contained snippet useful across sessions |

**What NOT to store:** raw conversation transcripts, large file contents, data
that changes every run (dynamic UUIDs, ephemeral timestamps), anything that
belongs in a repo or config file.

**When to call `/store`:**

- **Connection configured**: record its purpose and secret-store location only;
  never the API key, token or password itself.
- **Decision made** — when you and the user agree on an approach, architecture
  choice, or policy. Tag `decision`.
- **User states a fact** — name, email, preference, account info. Tag `fact`.
- **Context eviction** — context window filling up; store a summary before
  truncating. Tag `conversation`.
- **Session end** — one-paragraph summary of accomplishments and open items.
  Tag `conversation`.
- **NOT after every message** — that produces retrieval noise. Store selectively.

**Chunking:** max 512 tokens (~2000 chars) per item. Split larger content into
segments; link them via `metadata.session_id` or a shared `id` prefix
(e.g. `doc-plan-1`, `doc-plan-2`).

---

## Tags

Tag rules: lowercase alphanumeric, dash or underscore, max 32 chars, max 16 per item.

**Taxonomy** — use these names for cross-agent consistency:

| Tag | Use for |
|---|---|
| `credential` | Credential locations and purposes; never secret values |
| `decision` | Architecture, tooling, or policy choices |
| `fact` | User-stated facts, preferences, account info |
| `project-context` | Project structure, stack, file locations |
| `system-config` | Server config, env vars, host addresses |
| `conversation` | Session summaries, ephemeral notes |
| `code` | Code snippets, scripts, config files |

---

## Error handling

| Status | Meaning | Action |
|---|---|---|
| `200` | Success | — |
| `400` | Bad request (missing field, malformed JSON) | Fix payload, do not retry |
| `401` | Auth failed (bad/missing key or tenant) | Ask user for correct credentials |
| `404` | Item or session not found | Do not retry |
| `429` | Rate limit exceeded | Body: `{"limit":60,"current":63}`. Back off 60 s then retry |
| `5xx` | Server error | Exponential backoff, max 3 attempts. Report if persistent |

All error responses are JSON: `{ "error": "description" }`.

---

## OpenClaw / Hermes integration

- Set `agent_id` to `"openclaw"` or `"hermes"` consistently across all sessions for this tenant.
- At first boot: store your MCP server list, model routing config, and workspace
  path under tag `system-config`.
- Each session start: call `GET /agent/openclaw` (or `/agent/hermes`) before any task.
- If the HeurChain MCP server is configured, prefer MCP tools
  (`mcp__heurchain__heurchain_search`, `mcp__heurchain__heurchain_vault_export`).
  Fall back to direct HTTP if MCP is unavailable.

---

## Discovery

- `GET /` — this document (`text/markdown` default; `Accept: application/json` for structured spec). Send tenant headers to get a manifest summary appended.
- `GET /health` — service liveness (no auth)
- `GET /ready` — Redis/SQLite and authenticated Qdrant read connectivity (no auth); 503 if a dependency fails. Does not attest index coverage.
- `GET /memory/manifest` — tenant memory summary (auth required)
- `GET /openapi.json` — OpenAPI 3 spec (no auth)

