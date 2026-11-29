#!/usr/bin/env bash
# Run against a disposable Compose stack with a fresh synthetic tenant only.
set -euo pipefail

: "${BASE:?}" "${TENANT:?}" "${KEY:?}" "${ADMIN_USER:?}" "${ADMIN_PASS:?}"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
doc=vault-smoke-roundtrip
body='Vault round trip fixture: the sample greenhouse opens at six.'
headers=(-H "X-HeurChain-API-Key: $KEY" -H "X-HeurChain-Tenant: $TENANT")
json=(-H 'Content-Type: application/json')
archive="$work/vault.zip"

curl -fsS "${headers[@]}" "${json[@]}" "$BASE/store" \
  -d "{\"id\":\"$doc\",\"text\":\"$body\",\"tags\":[\"fact\"]}" > "$work/store.json"
curl -fsS "${headers[@]}" "$BASE/vault/export?tenant_id=$TENANT" -o "$archive"
python3 - "$archive" "$TENANT" "$doc" "$body" <<'PY'
import hashlib
import json
import sys
import zipfile

archive, tenant, doc, body = sys.argv[1:]
with zipfile.ZipFile(archive) as vault:
    assert vault.testzip() is None
    manifest = json.loads(vault.read('manifest.json'))
    record, = [r for r in manifest['records'] if r['id'] == doc]
    assert manifest['tenant'] == tenant and manifest['format_version'] == 2
    assert manifest['count'] == len(manifest['records'])
    assert record['status'] == 'active'
    markdown = vault.read(record['file'])
    assert body.encode() in markdown
    assert hashlib.sha256(markdown).hexdigest() == record['file_sha256']
    assert hashlib.sha256(body.encode()).hexdigest() == record['text_sha256']
PY

# Simulate a missing active record in the test Redis volume. Leave the rest of
# the archive present so the restore also checks duplicate accounting.
test "$("$@" exec -T redis redis-cli DEL "tenant:$TENANT:vec:$doc")" = 1
test "$("$@" exec -T redis redis-cli SREM "tenant:$TENANT:vecs" "$doc")" = 1
test "$(curl -sS -o /dev/null -w '%{http_code}' "${headers[@]}" "${json[@]}" \
  "$BASE/memory/get" -d "{\"id\":\"$doc\"}")" = 404

curl -fsS --user "$ADMIN_USER:$ADMIN_PASS" -H 'Content-Type: application/zip' \
  "$BASE/admin/vault/import?tenant_id=$TENANT" --data-binary "@$archive" > "$work/restore.json"
curl -fsS "${headers[@]}" "${json[@]}" "$BASE/memory/get" -d "{\"id\":\"$doc\"}" > "$work/restored.json"
python3 - "$work" "$doc" "$body" <<'PY'
import json
from pathlib import Path
import sys

work, doc, body = sys.argv[1:]
root = Path(work)
receipt = json.loads((root / 'restore.json').read_text())
assert receipt['imported'] == 1 and receipt['skipped'] >= 1 and receipt['failed'] == 0, receipt
restored = json.loads((root / 'restored.json').read_text())['memory']
assert restored['id'] == doc and restored['text'] == body, restored
print('Vault ZIP, manifest hashes, restore receipt and restored body verified.')
PY
