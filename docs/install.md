# Installing HeurChain (self-hosted, broker 0.6.9-oss.1)

Two supported paths: Docker Compose (recommended) or a native Linux service.
Both run the same broker binary with the following dependencies.

| Service | Role | Required |
|---|---|---|
| Redis 7 | Memories, BM25 index, sessions, cache | Yes |
| SQLite (built in) | Tenants, API keys, audit, schema version | Yes, no separate install |
| Embedder | Ollama (`nomic-embed-text`) or any OpenAI-compatible `/v1/embeddings` endpoint | Required for text-only writes. [Lexical-only search](#troubleshooting-lexical-only-search-and-embedding-failures) skips it. |
| Qdrant | Dense vector search | Strongly recommended. If Qdrant fails after embedding succeeds, hybrid search can still return BM25 matches. |

## Docker Compose

Requirements: Docker Engine with Compose 2.20 or later, about 2 GB RAM, and about 4 GB of disk for
the images and model (about 0.5 GB with an embedder you already run, below).

With Node 20 or later, you can use the [npm package](https://www.npmjs.com/package/heurchain)
in Bash or PowerShell without cloning the repository.

1. Run `npx heurchain init` to set up `./heurchain-server`.
2. If `init` succeeds, run `npx heurchain up` without changing directories.

To build from a clone instead, use the first block for Bash or Git Bash and the
second for PowerShell.
Use the default port shown here, or change the URL in the examples to match
`HEURCHAIN_PORT` from `deploy/.env`.

```bash
git clone https://github.com/peterjohannmedina/heurchain.git
cd heurchain
cp deploy/.env.example deploy/.env
chmod 600 deploy/.env
# Edit deploy/.env: set ADMIN_USER and a long random ADMIN_PASS.
docker compose -f deploy/compose.yaml up -d --build
docker compose -f deploy/compose.yaml exec ollama ollama pull nomic-embed-text
curl -fsS http://127.0.0.1:8080/ready
```

```powershell
git clone https://github.com/peterjohannmedina/heurchain.git
Set-Location heurchain
Copy-Item deploy/.env.example deploy/.env
# Edit deploy/.env: set ADMIN_USER and a long random ADMIN_PASS.
docker compose -f deploy/compose.yaml up -d --build
docker compose -f deploy/compose.yaml exec ollama ollama pull nomic-embed-text
Invoke-RestMethod http://127.0.0.1:8080/ready
```

On first start the broker creates its SQLite database from the built-in schema.
`/ready` checks SQLite, Redis and Qdrant. If the model pull or readiness check fails
while the stack is starting, wait briefly and try again. Use
`docker compose -f deploy/compose.yaml ps` to see stalled services. The write below
also verifies the embedder.

### Prebuilt broker image

`--build` compiles the broker from this checkout. Without it,
`docker compose -f deploy/compose.yaml up -d` pulls the
prebuilt multi-arch image (linux/amd64, linux/arm64) from
`ghcr.io/peterjohannmedina/heurchain-broker` and builds from source only if it cannot pull.
That skips the Go toolchain image (about 860 MB) and the compile. Images are published from
master by the [broker image workflow](../.github/workflows/broker-image.yml) with three tags:
`src-<hash>` (the hash of `broker/` and the Dockerfile; `node deploy/image-tag.mjs` prints it
for your checkout), `sha-<commit>` and `master`. Pin one with `HEURCHAIN_BROKER_TAG` in
`deploy/.env`; the npm package pins the `src-` tag of the source it ships.

### Using an embedder you already run

By default the stack includes Ollama (`deploy/compose.ollama.yaml`, about 3.3 GB). To use an
embedder you already have instead, set in `deploy/.env`

```sh
HEURCHAIN_EMBEDDER_COMPOSE=compose.no-embedder.yaml
```

and point `embed:` in `deploy/broker.yaml` at it. This skips the bundled Ollama download and
startup. The broker still requests embeddings. For host Ollama, the npm command
`npx heurchain init --embedder host-ollama` writes both settings. For an OpenAI-compatible
server, run `npx heurchain init` with `--embedder openai`, `--embed-url` (the full
embeddings URL) and `--embed-model` (the model name).

- **Ollama on the host:** `provider: ollama`, `ollama_url: "http://host.docker.internal:11434"`
  (the broker container resolves `host.docker.internal` to the host), then
  `ollama pull nomic-embed-text` on the host.
- **An OpenAI-compatible API** (OpenAI, TEI, vLLM, LM Studio, or Ollama's `/v1/embeddings`):
  `provider: openai`, `ollama_url: ""`, `openai_url` (the full `/v1/embeddings` URL) and
  `openai_model`. The broker needs a non-empty `OPENAI_API_KEY` in `deploy/.env` for this
  provider: the real key, or any placeholder for a keyless local endpoint.

Choose the embedder before storing memories: vectors from different models are not comparable,
so switching later means re-storing or starting a new store.

### Create a tenant and API key

A tenant is an isolated memory space (a person, a team, or a project). Each tenant has its own API keys.

Compose loads the admin values for the broker. For a manual request, enter the
same username and password from `deploy/.env` at the prompts.

```bash
read -r -p 'Broker admin username: ' ADMIN_USER
curl -fsS --user "$ADMIN_USER" -X POST http://127.0.0.1:8080/admin/tenants \
  -H 'Content-Type: application/json' \
  -d '{"name":"My team","email":"me@example.com"}'
```

```powershell
# PowerShell 7.2+. Use unencrypted Basic auth only at the loopback URL below.
$BrokerAdmin = Get-Credential -UserName (Read-Host 'Broker admin username') -Message 'Enter the broker admin password'
$Tenant = Invoke-RestMethod http://127.0.0.1:8080/admin/tenants -Method Post `
  -Authentication Basic -Credential $BrokerAdmin -AllowUnencryptedAuthentication `
  -ContentType 'application/json' -Body '{"name":"My team","email":"me@example.com"}'
```

The response contains `tenant_id` and `api_key`. The key is shown once; store it in your
secret manager and keep it out of logs and screenshots. In PowerShell, the response stays
in `$Tenant`. If you installed from npm, use the ID and key returned by `npx heurchain tenant`.
Every request sends the tenant in `X-HeurChain-Tenant: <tenant_id>` and the
key in `X-HeurChain-API-Key: <api_key>` (or as `Authorization: Bearer <api_key>`).

### Try it

The search sends a separate request and should return the ID from the write receipt.

```bash
read -r -p 'Tenant ID: ' TENANT
read -r -s -p 'API key: ' KEY
printf '\n'
H=(-H "X-HeurChain-API-Key: $KEY" -H "X-HeurChain-Tenant: $TENANT" -H 'Content-Type: application/json')
curl -fsS http://127.0.0.1:8080/store "${H[@]}" \
  -d '{"agent_id":"me","text":"The staging database moved to port 5433 on 2026-11-01.","tags":["fact"]}'
curl -fsS http://127.0.0.1:8080/search "${H[@]}" -d '{"text":"staging database port"}'
```

```powershell
if (-not $Tenant) {
  # For npm setup, enter the values returned by npx heurchain tenant.
  $Tenant = @{
    tenant_id = Read-Host 'Tenant ID'
    api_key = Read-Host 'API key' -MaskInput
  }
}
$MemoryHeaders = @{
  'X-HeurChain-API-Key' = $Tenant.api_key
  'X-HeurChain-Tenant' = $Tenant.tenant_id
}
$Saved = Invoke-RestMethod http://127.0.0.1:8080/store -Method Post -Headers $MemoryHeaders `
  -ContentType 'application/json' -Body '{"agent_id":"me","text":"The staging database moved to port 5433 on 2026-11-01.","tags":["fact"]}'
$Found = Invoke-RestMethod http://127.0.0.1:8080/search -Method Post -Headers $MemoryHeaders `
  -ContentType 'application/json' -Body '{"text":"staging database port"}'
$Saved
$Found.results | Where-Object id -eq $Saved.id
```

A successful write reports `stored: true` and an `id`. With `indexed: false`, the
memory was stored and indexing needs attention. Check the broker and index service
logs before relying on search. A complete smoke test returns the same ID and the
port decision from the separate search request.

`GET /openapi.json` describes every endpoint.

## Troubleshooting lexical-only search and embedding failures

To find an existing memory while the embedder or Qdrant is down, send
`"retrieval_mode":"lexical"` in the body of [`POST /search`](../broker/qdrant.go).
This [search mode](../broker/recall_options.go) uses Redis BM25 and skips query
embedding and Qdrant for that request only. There is no broker-wide lexical-only setting.

Reuse the headers from [Try it](#try-it) and words from a stored, active memory.
If the example write succeeded, look for its `id` in `results`.

```bash
curl -sS -i http://127.0.0.1:8080/search "${H[@]}" \
  -d '{"text":"staging database port","retrieval_mode":"lexical"}'
```

```powershell
# PowerShell 7
$Lexical = Invoke-WebRequest http://127.0.0.1:8080/search -Method Post -Headers $MemoryHeaders `
  -ContentType 'application/json' -Body '{"text":"staging database port","retrieval_mode":"lexical"}' `
  -SkipHttpErrorCheck
$Lexical.StatusCode
$Lexical.Content
```

Repeat the search with just `{"text":"staging database port"}` for the default
`hybrid` mode. Check `retrieval.options.retrieval_mode` and compare the
[backend statuses](../broker/recall.go) under `retrieval`, even if `results` is empty.

| What you see | What it means and what to do |
|---|---|
| Lexical search, `200`, `bm25_status: "ok"`, `dense_status: "skipped"` | Keyword search ran as requested. The broker omits `embedding_model`. |
| Hybrid search, `200`, `bm25_status: "ok"`, `dense_status: "failed"` | The broker obtained a query vector but dense retrieval failed. Only keyword matches remain. Check Qdrant and the broker logs. |
| Hybrid or dense search, `500`, `"error":"embedding failed"` | The broker stopped before retrieval. Retry explicitly with `lexical` while you fix the embedder. |
| `POST /search`, `503`, `"error":"search unavailable"` | Check the broker logs. This can happen if both hybrid backends fail or the only requested backend fails, such as Qdrant in `dense` mode. |
| Text-only [`POST /store` or `POST /query`](../broker/handlers.go), `503`, `"error":"embedding service unavailable"` | The broker could not generate a vector. The failed write saved nothing. Both routes also accept a caller-supplied `embedding`. |
| `POST /store`, `202`, `stored: true`, `indexed: false` | The record was saved but indexing is incomplete. Check the `warning` and broker logs. If you retry, use the same content and the returned `id`. |

`GET /health` checks Redis and SQLite. [`GET /ready`](../broker/readiness.go) also
checks Qdrant and returns `503` with `status: "not_ready"` if that check fails.
Check `QDRANT_URL` (Compose sets `http://qdrant:6333`) and, for
`qdrant: "unauthorized"`, `QDRANT_API_KEY`. Neither endpoint probes the embedder.

To test embedding without writing a memory, use the same headers to send
`{"text":"probe"}` to `POST /embed`. Expect `200` with an `embedding` array or
`500` with `"error":"embedding failed"` on provider failure.

### Check the embedding provider

The broker [selects one provider](../broker/embed.go). A failed Ollama request
never falls back to OpenAI, even with `OPENAI_API_KEY` set. Check the `embed`
section in [`deploy/broker.yaml`](../deploy/broker.yaml) and restart the broker
after changing it.

- For bundled Ollama, use `provider: ollama`, `ollama_url: "http://ollama:11434"`
  and `ollama_model: "nomic-embed-text"`. Confirm the [model pull](#docker-compose) succeeded.
- For an [OpenAI-compatible endpoint](#using-an-embedder-you-already-run), set
  `provider: openai`, `openai_model` and the full `openai_url` ending in
  `/v1/embeddings`. Set the URL explicitly for a local server because it defaults
  to `https://api.openai.com/v1/embeddings`. If `openai_key` is absent or empty,
  the broker reads `OPENAI_API_KEY` from its environment.
- With `provider` unset, the [config loader](../broker/config.go) chooses Ollama
  at `http://localhost:11434` if you omit `ollama_url`, and `openai` if you set
  `ollama_url: ""`. With `provider: ollama`, an empty URL stops startup.

After recovery, repeat the hybrid search. Look for `bm25_status: "ok"`,
`dense_status: "ok"` and the expected `embedding_model` under `retrieval`
(`ollama:nomic-embed-text` with the bundled defaults).

## Connecting agents over MCP

The broker serves MCP on the same port:

- Streamable HTTP (preferred, stateless): `http://<host>:8080/mcp/sse` with `POST`
- Legacy SSE: `GET /mcp/sse` plus `POST /mcp/message`

Claude Code example:

```sh
claude mcp add --transport http heurchain http://127.0.0.1:8080/mcp/sse \
  --header "X-HeurChain-API-Key: $KEY" --header "X-HeurChain-Tenant: $TENANT"
```

For Claude Code, Codex CLI, Copilot in VS Code, Antigravity and Muse Code,
`node tools/setup/cli.mjs connect` does this for you and keeps the key out of client config
files; see [agent-setup.md](agent-setup.md).

Restarting the broker drops legacy SSE sessions (they live in memory); Streamable HTTP
clients are unaffected.

### Opt in to restoring archived memories over MCP

Vault export writes one Markdown file per record plus a `manifest.json` with file names,
tiers, revisions and SHA-256 digests. Export and import have their own window
(`server.vault_export_timeout_seconds`, default 1800). Version-1 archives still import.

By default, restoring a vaulted memory requires the admin-only HTTP endpoint
`POST /admin/vault/rehydrate`. To let MCP clients restore a memory by `doc_id`, set
this in the broker configuration and restart the broker:

```yaml
features:
  mcp_vault_rehydrate: true
```

Enable this only if every tenant API key holder on this broker may reactivate archived
memories within their own tenant. When enabled, authenticated MCP clients see
`heurchain_vault_rehydrate` in `tools/list`. The tool does not accept a tenant ID or
admin credentials; it restores to the active set of the authenticated tenant only.
Leaving the option omitted or `false` keeps the tool unavailable. The HTTP endpoint
remains admin-only either way.

The similarly named `heurchain_promote` does the opposite: it conditionally archives
an active memory. It does not boost retrieval or confirm that a fact is correct.

## Maintenance mode

Set `maintenance_mode: true` in `deploy/broker.yaml` and restart the broker before an
index or Qdrant window. Background workers stay stopped. Mutating memory, session and
space REST routes return `503` with `Retry-After`. MCP initialization and read tools stay
available, and calls to mutating tools return an MCP tool error. `/health`, `/ready` and the
REST checkpoint resume route keep serving. `GET /ready` reports `maintenance_mode: true`.

Authenticated admins can still create tenants, revoke keys, inspect the index outbox
and drain it. The following curl commands prompt for the admin password.

```sh
curl -fsS --user "$ADMIN_USER" http://127.0.0.1:8080/admin/index/outbox
curl -fsS --user "$ADMIN_USER" -X POST http://127.0.0.1:8080/admin/index/drain
```

The drain reports `complete: true` only when the outbox is empty; deferred retries and
lease contention are reported as an incomplete drain. Turn the flag off and restart when
the window ends.

## Agent Space

Authenticated API keys can create tenant-private spaces, manage membership, open and
answer ticket threads, post standalone memories and read an ordered activity feed through
`/v1/spaces` or the `heurchain_space_*` / `heurchain_ticket_*` MCP tools. A space is
visible only to its members; a key from another tenant receives `404`. A key whose
`api_keys.role` is `mcp-client-read` is capped at the `reader` role and its MCP session
lists only read-only tools. The self-hosted broker does not mint that role; ordinary
tenant keys can write.

## Exposing it beyond localhost

Compose publishes the broker on `127.0.0.1:8080` only. To reach it from other machines,
put a TLS reverse proxy (Caddy, nginx, Traefik) in front of it, and keep Redis, Qdrant and
Ollama on the private network. For example, a Caddyfile:

```
memory.example.com {
    reverse_proxy 127.0.0.1:8080
}
```

## Native Linux service

1. Install Redis 7, Qdrant and an embedder (Ollama or an OpenAI-compatible server) on the host.
   If you restrict Redis commands, allow `INFO`. Without it the broker cannot rule out a Redis
   restart during a consolidation sweep, so it cannot confirm that a larger tenant's sweep finished.
2. Build: `cd broker && CGO_ENABLED=0 go build -trimpath -o heurchain-broker .` (Go 1.23 or newer).
3. Install the binary to `/usr/local/bin/heurchain-broker`.
4. Copy `deploy/broker.yaml` to `/etc/heurchain/broker.yaml`. Change `redis.addr` to
   `127.0.0.1:6379`, `embed.ollama_url` to `http://127.0.0.1:11434`, and `server.bind` to
   `127.0.0.1`.
5. Create `/etc/heurchain/broker.env` (mode 0600) with `ADMIN_USER`, `ADMIN_PASS` and
   `QDRANT_URL=http://127.0.0.1:6333`.
6. Create a `heurchain` system user, install `deploy/systemd/heurchain-broker.service`, then
   `systemctl enable --now heurchain-broker`.

## Cooperative agent visibility

Set `features.cross_agent_visibility: true` in the broker configuration to enable
per-agent isolation for `POST /query`. With the flag enabled, `agent_id` identifies
the requesting agent. Use `PUT /agent-settings` with the author agent's ID and
`isolated: true` to hide that author's memories from other requesting agents.
Queries without an agent ID retain the tenant-wide view. Agent IDs are
self-declared, so this feature organizes memories among cooperating agents.

## Backups

Stop or quiesce the broker before taking backups so the stores reflect the same state.

- Back up the Redis AOF/RDB files in the `redis-data` volume (or `/var/lib/redis`).
  Redis holds active and archived memories, including vault records. The legacy
  `vault.path` setting is accepted for compatibility and has no effect.
- Back up SQLite with `sqlite3 /var/lib/heurchain/broker.db ".backup broker-backup.db"`.

That SQLite path is for a native install. On Compose the database is inside the
`broker-data` volume and the broker image has no `sqlite3`, so stop the stack, copy the
three stores out, and run `sqlite3` on the copy:

```bash
BACKUP="heurchain-backup-$(date +%Y%m%d-%H%M%S)" &&
  (umask 077 && mkdir "$BACKUP") &&
  docker compose -f deploy/compose.yaml stop &&
  docker compose -f deploy/compose.yaml cp redis:/data "$BACKUP/redis-data" &&
  docker compose -f deploy/compose.yaml cp broker:/var/lib/heurchain "$BACKUP/broker-data" &&
  docker compose -f deploy/compose.yaml cp qdrant:/qdrant/storage "$BACKUP/qdrant-data" &&
  sqlite3 "$BACKUP/broker-data/broker.db" ".backup '$BACKUP/broker-backup.db'" &&
  echo "Backup complete: $BACKUP"
docker compose -f deploy/compose.yaml start
```

The directory holds every memory and the API key hashes. On Linux and macOS it is created
readable only by you; on Windows, keep it in a folder that other users cannot open. A
complete backup prints `Backup complete` and contains `broker-backup.db`; delete a directory
without that file. Always copy into a new directory: when the target already exists,
`docker compose cp` puts the new copy inside it and leaves the old files where a restore
would read them.

Back up the `qdrant-data` volume (Qdrant's storage directory on a native install) at the
same time. The broker does not rebuild lost Qdrant data. Redis marks each record as already
indexed, so the background indexer does not queue it again, and there is no bulk reindex
command. After a loss, keyword search still works, but search by meaning misses the affected
memories. `/ready` does not detect this: it checks that Qdrant answers, and always reports
`"index_coverage": "not_checked"`. Storing a memory again with the same ID and content
indexes that one memory again.

Keep the backup with a few read-only facts recorded at the same time. A restore drill
compares the restored copy against them:

- For each tenant: the active, archived and forgotten counts. Read them with
  `redis-cli` (prefix `docker compose -f deploy/compose.yaml exec redis` on Compose):

  ```bash
  redis-cli SCARD "tenant:$TENANT:vecs"
  redis-cli --scan --pattern "tenant:$TENANT:vault:*" | wc -l
  redis-cli --scan --pattern "tenant:$TENANT:memory:forgotten:*" | wc -l
  ```

  They print the active, archived and forgotten counts, in that order.

  Don't compare `DBSIZE`. Auth-cache and rate-limit keys expire, so the total key
  count falls after a backup even though nothing was lost.
- One ID in each state: an active ID, an archived ID (`POST /memory/list` with
  `{"filters":{"status":"archived"}}`) and a forgotten ID (the `resource` of a
  `memory.forget` row in `audit_log`). A synthetic record works well as the active
  ID, for example `restore-drill-2026-12` stored in a test tenant.
- SHA-256 checksums of the backup files.

### Restore drill (isolated, non-destructive)

The drill shows that a backup restores and is consistent. It never touches the running
stack: it works on copies in a scratch directory, with its own Redis container and
broker port.

Run it in a Linux, macOS or WSL shell. Git Bash on Windows rewrites the container path in
step 2, so the drill Redis would start empty and a good backup would look lost.

> **STOP.** The drill never needs the live Redis, SQLite file or Qdrant, the Compose
> project, or the `redis-data`, `broker-data` and `qdrant-data` volumes. If a step
> would read from or write to any of those, stop. Restoring over live data is a
> separate, destructive operation that this drill does not cover. Restore live data
> only after the drill passes, and keep the current files as a rollback point.

1. Check the backup checksums, then copy the backup into a scratch directory. Copy the
   whole Redis data directory: Redis 7 keeps the AOF as several files plus a manifest
   under `appendonlydir/`, next to `dump.rdb`. Work only on the copy.

   ```bash
   DRILL=/tmp/heurchain-restore-drill
   (umask 077 && mkdir "$DRILL") &&
     cp -r /path/to/backup/redis-data "$DRILL/redis-data" &&
     cp /path/to/backup/broker-backup.db "$DRILL/broker.db"
   ```

   If `mkdir` reports that the directory exists, a previous drill was not cleaned up, and
   nothing is copied. Clean up as in step 6 first.

2. Start a throwaway Redis on the copy. Give it a name and a loopback port that the
   live stack does not use. Plain `docker run` keeps it outside the Compose project.
   `--user` keeps the copy owned by you, so cleanup needs no root.

   ```bash
   docker run -d --name heurchain-restore-drill -p 127.0.0.1:6390:6379 \
     --user "$(id -u):$(id -g)" -v "$DRILL/redis-data:/data" redis:7.4-alpine \
     redis-server --appendonly yes --appendfsync everysec
   drill_redis() { docker exec heurchain-restore-drill redis-cli "$@"; }
   drill_redis INFO persistence | grep -E '^(loading|aof_enabled|aof_last_write_status):'
   ```

   Expect `loading:0`, `aof_enabled:1` and `aof_last_write_status:ok`.

   Some backups have `dump.rdb` and no `appendonlydir/`, for example from a native
   Redis without AOF. Start those with `--appendonly no` and expect `aof_enabled:0`.
   With `--appendonly yes`, Redis 7 ignores a lone `dump.rdb`, starts empty and writes
   an empty AOF. The count check in the next step catches that, and a live restore
   would lose the data the same way.

3. Check each store, then check them against each other.
   - **Redis:** run the three count commands with `drill_redis` instead of `redis-cli`. Each
     count must equal the one you recorded.
   - **SQLite:** expect `ok`, no foreign-key rows, schema version `14` for
     0.6.9-oss.1 and the tenants you expect:

     ```bash
     sqlite3 "$DRILL/broker.db" "PRAGMA integrity_check; PRAGMA foreign_key_check;
       SELECT MAX(version) FROM schema_version; SELECT id, status FROM tenants;"
     ```

   - **Across them:** every tenant ID with Redis records must have a row in
     `tenants`. List the IDs in Redis with
     `drill_redis --scan --pattern 'tenant:*' | cut -d: -f2 | sort -u`. A tenant in Redis
     with no SQLite row means the two files are from different times. Take a new
     backup with all writers stopped.

4. Check the recorded IDs. Replace `$ID` with each one in turn.
   - **Active:** `drill_redis SISMEMBER "tenant:$TENANT:vecs" $ID` returns `1`, and
     `drill_redis HGET "tenant:$TENANT:vec:$ID" text` returns the text you stored.
   - **Archived:** `drill_redis EXISTS "tenant:$TENANT:vault:$ID"` returns `1`. The ID must
     be absent from the active set (`SISMEMBER` returns `0`) and have no
     `tenant:$TENANT:vec:$ID` hash.
   - **Forgotten:** `drill_redis GET "tenant:$TENANT:memory:forgotten:$ID"` returns a
     tombstone that holds only the ID, revision and time. `SISMEMBER` returns `0`,
     and `EXISTS` returns `0` for `tenant:$TENANT:vec:$ID`, `tenant:$TENANT:vault:$ID`
     and `tenant:$TENANT:memory:versions:$ID`.

   If an ID was forgotten after the backup was taken, the backup has no tombstone for
   it, so the record comes back. Forget does not erase backups. Before using that
   backup for a real restore, forget those IDs again.

5. Optionally, read the records through a broker. Run a second broker against the
   copies, built as in [Native Linux service](#native-linux-service). Copy
   `broker.yaml` to `$DRILL/broker.yaml`, then change these settings:

   ```yaml
   server:
     bind: "127.0.0.1"
     port: "18090"            # not the live broker port
   redis:
     addr: "127.0.0.1:6390"   # the drill Redis
   sqlite:
     path: "/tmp/heurchain-restore-drill/broker.db"   # the copy, not the live file
   maintenance_mode: true     # no background workers; writes return 503
   ```

   Start it with `QDRANT_URL` set explicitly to an address with no Qdrant, for example
   `QDRANT_URL=http://127.0.0.1:9 heurchain-broker -config "$DRILL/broker.yaml"`.
   If `QDRANT_URL` is unset, the broker uses `http://localhost:6333`, which may be a
   live Qdrant. Qdrant uses the tenant ID as the collection name, so the drill would
   share collections with live data. Without Qdrant, `/health` reports ok and `/ready`
   returns `503`, as expected. The copy keeps the live API keys. With the tenant's key,
   `POST /memory/get` returns `"status": "active"` or `"archived"` for those IDs and
   `410` for the forgotten one. `POST /store` returns `503`.

6. Clean up only what the drill created. Stop the drill broker if you started one,
   then remove its container and scratch directory:

   ```bash
   docker rm -f heurchain-restore-drill
   rm -rf "$DRILL"
   ```

   Don't use `docker compose down -v`, `docker volume prune` or a wildcard `rm`. They
   reach beyond the drill. Check the backup checksums again to confirm the drill did
   not change the backup.

### Creation times in a Vault archive

`POST /admin/vault/import` checks every record before it writes any. `created_at` may be an
RFC 3339 time, an ISO or SQLite time without a zone, or a date such as `2024-01-15`; values
without a zone are UTC. A value made only of digits is read by its length:

| Digits | Read as | Example |
|---|---|---|
| 8 | `YYYYMMDD` date, UTC | `20240115` |
| 10 | Unix seconds | `1705312800` |
| 13 | Unix milliseconds | `1705312800123` |

Any other length, a sign, an impossible date such as `20240230`, or a 10- or 13-digit value that
starts with `0` is refused. The import then answers 400, `reason` names the file, the value and
the accepted forms, and no record in the archive is written. The date is not compared with the
current time.

**Archives that imported before and are now refused.** Earlier versions read an integer of any
length as Unix seconds, so `2024` restored as 1970-01-01. `reason` names the first refused file.
Extract the archive and correct `created_at` in the frontmatter of that Markdown file:

- If you know the time, write it in RFC 3339, for example `created_at: 2024-01-15T00:00:00Z`.
  A genuine count of Unix seconds with fewer than 10 digits also has to be written this way:
  `946684800` is `2000-01-01T00:00:00Z`.
- If you do not, leave the value empty and mark it unknown:

  ```yaml
  created_at:
  created_at_state: unknown
  ```

Then zip the files again and repeat the import. Keep `manifest.json` in the archive. Import does
not check its digests, so the digest of an edited file does not need updating. Also check any
8-digit value: it was read as seconds in 1970 and is now read as a date.

An archive exported by this version needs no correction. A stored integer that import would
refuse, or read as a different time, is exported in RFC 3339, or as unknown if it does not stand
for a usable time.

## Upgrading from the 1.x Node edition

The 1.x Node/Ansible edition (last release 1.4.2) stored memories in its own Redis layout.
Broker 0.6.x uses a different data model and **does not read 1.x data in place**. Run the
new stack alongside the old one, with separate Redis instances, and re-store the memories you
want to keep through `POST /store` (an export script against the 1.x API is the simplest
route). No automated 1.x migration tool ships in this release. Keep the 1.x deployment until
you have checked the results.

## Upgrading from 0.6.1-oss.1

Broker 0.6.9-oss.1 keeps the same Redis record layout and applies additive schema
migrations in place: v12 is reserved, v13 adds the Agent Space tables and
`api_keys.role`, and v14 adds per-actor ticket preferences. Existing archives, sessions,
memories and API keys continue to work.

1. Stop the broker or quiesce all writers, including operator activity, before taking a
   coordinated Redis, SQLite and Qdrant backup. See [Backups](#backups).
2. Replace the broker binary or image and start it. The migration log names each version
   as it applies.
3. Check `GET /health` reports `0.6.9-oss.1` and `GET /ready` is ready.
4. Re-run agent setup for each client:
   `node tools/setup/cli.mjs connect --client <client> --tenant <tenant_id> --apply`.
   Include `--recall-hook` or `--no-recall-hook` if you explicitly chose either setting in
   an older setup that did not record the preference. The new setup remembers your choice.
5. Export one tenant and inspect `manifest.json` before relying on the new archive format.
   Version-1 archives remain importable. With the Bash variables from the quickstart:

   ```bash
   curl -fsS --user "$ADMIN_USER" "http://127.0.0.1:8080/vault/export?tenant_id=$TENANT" -o vault.zip
   unzip -p vault.zip manifest.json
   ```

Compose uses private on-disk scratch space on the broker data volume for exports and
restores. Keep enough free space for the compressed upload (up to 1 GiB per restore)
and concurrent operations. Native installs can set `HEURCHAIN_VAULT_SCRATCH_DIR` to an
existing writable directory with capacity for those operations. By default native installs
use the operating system's temporary directory. Linux and macOS unlink the open
scratch file immediately. On Windows, scratch files are removed when the request ends.

For an active ID, restore compares the exact body text, including whitespace.
An identical body is a replay: the active record keeps its own tags, metadata, agent,
namespace and creation time, and differences in them are not reported. A different body
leaves the current record intact, including when its active membership is missing or
another writer stored it while the restore was running. Both count toward `skipped`.
The `conflicted` count includes only differing bodies. The `conflicted_ids` array lists
the first 100 such IDs in archive order and is empty when there are none. If more were
skipped, `conflicted_ids_truncated` is true and the count still covers all conflicts.

Restore never replaces or reactivates an ID that is in the archived tier. The same body
comparison and receipt fields apply: a different body is a conflict, an identical body is
only skipped, and the archived record keeps its tier, tags, metadata, revision and history
either way. Nothing is embedded or charged for a record that is already archived when
restore reaches it. If an ID is in both tiers, the active record decides. To make an
archived record active again, rehydrate it; to replace its body, store the new text under
the same ID.

An identical replay of active content with the same record kind restores missing
membership and queues indexing while preserving the content revision and history.
Older records with no kind are ordinary records. A checkpoint restored over an
otherwise identical ordinary record with missing membership creates a new revision.
An existing checkpoint remains immutable. Same-kind repairs create no new store
charge or store audit entry, and vault restore counts them as skipped. If completion of
the original content write was unknown, a successful repair confirms only its own
indexing work. The original write remains unconfirmed, with no retroactive usage or
store audit entry.

An interrupted restore reports confirmed imported, skipped and failed counts, plus the
interruption reason. If a Redis write lost its acknowledgement, the receipt also reports
an `unconfirmed` count when the broker cannot verify completion of the exact write,
including its active membership and durable indexing work. The audit log records the
outcome even after client disconnect.

If you must roll back, restore the pre-upgrade Redis/SQLite backup rather than running an
older binary against a migrated database. The new tables are additive, but older binaries
do not understand the new session/space records.
