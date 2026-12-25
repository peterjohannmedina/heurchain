# Changelog

All notable changes to the self-hosted edition of HeurChain.

## Versioning

Broker versions in this edition read `<mainline>-oss.<n>`: `0.6.1-oss.1` is cut from the
mainline 0.6.1 broker, and `oss.<n>` counts changes made only in the self-hosted OSS edition.
`GET /health` reports the version and `"edition": "oss"`. The GitHub release tag for the
initial self-hosted broker is `v0.6.1`. npm packages use `npm-v*` tags.

## [0.6.9-oss.1] - 2026-11-29

### Added
- Vault export format version 2: every archive now carries `manifest.json` with each
  record's file name, tier, revision and SHA-256 digests. Record text round-trips byte
  for byte, including memories that contain their own headings or code blocks. A memory
  stored as a bare vector carries that vector; records with text are re-embedded on
  import. Export and import run under their own configurable window
  (`server.vault_export_timeout_seconds`, default 30 minutes), and an interrupted export
  aborts its HTTP stream instead of closing a deceptively valid ZIP.
- Common Agent Space over HTTP and MCP: tenant-private spaces, membership roles, ticket
  threads, a memory dropbox, an ordered activity feed, follow/mute preferences and
  idempotent mutations. Every operation is API-key and membership scoped; no hosted
  identity provider is involved.
- MCP `initialize` now returns short standing memory instructions, and
  `heurchain_vault_export` returns the archive as an embedded `application/zip`
  resource instead of corrupting it as text.
- Maintenance mode (`maintenance_mode: true`): background workers do not start,
  mutating REST routes return 503, MCP mutations return a tool error, and `GET /ready` reports the fence. Admin
  endpoints `GET /admin/index/outbox` and `POST /admin/index/drain` remain available.
- Agent setup supports GitHub Copilot in VS Code, Antigravity and Muse Code alongside
  Claude Code and Codex. Muse has opt-in recall. Copilot uses portable stdio MCP and
  Antigravity CLI offers a marked memory rule in `GEMINI.md`.

### Changed
- A store that replays unchanged content adds no usage event, audit row or duplicate
  session-context entry; a changed store still records all three.
- Correcting or re-tagging a memory preserves its access count.
- The rank-cut consolidation selector never takes a tenant below
  `demote_min_working_set` (default 100) and reports a skipped sweep as a retryable
  failure instead of a completed flush.
- API-key checks bound bcrypt process-wide, answer throttled checks with 429 and
  `Retry-After`, skip bcrypt for an empty key, and re-check SQLite on a cache hit so a
  revoked key cannot authenticate from cache. Admin key revocation is tenant-scoped.
- MCP sessions authenticated with a read-only key list and accept only read-only tools.
- Session TTLs are capped at 30 days; an out-of-range value can no longer overflow to a
  negative TTL that deletes the session it just created.

### Upgrade notes
- Schema migrations are additive: v12 is reserved for the mainline graph schema, and
  v13/v14 add the Agent Space tables plus `api_keys.role`. Existing 0.6.1-oss.1
  databases migrate in place; take the usual Redis and SQLite backup first.
- Re-run `node tools/setup/cli.mjs connect --client <client> --apply` after upgrading so
  a deployed recall hook or bridge is replaced with the current runtime. Carry forward
  an explicit `--recall-hook` or `--no-recall-hook` choice from older setup versions.
- Version-1 vault archives still import. A version-1 reader ignores the new
  `manifest.json` and unknown frontmatter keys, so an archive written here remains
  readable by an older broker.

## Unreleased

- The threshold consolidation selector reads the tenant's own set of active memories instead of
  scanning every key in Redis. In a large database its time limit used to expire first: the
  sweep reported nothing, the next one started over, and some memories were never evaluated.
  A sweep that runs out of time is now logged and counted as `sweep_incomplete` in
  `GET /vault/stats`, and the next sweep continues it. After a broker restart the worker goes
  on with the next tenant. `POST /vault/flush-working-memory` answers 503 with
  `flushed: false` and `incomplete: true` when work remains, including a selected memory that
  could not be archived; retry to continue. Both replies carry `pass_started_at`. A memory
  hash that is missing from the tenant's active set is no longer archived.
- If Redis denies `INFO`, a threshold sweep that needs more than one page is always reported as
  incomplete, because a Redis restart during it cannot be ruled out. Allow `INFO` for the user the
  broker connects as.
- A live consolidation sweep no longer waits past its time limit for another write to the same
  tenant, such as a slow store. A `POST /vault/flush-working-memory` that runs out of time there
  under the threshold policy answers 503 with `incomplete: true`. Before, the server's write
  timeout could close the connection without a reply.
- `sweep_incomplete` also counts a sweep that ends before it has read its saved progress. A flush
  that ends there answers 503 without `pass_started_at`, because the start of its pass is unknown.
- `GET /admin/index/presence` is a read-only admin diagnostic that reports whether Qdrant
  returned a point under the expected owner for each eligible member of one tenant's active
  set. It observes at most 64 members, refuses ambiguous or changing evidence, and never
  counts a backend error as a missing point.
- Vault restore no longer replaces or reactivates a memory that is in the archived tier.
  Before, an older backup overwrote the newer archived body and was reported as an
  ordinary import. The archived record is now left unchanged and counted in `skipped`; a
  different body also counts in `conflicted` and is listed in `conflicted_ids`. An
  ordinary `/store` to an archived ID still reactivates it.
- Archiving never copies a forgotten memory into the vault. Keys loaded into a running Redis from
  an older dump, or an older broker, can put a record back beside its tombstone; the background
  sweeps, the vault flush and `POST /promote` moved it to the archived tier. They now leave it
  alone. A ranked sweep no longer counts such a record toward its cut or
  `demote_min_working_set`, or stops at it.
- The automatic recall hook (1.3.0-oss.3) escapes `<` and `>` in recalled text, record IDs and
  agent IDs, tells the model so, replaces control characters with spaces and keeps each record
  on one line, so a stored memory can no longer close the `<heurchain-recall>` block that
  marks it as untrusted. Re-run `connect` for each client to
  replace an installed hook.
- Vault archives may carry `created_at_state: unknown` when the original creation time is
  unavailable. Import, storage, export, manifest, search and agent context preserve that
  state instead of substituting import time; old-client `/store` updates keep it. Version-1
  archives continue to import as before; pre-state backups with blank timestamps restore as
  unknown, and an empty broker backup is a no-op. The restore record cap is configurable with
  `server.vault_import_record_limit` (default 100000).
- Known archive timestamps keep nanosecond precision. Preflight rejects invalid offsets,
  nonzero digits beyond nanoseconds and UTC years outside 0001-9999 before writing any
  records. Extra trailing zeros are accepted. An ordinary update of a
  record that has no creation time records it as unknown instead of stamping the update time.
- Vault import reads a digit-only `created_at` by its length: 8 digits are a `YYYYMMDD` date in
  UTC, 10 digits are Unix seconds and 13 digits are Unix milliseconds. Any integer was read as
  seconds before, so `2024` and `20240115` restored as known dates in 1970. An impossible date, a
  sign, a leading zero on an epoch value or any other length now fails preflight with the accepted
  forms named, and nothing is written. Stored values are read as before. Export writes a stored
  integer that import would refuse or date differently as RFC 3339, so the broker's own archives
  stay restorable. To fix an archive that is now refused, see "Creation times in a Vault archive"
  in docs/install.md.
- A `manifest.json` that lacks `format`, `count` or `records`, or whose `active`/`archived`
  totals are not integers, is read strictly: blank creation times are rejected rather than
  restored as unknown, as for any malformed manifest.
- Ranked demotion no longer skips a tenant because some records have
  `created_at_state: unknown`. The cut is `demote_fraction` of the dated records only.
  Undated records are never demoted by rank, stay active and count toward
  `demote_min_working_set`. In such a tenant stale active-set members (IDs
  with no record) no longer block the sweep, provided the dated records read are at least
  `demote_fraction` of the dated and stale members together. A record that exists but cannot be
  scored still skips it. Importing an unknown creation time over a stored record that already
  has a known one keeps the known time.
- `POST /promote` returns 409 instead of 500 when a memory keeps changing during the request
  (retry it) or when its creation time is unknown. The memory stays active in both cases.
- Prebuilt multi-arch broker images (linux/amd64, linux/arm64) on
  `ghcr.io/peterjohannmedina/heurchain-broker`; `docker compose up -d` pulls them and builds
  only as a fallback. The Dockerfile cross-compiles instead of emulating.
- The bundled Ollama moved to `deploy/compose.ollama.yaml`, included by default.
  `HEURCHAIN_EMBEDDER_COMPOSE=compose.no-embedder.yaml` uses an embedder you already run
  without downloading Ollama. Compose 2.20 or later is required (for `include`).
- npm package 3.0.0 bundles the whole self-hosted edition (broker source, Compose stack, agent
  setup, skill, docs) with a `heurchain` CLI: `npx heurchain init`, `up`, `tenant`, `connect`.
- Agent setup for Claude Code CLI and Codex CLI (`tools/setup/cli.mjs`): verifies the broker and
  key, adds the MCP entry, installs the `heurchain-memory` skill and registers an automatic
  recall hook (`UserPromptSubmit`). Recall is on by default only for client builds qualified
  against this broker build (Claude Code 2.1.329 and Codex CLI 0.170.0 on Windows). It has
  three off switches and supports repeat setup, upgrade, uninstall and rollback. See
  docs/agent-setup.md.
- The `heurchain-memory` skill explains hook-initiated recall and asks agents to save under their
  own agent ID.
- `deploy/compose.yaml`: `HEURCHAIN_PORT` changes the published host port (default 8080).
- Removing an agent's usage events preserves audit history and records the removal.
- Cooperative query visibility uses the stored agent ID when explicit author provenance is absent.
- Session recall lists active sessions, and linked writes keep replay available for the session TTL.
- `POST /query` scores a corpus in batches and reads text and metadata only for the memories it
  returns, or in small batches when a metadata filter needs them. With a large synthetic tenant,
  one query could exhaust the broker's memory. The response is encoded one result at a
  time. Results with equal scores are now ordered by ID; their order was arbitrary.
- `GET /memory/manifest`, the tenant summary on `GET /` and `GET /agent/{agent_id}` read a
  corpus in batches of 256 and leave embeddings in Redis. With a large synthetic tenant, one of
  these calls could exhaust the broker's memory. `GET /agent/{agent_id}` also encodes its response
  one memory at a time. Responses are unchanged.
- MCP `tools/list` no longer advertises `"required": null` for `heurchain_space_list`; a tool
  without required arguments omits the member, which strict MCP clients and JSON Schema
  validators reject when it is `null`.
- `POST /admin/tenants` (and `heurchain tenant`) stores the tenant and its first API key in one
  transaction. A failed key write no longer leaves an active tenant with no usable key.

## [0.6.1-oss.1] - 2026-11-10

### Changed
- This release omits features that are incompatible with the self-hosted version. Core
  memory, hybrid search, sessions, recall, MCP, the vault and consolidation are unchanged.
- Configuration files written for the mainline 0.6.1 broker still load: settings for the
  omitted features are accepted and ignored. Schema versions match mainline 0.6.1.

### Added
- `GET /health` reports `"edition": "oss"`.

## [0.6.1] - 2026-11-10

The self-hosted edition moves from the 1.x Node.js service to the Go memory broker, frozen at
version 0.6.1.

### Changed
- Replaced the 1.x Node.js/Ansible deployment with the Go broker (`broker/`), a Docker Compose
  stack (`deploy/`) and a systemd unit.
- Authentication uses per-tenant API keys (`X-HeurChain-API-Key` + `X-HeurChain-Tenant`),
  created through the admin API.
- The broker creates its SQLite schema on first start; no manual schema step.

### Omitted
- Features that are incompatible with the self-hosted version. Tenants, API keys, rate
  limits and the admin API are included.

### Fixed (0.6.1 broker)
- An empty `embed.ollama_url` with no `embed.provider` now selects the OpenAI-compatible
  embedder instead of falling back to `localhost:11434`, and `embed.legacy_model_aliases`
  keeps vectors stored under an older model label searchable.

## [1.4.2] and earlier

The Node.js edition. See git history up to commit `0e0f6e1`.
