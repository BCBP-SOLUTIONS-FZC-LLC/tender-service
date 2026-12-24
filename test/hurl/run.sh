#!/usr/bin/env bash
# Runs the Hurl suite against the blackbox stack (make blackbox).
#
# 1. Writes build/hurl/vars.env: the stack's URLs, a fresh tenant per run (the
#    setup step creates its transit keys, so no run reads another run's rows),
#    fresh users, and the fixed ids the WireMock stubs of test/stubs answer for.
#    A request signs in at the moment it is sent (x-auth-time: {{newDate}}),
#    so a run longer than the 900 second fresh-authentication limit stays
#    fresh; only the stale and future sign-in times are fixed per run.
# 2. Runs setup/*.hurl one by one and appends every capture to vars.env, as
#    Hurl shares captures only within one file.
# 3. Runs every other folder in test mode, in parallel; each file owns its
#    Tenders and keys. One JUnit report covers both steps.
set -euo pipefail

cd "$(dirname "$0")/../.."

OUT="${HURL_REPORT_DIR:-build/hurl}"
JOBS="${HURL_JOBS:-4}"
VARS="$OUT/vars.env"
JUNIT="$OUT/junit.xml"

uuid() { uuidgen | tr '[:upper:]' '[:lower:]'; }

mkdir -p "$OUT"
rm -f "$JUNIT" "$VARS"

now=$(date -u +%Y-%m-%dT%H:%M:%SZ)
stale=$(date -u -v-1d +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -d '1 day ago' +%Y-%m-%dT%H:%M:%SZ)
future=$(date -u -v+1H +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -d '1 hour' +%Y-%m-%dT%H:%M:%SZ)

cat > "$VARS" <<EOF
base_url=${BLACKBOX_URL:-http://localhost:28080}
openbao_url=http://localhost:${BLACKBOX_OPENBAO_PORT:-28202}
openbao_token=dev-root-token
minio_url=http://localhost:${BLACKBOX_MINIO_PORT:-29002}
floci_url=http://localhost:${BLACKBOX_FLOCI_PORT:-24568}
wiremock_url=http://localhost:${BLACKBOX_WIREMOCK_PORT:-28089}
tenant=$(uuid)
other_tenant=$(uuid)
steps_tenant=$(uuid)
settings_tenant=$(uuid)
admin_user=$(uuid)
bd_user=$(uuid)
eng_preparator=$(uuid)
eng_reviewer=$(uuid)
eng_approver=$(uuid)
fin_preparator=$(uuid)
contracts_approver=$(uuid)
plain_user=$(uuid)
scoped_grantee=$(uuid)
event_time=$now
stale_auth_time=$stale
future_auth_time=$future
dept_bd=0198c0a2-0000-7000-8000-0000000000b1
dept_procurement=0198c0a2-0000-7000-8000-0000000000b2
dept_contracts=0198c0a2-0000-7000-8000-0000000000b3
dept_eng=0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7a10
dept_fin=0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7a11
dept_inactive=0198c0a2-0000-7000-8000-0000000000d9
wf_published=0198c0a2-0000-7000-8000-00000000f001
wf_draft=0198c0a2-0000-7000-8000-00000000f002
wf_steps=0198c0a2-0000-7000-8000-00000000f003
grant_view_user=00000000-0000-4000-8000-00000000a001
grant_edit_user=00000000-0000-4000-8000-00000000a002
grant_approve_user=00000000-0000-4000-8000-00000000a003
grantee_inactive=00000000-0000-4000-8000-00000000a0e1
step_holder=00000000-0000-4000-8000-00000000c001
dept_member=00000000-0000-4000-8000-00000000d001
xfcc_delegation=By=spiffe://tender/tender-service;URI=spiffe://iam/iam-delegation
xfcc_operator=By=spiffe://tender/tender-service;URI=spiffe://tender-ops/tender-operator
xfcc_gateway=By=spiffe://tender/tender-service;URI=spiffe://gateway/envoy-gateway
xfcc_notification_router=By=spiffe://tender/tender-service;URI=spiffe://notification/notification-router
xfcc_notification_dispatcher=By=spiffe://tender/tender-service;URI=spiffe://notification/notification-dispatcher
xfcc_mail_intake=By=spiffe://tender/tender-service;URI=spiffe://tender-app/email-ingestion-service
EOF

# shellcheck disable=SC2046
bash scripts/blackbox.sh tenant $(sed -nE 's/^([a-z]+_)?tenant=//p' "$VARS")

status=0
for f in test/hurl/setup/*.hurl; do
  if ! hurl --json --variables-file "$VARS" --report-junit "$JUNIT" "$f" > "$OUT/setup.json"; then
    echo "setup failed in $f" >&2
    jq -r '.entries[] | select(any(.asserts[]; .success == false)) | .calls[-1].request.url' "$OUT/setup.json" >&2 || true
    exit 1
  fi
  jq -r '.entries[].captures[]? | "\(.name)=\(.value)"' "$OUT/setup.json" >> "$VARS"
done

hurl --test --jobs "$JOBS" --variables-file "$VARS" --report-junit "$JUNIT" \
  --glob 'test/hurl/lifecycle/*.hurl' --glob 'test/hurl/documents/*.hurl' --glob 'test/hurl/authoring/*.hurl' \
  --glob 'test/hurl/sealing/*.hurl' --glob 'test/hurl/commercial/*.hurl' --glob 'test/hurl/internal/*.hurl' \
  --glob 'test/hurl/auth/*.hurl' --glob 'test/hurl/phase2/*.hurl' --glob 'test/hurl/phase3/*.hurl' || status=$?

echo "JUnit report: $JUNIT"
exit "$status"
