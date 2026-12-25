#!/usr/bin/env bash
# Blackbox stack of the Tender Service: the compose dependencies, the real
# Catalog Admin and Org & Membership, WireMock for the other peers, and the server and worker binaries on the host, configured by
# environment only. `make blackbox`, `make blackbox-down` and `make hurl` call
# it; every port comes from a BLACKBOX_* variable the Makefile sets.
#
# Usage: bash scripts/blackbox.sh up|down|status|env
#        bash scripts/blackbox.sh tenant <id>...   creates each tenant in Org & Membership
set -euo pipefail

cd "$(dirname "$0")/.."

PROJECT="${BLACKBOX_PROJECT:-tender-blackbox}"
DIR="${BLACKBOX_DIR:-build/blackbox}"
HTTP_PORT="${BLACKBOX_HTTP_PORT:-28080}"
METRICS_PORT="${BLACKBOX_METRICS_PORT:-29090}"
WORKER_METRICS_PORT="${BLACKBOX_WORKER_METRICS_PORT:-29091}"
POSTGRES_PORT="${BLACKBOX_POSTGRES_PORT:-25442}"
PGBOUNCER_PORT="${BLACKBOX_PGBOUNCER_PORT:-26442}"
VALKEY_PORT="${BLACKBOX_VALKEY_PORT:-26382}"
FLOCI_PORT="${BLACKBOX_FLOCI_PORT:-24568}"
MINIO_PORT="${BLACKBOX_MINIO_PORT:-29002}"
OPENBAO_PORT="${BLACKBOX_OPENBAO_PORT:-28202}"
TSA_PORT="${BLACKBOX_TSA_PORT:-23004}"
AUGMENTER_PORT="${BLACKBOX_AUGMENTER_PORT:-23005}"
PUSHGATEWAY_PORT="${BLACKBOX_PUSHGATEWAY_PORT:-29092}"
WIREMOCK_PORT="${BLACKBOX_WIREMOCK_PORT:-28089}"
ORG_MEMBERSHIP_PORT="${BLACKBOX_ORG_MEMBERSHIP_PORT:-28091}"
CATALOG_PORT="${BLACKBOX_CATALOG_PORT:-28092}"
SCANSTUB_PORT="${BLACKBOX_SCANSTUB_PORT:-23006}"
READY_TRIES="${BLACKBOX_READY_TRIES:-60}"

export BLACKBOX_POSTGRES_PORT="$POSTGRES_PORT" BLACKBOX_PGBOUNCER_PORT="$PGBOUNCER_PORT" BLACKBOX_VALKEY_PORT="$VALKEY_PORT" \
  BLACKBOX_FLOCI_PORT="$FLOCI_PORT" BLACKBOX_MINIO_PORT="$MINIO_PORT" BLACKBOX_OPENBAO_PORT="$OPENBAO_PORT" \
  BLACKBOX_TSA_PORT="$TSA_PORT" BLACKBOX_AUGMENTER_PORT="$AUGMENTER_PORT" BLACKBOX_PUSHGATEWAY_PORT="$PUSHGATEWAY_PORT" BLACKBOX_WIREMOCK_PORT="$WIREMOCK_PORT" \
  BLACKBOX_ORG_MEMBERSHIP_PORT="$ORG_MEMBERSHIP_PORT" BLACKBOX_CATALOG_PORT="$CATALOG_PORT" BLACKBOX_SCANSTUB_PORT="$SCANSTUB_PORT"
export SCANSTUB_BIN="${SCANSTUB_BIN:-$PWD/build/scanstub}"

# The test PKI writes its trust files under the blackbox directory; the TSA and the augmenter read them there. pkisrv
# is the static binary of `make pkisrv`, run as the host user so the files stay removable on Linux.
PKI_DIR_ABS="$(mkdir -p "$DIR/pki" && cd "$DIR/pki" && pwd)"
export PKI_DIR="$PKI_DIR_ABS" PKISRV_BIN="${PKISRV_BIN:-$PWD/build/pkisrv}" PKI_USER="$(id -u):$(id -g)"

compose() { docker compose -p "$PROJECT" -f docker-compose.yml -f docker-compose.blackbox.yml "$@"; }

peer_sql() {
  local database="$1" file="$2"
  shift 2
  compose exec -T iam-postgres psql -q -v ON_ERROR_STOP=1 -U postgres -d "$database" "$@" <"test/peers/$file.sql" >/dev/null
}

wait_peer() {
  for _ in $(seq 1 90); do
    if curl -fsS --max-time 2 "http://localhost:$2/readyz" >/dev/null 2>&1; then return 0; fi
    sleep 1
  done
  echo "$1 did not become ready" >&2
  compose logs --tail 30 "$1" >&2 || true
  exit 1
}

# The two IAM services take no tenant without an identity provider and events, so their rows are
# written to the stack's own throwaway database.
peers_up() {
  compose up -d catalog-admin org-membership
  wait_peer catalog-admin "$CATALOG_PORT"
  wait_peer org-membership "$ORG_MEMBERSHIP_PORT"
  peer_sql catalog_admin departments
}

url() { printf 'http://localhost:%s' "$HTTP_PORT"; }

ready() { curl -fsS --max-time 2 "$(url)/readyz" >/dev/null 2>&1; }

write_env() {
  local secrets="$DIR/secrets" wm="http://localhost:$WIREMOCK_PORT" floci="http://localhost:$FLOCI_PORT"
  local q="$floci/000000000000"
  cat > "$DIR/env" <<EOF
APP_ENV=local
SERVICE_NAME=tender-service
OBSERVABILITY_DOMAIN=tender_management
LOG_LEVEL=info
# Short loop and coalescing windows, so an extraction a test asks for is sent
# within seconds instead of after the five-minute production window.
LOOP_INTERVAL=2s
EXTRACTION_COALESCE_WINDOW=1s
OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4317
OTEL_TRACES_SAMPLER_ARG=0
PROMETHEUS_PUSHGATEWAY_URL=http://localhost:$PUSHGATEWAY_PORT
DATABASE_URL_FILE=$secrets/database_url
LOOP_DATABASE_URL_FILE=$secrets/loop_database_url
SYSTEM_DATABASE_URL_FILE=$secrets/system_database_url
OUTBOX_RELAY_DATABASE_URL_FILE=$secrets/relay_database_url
PURGE_DATABASE_URL_FILE=$secrets/purge_database_url
MIGRATION_DATABASE_URL_FILE=$secrets/migration_database_url
PG_BOUNCER_MODE=true
VALKEY_ADDR=localhost:$VALKEY_PORT
VALKEY_PASSWORD_FILE=$secrets/valkey_password
TENDER_EVENTS_TOPIC_ARN=arn:aws:sns:ap-south-1:000000000000:tender-events
SCHEMA_REGISTRY_NAME=tender-events
QUEUE_URL_WF_WORKFLOW=$q/wf-workflow-tender-q
QUEUE_URL_MEMBERSHIP=$q/membership-tender-q
QUEUE_URL_LLM_DOCUMENT=$q/llm-document-tender-q
QUEUE_URL_LLM_GENERATION=$q/llm-generation-tender-q
QUEUE_URL_ENTITLEMENTS=$q/entitlements-tender-q
QUEUE_URL_SERVICEACCOUNT=$q/serviceaccount-tender-q
QUEUE_URL_DOMAINPROFILE=$q/domainprofile-tender-q
QUEUE_URL_COMPANYRECORDS=$q/companyrecords-tender-q
QUEUE_URL_DOCUMENTSCAN=$q/documentscan-tender-q
AWS_REGION=ap-south-1
AWS_ACCESS_KEY_ID=minioadmin
AWS_SECRET_ACCESS_KEY=minioadmin
AWS_ENDPOINT_URL_S3=http://localhost:$MINIO_PORT
AWS_ENDPOINT_URL_SNS=$floci
AWS_ENDPOINT_URL_SQS=$floci
AWS_ENDPOINT_URL_GLUE=$floci
DOCUMENT_BUCKET=tender-documents
ARTIFACT_BUCKET=tender-artifacts
OBJECT_STORE_SIGNATURE_HOST=localhost
OPENBAO_ADDR=http://localhost:$OPENBAO_PORT
OPENBAO_AUTH_ROLE=tender-service
OPENBAO_TOKEN_FILE=$secrets/openbao_token
TRANSIT_MOUNT=transit
TRANSIT_ERASURE_KEY_TEMPLATE=tender-erasure-{tenant_id}
TRANSIT_DOCUMENT_KEY_TEMPLATE=tender-document-{tenant_id}
TRANSIT_SEALING_KEY_TEMPLATE=tender-sealing-{tenant_id}
TRANSIT_SEALING_CHAIN_PATH_TEMPLATE=secret/data/tender-sealing/{tenant_id}
TSA_URL=http://localhost:$TSA_PORT/api/v1/timestamp
# The timestamp server's own policy OID; the test PKI's trust files stand in for Platform's.
TSA_POLICY_OID=1.3.6.1.4.1.57264.2
TSA_TRUST_BUNDLE_ROOTS_FILE=$PKI_DIR_ABS/root.pem
TSA_TRUST_BUNDLE_INTERMEDIATES_FILE=$PKI_DIR_ABS/tsa-intermediate.pem
SEALING_TRUST_BUNDLE_ROOTS_FILE=$PKI_DIR_ABS/root.pem
SEALING_TRUST_BUNDLE_INTERMEDIATES_FILE=$PKI_DIR_ABS/sealing-intermediate.pem
AUGMENTER_URL=http://localhost:$AUGMENTER_PORT/v1/extend
WORKFLOW_EXECUTION_BASE_URL=$wm/workflow-execution
WORKFLOW_DEFINITION_BASE_URL=$wm/workflow-definition
TENDER_ACL_BASE_URL=$wm/tender-acl
CATALOG_BASE_URL=http://localhost:$CATALOG_PORT
ORG_MEMBERSHIP_BASE_URL=http://localhost:$ORG_MEMBERSHIP_PORT
USER_PROFILE_BASE_URL=$wm/user-profile
TOKEN_SERVICE_BASE_URL=$wm/token-service
ENTITLEMENTS_BASE_URL=$wm/entitlements
LLM_GENERATION_BASE_URL=$wm/llm-generation
INGESTION_BASE_URL=$wm/ingestion
DOMAIN_PROFILE_BASE_URL=$wm/domain-profile
RENDERER_BASE_URL=$wm/renderer
AUDIT_LOG_BASE_URL=$wm/audit-log
COMPANY_RECORDS_BASE_URL=$wm/company-records
TENDER_REPORTING_BASE_URL=$wm/tender-reporting
DOCUMENT_SCAN_BASE_URL=http://localhost:$SCANSTUB_PORT
TENANT_EXPORT_LINK_BASE_URL=https://app.example.test/tenant-export
TENANT_EXPORT_WINDOW=720h
CALLER_GATEWAY=gateway/envoy-gateway
CALLER_DELEGATION=iam/iam-delegation
CALLER_NOTIFICATION_ROUTER=notification/notification-router
CALLER_NOTIFICATION_DISPATCHER=notification/notification-dispatcher
CALLER_OPERATOR=tender-ops/tender-operator
CALLER_COMPANY_RECORDS=tender-app/company-records
CALLER_TENDER_REPORTING=tender-app/tender-reporting
CALLER_MAIL_INTAKE=tender-app/email-ingestion-service
EOF
}

# run_bin <name> <port> <metrics-port>: starts bin/<name> detached with only the env file's variables.
run_bin() {
  local name="$1" port="$2" metrics="$3"
  env -i PATH="$PATH" HOME="$HOME" HTTP_PORT="$port" METRICS_PORT="$metrics" \
    bash -c "set -a; . '$DIR/env'; set +a; exec bin/$name" >"$DIR/$name.log" 2>&1 &
  echo $! > "$DIR/$name.pid"
}

stop_bin() {
  local pidfile="$DIR/$1.pid" pid
  [ -f "$pidfile" ] || return 0
  pid=$(cat "$pidfile")
  if kill -0 "$pid" 2>/dev/null; then
    kill -TERM "$pid"
    for _ in $(seq 1 30); do kill -0 "$pid" 2>/dev/null || break; sleep 1; done
    kill -0 "$pid" 2>/dev/null && kill -KILL "$pid"
  fi
  rm -f "$pidfile"
}

up() {
  mkdir -p "$DIR"
  if ready; then echo "blackbox stack already up at $(url)"; return 0; fi
  [ -x bin/server ] && [ -x bin/worker ] && [ -x bin/migrate ] || { echo "bin/server, bin/worker or bin/migrate is missing: run make build" >&2; exit 1; }
  [ -f "$PKISRV_BIN" ] || { echo "$PKISRV_BIN is missing: run make pkisrv" >&2; exit 1; }
  [ -f "$SCANSTUB_BIN" ] || { echo "$SCANSTUB_BIN is missing: run make scanstub" >&2; exit 1; }
  local services=(postgres pgbouncer valkey floci minio openbao pki tsa augmenter pushgateway wiremock scanstub)
  # Floci has exited during its first start on a fresh volume; one more start settles it.
  compose up -d --wait --wait-timeout 300 "${services[@]}" ||
    { echo "a dependency did not become healthy; starting once more" >&2; compose up -d --wait --wait-timeout 300 "${services[@]}"; }
  peers_up
  compose up --exit-code-from minio-init minio-init >/dev/null 2>&1
  compose up --exit-code-from openbao-init openbao-init >/dev/null 2>&1
  PGBOUNCER_ADDR="localhost:$PGBOUNCER_PORT" POSTGRES_ADDR="localhost:$POSTGRES_PORT" bash scripts/dev-secrets.sh "$DIR/secrets" >/dev/null
  write_env
  env -i PATH="$PATH" HOME="$HOME" bash -c "set -a; . '$DIR/env'; set +a; exec bin/migrate" >"$DIR/migrate.log" 2>&1 ||
    { echo "migration failed; see $DIR/migrate.log" >&2; exit 1; }
  # The platform grants the outbox relay's role on the events library's tables
  # (000001_initial); locally this stands in for it, so the worker publishes.
  compose exec -T postgres psql -q -U postgres -d tender -v ON_ERROR_STOP=1 \
    -c 'GRANT SELECT, INSERT, UPDATE, DELETE ON outbox_events, outbox_dead_letters TO tender_relay' \
    -c 'GRANT USAGE ON SEQUENCE outbox_events_ordering_seq TO tender_relay' >/dev/null
  run_bin server "$HTTP_PORT" "$METRICS_PORT"
  run_bin worker "$WORKER_METRICS_PORT" "$WORKER_METRICS_PORT"
  for _ in $(seq 1 "$READY_TRIES"); do
    if ready; then echo "blackbox stack up at $(url) (logs in $DIR)"; return 0; fi
    kill -0 "$(cat "$DIR/server.pid")" 2>/dev/null || break
    sleep 1
  done
  echo "the server did not become ready; see $DIR/server.log" >&2
  tail -n 20 "$DIR/server.log" >&2 || true
  exit 1
}

down() {
  stop_bin server
  stop_bin worker
  compose down -v --remove-orphans
}

case "${1:-}" in
  up) up ;;
  down) down ;;
  status) if ready; then echo "up at $(url)"; else echo "down"; exit 1; fi ;;
  env) write_env ;;
  tenant) shift; for id in "$@"; do peer_sql org_membership tenant -v tenant="$id"; done ;;
  *) echo "usage: $0 up|down|status|env|tenant <id>..." >&2; exit 2 ;;
esac
