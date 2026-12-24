# Inspect dense point presence for one tenant

`GET /admin/index/presence` is a read-only operator diagnostic. It checks whether
Qdrant returned a point under the expected logical owner for each eligible
member of one bounded Redis active set. It is available in maintenance mode.

Use admin Basic authentication and exactly one configured tenant header
(default `X-HeurChain-Tenant`) containing an active tenant ID. Omit the tenant
API key, query string and request body. There is no apply mode.

For a request with `X-HeurChain-Tenant: example-tenant`, a successful response
might look like this.

```json
{
  "advisory": true,
  "status": "observed",
  "tenant_id": "example-tenant",
  "checked": 3,
  "present": 2,
  "missing": 1
}
```

- `present` counts requested wire IDs returned once with the exact, case-sensitive
  `source_id` expected by the broker.
- `missing` counts requested IDs omitted from a valid retrieval result. A backend
  error, including a collection 404, never counts as a missing point.
- `checked` equals `present` plus `missing`. The response contains no document
  IDs, text, embeddings or backend error bodies.

## When the diagnostic withholds counts

| HTTP | Status | Meaning |
| --- | --- | --- |
| 400, 401, 404, 405 | `unknown` | Invalid scope, authorization, tenant availability or method. |
| 409 | `unknown` | More than 64 raw members, no eligible records, incomplete source evidence or a changed snapshot. |
| 409 | `ambiguous` | Another logical ID could own an eligible wire ID, or a returned point names a different owner. |
| 503 | `unknown` | Both diagnostic slots are busy, a dependency failed, the request was interrupted or the reply could not establish presence and ownership. This includes legacy points without `source_id`. |

A refusal includes an `error` code and no partial counts. For `snapshot_changed`
a later request starts a new observation. There is no cursor or partial sample.

## Bounds and interpretation

Each broker process admits at most two concurrent observations across all
tenants. Each observation holds one Redis connection during the point lookup.
When both slots are occupied, the broker returns `503` with `diagnostic_busy`
before accessing Redis. Other routes do not use these slots.

The broker checks cardinality before enumerating in one Redis 7 `EVAL_RO` script.
The 64-member cap includes stale, forgotten and archived residue. IDs must
be valid and at most 128 bytes. The broker rechecks the exact membership under
`WATCH`. It excludes records with a Forget tombstone or a vault copy before
checking embedding field length. An eligible ID sharing a wire UUID with any
other raw member makes ownership ambiguous.

The broker uses a ten-second work context and at most one Qdrant point
retrieval. It requests only `source_id` and disables vectors. The diagnostic
limits Qdrant response headers to 8 KiB and the response body to 32 KiB.
It reads at most one extra body byte to detect overflow. It rejects trailers
after reading to EOF, including undeclared `Content-Range`, before decoding
the result. It also rejects redirects, duplicate decision fields and
unexpected point IDs.

A final read-only transaction checks for changes to the watched
set, hashes, tombstones and vault keys during the probe. Even an unrelated
change to a watched hash can invalidate the result.

Redis and Qdrant can change independently. This observation cannot establish
index coverage, content freshness, vector validity or the absence of orphaned
points. Records outside the Redis active set are outside the check. The route
leaves the outbox, projections, lifecycle markers and ordinary indexing limits
unchanged.
