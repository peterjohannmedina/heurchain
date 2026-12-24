package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// Lifecycle metadata follows the existing Redis persistence/backup boundary.
// Tombstones deliberately have no TTL: a stale import must not resurrect a
// forgotten ID. Historical content is bounded and purged by forget.
const memoryRevisionRetention = 100
const memoryRevisionByteLimit = 1 << 20

var errMemoryForgotten = errors.New("memory was forgotten; this ID cannot be reused")
var errMemoryConflict = errors.New("memory revision changed; fetch the current memory before correcting it")
var errMemoryNotFound = errors.New("memory not found")
var errCheckpointImmutable = errors.New("checkpoint snapshots cannot be corrected; save a new checkpoint ID")

func memoryTombstoneKey(tenant, id string) string {
	return "tenant:" + tenant + ":memory:forgotten:" + id
}
func memoryVersionsKey(tenant, id string) string {
	return "tenant:" + tenant + ":memory:versions:" + id
}
func memoryVaultKey(tenant, id string) string { return "tenant:" + tenant + ":vault:" + id }

// Read-side tombstone filter. Forget removes every copy it can see, but
// residue can come back without passing a tombstone-aware write: an older
// broker running after a forget (0.4.4 accepts the ID again), or a Redis
// restore from before the forget. Every path that returns, counts, exports,
// projects or cites memory content therefore checks the tombstone itself
// instead of trusting that cleanup was final.

// memoryForgotten reports whether id has a lifecycle tombstone.
func memoryForgotten(ctx context.Context, rdb *redis.Client, tenant, id string) (bool, error) {
	n, err := rdb.Exists(ctx, memoryTombstoneKey(tenant, id)).Result()
	if err != nil {
		return false, fmt.Errorf("read memory tombstone: %w", err)
	}
	return n > 0, nil
}

// tombstoneHidden is the read-side check for a pipelined EXISTS on a
// tombstone key. It fails closed: a Redis error hides the record.
func tombstoneHidden(cmd *redis.IntCmd) bool {
	n, err := cmd.Result()
	return err != nil || n > 0
}

type memoryWriteReceipt struct {
	Revision int64 `json:"revision"`
	Changed  bool  `json:"changed"`
}

// memoryWriteUnconfirmed carries the unique revision marker sent with a
// write whose acknowledgement could not be decoded. A script/runtime error
// may also follow a Redis mutation, so only an explicit rejection is final.
type memoryWriteUnconfirmed struct {
	cause         error
	indexRevision string
}

func (e *memoryWriteUnconfirmed) Error() string {
	return "memory write acknowledgement unconfirmed: " + e.cause.Error()
}
func (e *memoryWriteUnconfirmed) Unwrap() error { return e.cause }

// storeMemoryFields atomically checks the revision, retains the previous
// content, and replaces the current record. Every ordinary store/import uses
// this boundary, including clients that predate the lifecycle tools.
func storeMemoryFields(ctx context.Context, rdb *redis.Client, tenant string, sv storedVector, fields map[string]interface{}) error {
	fields["updated_at"] = time.Now().UTC().Format(time.RFC3339Nano)
	fields["change_reason"] = sv.ChangeReason
	fields["agent_id"] = sv.AgentID
	fields["text"] = sv.Text
	fields["record_kind"] = sv.RecordKind
	indexRevision := uuid.NewString()
	fields["index_revision"] = indexRevision
	tags, _ := json.Marshal(sv.Tags)
	fields["tags"] = string(tags)
	expected := int64(-1) // legacy stores retain upsert semantics, with revisions
	if sv.ExpectedRevision != nil {
		expected = *sv.ExpectedRevision
	}
	args := []interface{}{sv.ID, expected, memoryRevisionRetention, sv.ChangeReason, time.Now().UnixMilli(), semanticMember(tenant, sv.ID), sv.protectExisting}
	for k, v := range fields {
		args = append(args, k, v)
	}
	const script = vaultImportCheckLua + `
local function completeOperation(marker, operation)
  redis.call('SADD', KEYS[3], ARGV[1])
  redis.call('ZADD', KEYS[6], ARGV[5], ARGV[6])
  -- Lua runtime errors do not roll back prior calls. Stamp completion last.
  redis.call('HSET', KEYS[1], marker, operation)
end
if redis.call('EXISTS', KEYS[5]) == 1 then return {-2, 0} end
local old = redis.call('HGETALL', KEYS[1])
if #old == 0 then old = redis.call('HGETALL', KEYS[2]) end
local previous = {}
for i = 1, #old, 2 do previous[old[i]] = old[i+1] end
local revision = tonumber(previous.revision or '1')
if #old == 0 then revision = 0 end
local incoming = {}
for i = 8, #ARGV, 2 do incoming[ARGV[i]] = ARGV[i+1] end
local active = redis.call('EXISTS', KEYS[1]) == 1
-- A retry of this exact operation can finish a partially applied write
-- without changing its revision or saving a second history entry.
if active and previous.index_revision == incoming.index_revision then
  completeOperation('completed_index_revision', incoming.index_revision)
  return {revision, 1}
end
-- A writer or an archive sweep may have won the ID while the restore was
-- embedding. A restore never replaces or moves an archived record.
if #old > 0 and ARGV[7] == '1' then
  -- This restore's own write, swept before its reply was resent, is stored.
  if not active and previous.index_revision == incoming.index_revision then return {revision, 1} end
  local outcome = checkImport(KEYS[1], KEYS[2], KEYS[3], ARGV[1], incoming.text)
  if outcome ~= 0 then return {-4, outcome} end
end
if tonumber(ARGV[2]) >= 0 and tonumber(ARGV[2]) ~= revision then return {-1, revision} end
if previous.record_kind == 'checkpoint' and (incoming.record_kind ~= 'checkpoint' or previous.text ~= incoming.text or previous.agent_id ~= incoming.agent_id) then return {-3, revision} end
-- "known" is an input-only marker used by the archive importer to distinguish
-- an explicit timestamp from an ordinary old-client update that carries no
-- creation-time field. Known records store no created_at_state.
local explicitKnown = incoming.created_at_state == 'known'
if explicitKnown then incoming.created_at_state = '' end
-- An old-client /store update has no created_at_state. If the stored record
-- has an explicit unknown time, keep it; dropping the state would leave an
-- empty created_at that a later restore must reject as ambiguous.
if not explicitKnown and #old > 0 and previous.created_at_state == 'unknown' and (incoming.created_at_state or '') == '' then
  incoming.created_at_state = 'unknown'
  incoming.created_at = ''
end
-- An explicit unknown says only that the incoming copy lacks a creation time.
-- It must not erase a known time the stored record (active or vaulted)
-- already holds; keep the stored time as the source fact.
if incoming.created_at_state == 'unknown' and #old > 0 and (previous.created_at or '') ~= '' then
  incoming.created_at_state = ''
  incoming.created_at = previous.created_at
end
local same = #old > 0
-- A missing legacy record_kind and the empty ordinary kind are equivalent.
for _, k in ipairs({'text','agent_id','tags','metadata','namespace','embedding_model','embedding','record_kind','created_at_state'}) do
  if (previous[k] or '') ~= (incoming[k] or '') then same = false end
end
-- An explicit known timestamp from an archive is content, not an ordinary
-- old-client update: a replay must not silently keep a different stored date.
if explicitKnown and (previous.created_at or '') ~= (incoming.created_at or '') then same = false end
-- A restore whose body matches an active record with lost membership repairs
-- it and keeps every stored field. Only an ordinary record that is otherwise
-- identical to an archived checkpoint is rewritten, to take on that kind.
if active and ARGV[7] == '1' then
  local becomesCheckpoint = (previous.record_kind or '') ~= (incoming.record_kind or '')
  for _, k in ipairs({'agent_id','tags','metadata','namespace','created_at','created_at_state'}) do
    if (previous[k] or '') ~= (incoming[k] or '') then becomesCheckpoint = false end
  end
  same = not becomesCheckpoint
end
if same and active then
  -- Repair membership and queue projection without replacing the content or
  -- certifying an earlier write whose completion was unknown.
  completeOperation('completed_replay_revision', incoming.index_revision)
  return {revision, 0}
end
if #old > 0 then
  previous.embedding = nil
  if previous.access_count then incoming.access_count = previous.access_count end
  previous.access_count = nil
  previous.revision = tostring(revision)
  redis.call('LPUSH', KEYS[4], cjson.encode(previous))
  redis.call('LTRIM', KEYS[4], 0, tonumber(ARGV[3]) - 1)
  local bytes = 0
  local versions = redis.call('LRANGE', KEYS[4], 0, -1)
  for i, value in ipairs(versions) do
    bytes = bytes + string.len(value)
    if bytes > 1048576 then
      if i == 1 then redis.call('DEL', KEYS[4]) else redis.call('LTRIM', KEYS[4], 0, i - 2) end
      break
    end
  end
  -- Preserve the original creation time on updates (an explicit unknown over
  -- a known time was resolved above), and never overwrite an explicit known
  -- timestamp supplied by an import.
  if incoming.created_at_state ~= 'unknown' and not explicitKnown then
    if (previous.created_at or '') == '' then
      -- A legacy record written before created_at existed has no creation
      -- time. An update must not date it at the write time; record the
      -- unknown explicitly, as export already treats it.
      incoming.created_at = ''
      incoming.created_at_state = 'unknown'
    else
      incoming.created_at = previous.created_at
    end
  end
end
incoming.revision = tostring(revision + 1)
local data = {}
for k, v in pairs(incoming) do table.insert(data, k); table.insert(data, v) end
redis.call('DEL', KEYS[1])
-- A restore gets here with an archived copy only when both tiers hold the ID
-- and the active rules applied; that copy is not the restore's to remove.
if ARGV[7] ~= '1' then redis.call('DEL', KEYS[2]) end
redis.call('HSET', KEYS[1], unpack(data))
completeOperation('completed_index_revision', incoming.index_revision)
return {revision + 1, 1}`
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", errMemoryWriteNotStarted, err)
	}
	result, err := redis.NewScript(script).Run(ctx, rdb, []string{vecKey(tenant, sv.ID), memoryVaultKey(tenant, sv.ID), vecSetKey(tenant), memoryVersionsKey(tenant, sv.ID), memoryTombstoneKey(tenant, sv.ID), semanticPendingKey}, args...).Int64Slice()
	if err != nil {
		return &memoryWriteUnconfirmed{cause: err, indexRevision: indexRevision}
	}
	if len(result) != 2 {
		return &memoryWriteUnconfirmed{cause: fmt.Errorf("unexpected write receipt length %d", len(result)), indexRevision: indexRevision}
	}
	if result[0] == -2 {
		return errMemoryForgotten
	}
	if result[0] == -1 {
		return errMemoryConflict
	}
	if result[0] == -4 {
		return &vaultImportSkip{conflict: result[1] == 2}
	}
	if result[0] == -3 {
		return errCheckpointImmutable
	}
	if result[0] <= 0 || (result[1] != 0 && result[1] != 1) {
		return &memoryWriteUnconfirmed{cause: errors.New("unexpected write receipt"), indexRevision: indexRevision}
	}
	if sv.Receipt != nil {
		sv.Receipt.Revision, sv.Receipt.Changed = result[0], result[1] == 1
	}
	return nil
}

// Check identity, completion and lifecycle in one Redis snapshot. The
// completion marker certifies that work was enqueued, even if a worker has
// already consumed the outbox entry. A dual-tier record may be mid-rehydrate.
var completedMemoryWrite = redis.NewScript(`
if redis.call('EXISTS', KEYS[4]) == 1 then return 'unconfirmed' end
local live = redis.call('EXISTS', KEYS[1]) == 1
local archived = redis.call('EXISTS', KEYS[2]) == 1
local member = redis.call('SISMEMBER', KEYS[3], ARGV[1]) == 1
local key, status
if live and member and not archived then
  key, status = KEYS[1], 'active'
elseif archived and not live and not member then
  key, status = KEYS[2], 'archived'
else
  return 'unconfirmed'
end
if redis.call('HGET', key, 'index_revision') == ARGV[2] and
   redis.call('HGET', key, 'completed_index_revision') == ARGV[2] then
  return status .. '-write'
end
if redis.call('HGET', key, 'completed_replay_revision') == ARGV[2] then
  return status .. '-replay'
end
return 'unconfirmed'
`)

// displayCreatedAt returns a JSON date-time for API rows. Legacy Redis data may
// store Unix seconds; normalize those without changing an explicit unknown.
func displayCreatedAt(raw string) string {
	if raw == "" {
		return ""
	}
	if t, ok := parseCreatedAt(raw); ok {
		if formatted, ok := formatCreatedAtInstant(t); ok {
			return formatted
		}
	}
	return raw
}

type memoryRecord struct {
	ID             string          `json:"id"`
	Revision       int64           `json:"revision"`
	Status         string          `json:"status"`
	Text           string          `json:"text"`
	AgentID        string          `json:"agent_id,omitempty"`
	Tags           []string        `json:"tags"`
	Metadata       json.RawMessage `json:"metadata"`
	Namespace      string          `json:"namespace"`
	CreatedAt      string          `json:"created_at,omitempty"`
	CreatedAtState string          `json:"created_at_state,omitempty"`
	UpdatedAt      string          `json:"updated_at"`
	ChangeReason   string          `json:"change_reason,omitempty"`
}

func memoryRecordFromFields(id, status string, fields map[string]string) memoryRecord {
	revision, _ := strconv.ParseInt(fields["revision"], 10, 64)
	if revision < 1 {
		revision = 1
	}
	meta := json.RawMessage(fields["metadata"])
	if !json.Valid(meta) {
		meta = json.RawMessage(`{}`)
	}
	var metadata map[string]interface{}
	_ = json.Unmarshal(meta, &metadata)
	created := displayCreatedAt(fields["created_at"])
	updated := fields["updated_at"]
	if updated == "" {
		updated = created
	}
	namespace := fields["namespace"]
	if namespace == "" {
		namespace = "notes"
	}
	return memoryRecord{ID: id, Revision: revision, Status: status, Text: vaultRecordText(fields, metadata), AgentID: fields["agent_id"], Tags: parseTags(fields["tags"]), Metadata: meta, Namespace: namespace, CreatedAt: created, CreatedAtState: fields["created_at_state"], UpdatedAt: updated, ChangeReason: fields["change_reason"]}
}

// One Redis operation prevents a move/delete between active and vault reads.
func readMemoryFields(ctx context.Context, rdb *redis.Client, tenant, id string) (map[string]string, string, error) {
	const script = `
if redis.call('EXISTS', KEYS[3]) == 1 then return {'forgotten'} end
local data = redis.call('HGETALL', KEYS[1])
local status = 'active'
if #data == 0 then data = redis.call('HGETALL', KEYS[2]); status = 'archived' end
if #data == 0 then return {'missing'} end
table.insert(data, 1, status)
return data`
	values, err := redis.NewScript(script).Run(ctx, rdb, []string{vecKey(tenant, id), memoryVaultKey(tenant, id), memoryTombstoneKey(tenant, id)}).StringSlice()
	if err != nil {
		return nil, "", err
	}
	if values[0] == "forgotten" {
		return nil, "", errMemoryForgotten
	}
	if values[0] == "missing" {
		return nil, "", errMemoryNotFound
	}
	fields := map[string]string{}
	for i := 1; i+1 < len(values); i += 2 {
		fields[values[i]] = values[i+1]
	}
	return fields, values[0], nil
}
