#!/usr/bin/env bash
# Runs Schemathesis (schemathesis.toml) over api/openapi.yaml against the
# blackbox stack (make blackbox).
#
# 1. A fresh tenant per run, with its transit keys in OpenBao, so the run reads
#    and writes only its own rows.
# 2. The operations are the routes the running server registered (its start-up
#    log lists them, filtered to the deployed phase); the spec's operations of a
#    later phase than the deployed one are not served and are left out.
# 3. One worker and a fixed seed (schemathesis.toml); the JUnit report goes to
#    build/schemathesis/junit.xml.
set -euo pipefail

cd "$(dirname "$0")/../.."

VERSION="${SCHEMATHESIS_VERSION:-4.33.2}"
OUT="${SCHEMATHESIS_REPORT_DIR:-build/schemathesis}"
LOG="${BLACKBOX_DIR:-build/blackbox}/server.log"
OPENBAO="http://localhost:${BLACKBOX_OPENBAO_PORT:-28202}"
BD_DEPARTMENT=0198c0a2-0000-7000-8000-0000000000b1

uuid() { uuidgen | tr '[:upper:]' '[:lower:]'; }

[ -f "$LOG" ] || { echo "$LOG is missing: start the stack with make blackbox" >&2; exit 1; }
mkdir -p "$OUT"

export BLACKBOX_URL="${BLACKBOX_URL:-http://localhost:28080}"
ST_TENANT=$(uuid)
ST_USER=$(uuid)
ST_DEPARTMENTS="$BD_DEPARTMENT:approver"
export ST_TENANT ST_USER ST_DEPARTMENTS
bash scripts/blackbox.sh tenant "$ST_TENANT"

key() {
  curl -fsS --max-time 10 -X POST -H "X-Vault-Token: dev-root-token" -d "$2" "$OPENBAO/v1/transit/keys/$1" >/dev/null
}
key "tender-erasure-$ST_TENANT" '{"type": "aes256-gcm96", "derived": true}'
key "tender-document-$ST_TENANT" '{"type": "aes256-gcm96", "derived": true}'
key "tender-sealing-$ST_TENANT" '{"type": "ecdsa-p256"}'

includes=()
while IFS= read -r op; do
  includes+=(--include-name "$op")
done < <(sed -nE 's/^\[GIN-debug\] (GET|POST|PUT|PATCH|DELETE) +(\/api\/[^ ]+) +-->.*/\1 \2/p' "$LOG" |
  sed -E 's/\\:/:/g; s/\/:([a-z_]+)/\/{\1}/g' | sort -u)
[ "${#includes[@]}" -gt 0 ] || { echo "no routes in $LOG" >&2; exit 1; }

echo "tenant $ST_TENANT, $(( ${#includes[@]} / 2 )) operations"
exec uvx "schemathesis==$VERSION" --config-file schemathesis.toml run api/openapi.yaml "${includes[@]}" \
  --report junit --report-junit-path "$OUT/junit.xml" "$@"
