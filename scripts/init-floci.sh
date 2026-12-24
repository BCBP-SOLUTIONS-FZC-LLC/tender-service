#!/usr/bin/env bash
# Floci ready-hook: provisions the Tender Service's local messaging topology
# (LLD §6.3, §17.7, §18.14) and its Glue schema registry. Runs on container
# start through the volume mount to /etc/floci/init/ready.d/. In real
# environments infrastructure code provisions all of this (deployment notes,
# Provisioning); the service never creates any of it.
#
# Creates:
#   SNS topic        tender-events (tender.events in the LLD; SNS names allow no dots)
#   Fan-out queues   tender-audit-q, tender-notification-q, tender-llm-ingestion-q,
#                    tender-gateway-q on tender-events, so a local run can see
#                    what the service published
#   Inbound queues   the eight queues of §6.3.1 (seven of phase 1, one of phase 2) (QUEUE_URL_*), each
#                    with <queue>-dlq and a redrive count of five, subscribed
#                    to a local stand-in of its source topic
#   Glue registry    tender-events, with every schema file found under
#                    internal/adapter/outbound/eventbus/schemas (the repository
#                    is mounted read-only at /workspace)
#   Sentinel queue   floci-init-done, created last; the compose healthcheck waits for it
set -euo pipefail

AWS_REGION=ap-south-1
AWS_ACCOUNT=000000000000
MAX_RECEIVES=5
DLQ_RETENTION_SECONDS=345600   # 4 days (§17.1.3 rule 12)
REGISTRY=tender-events
SCHEMAS_DIR=/workspace/internal/adapter/outbound/eventbus/schemas

# The compat image's AWS CLI defaults to us-east-1; Floci isolates regions.
export AWS_DEFAULT_REGION="$AWS_REGION"
export AWS_REGION="$AWS_REGION"

topic_arn() { printf 'arn:aws:sns:%s:%s:%s' "$AWS_REGION" "$AWS_ACCOUNT" "$1"; }
queue_arn() { printf 'arn:aws:sqs:%s:%s:%s' "$AWS_REGION" "$AWS_ACCOUNT" "$1"; }

# create_queue_with_dlq <queue>: <queue>-dlq (4-day retention), then <queue>
# with a redrive policy to it after five receives.
create_queue_with_dlq() {
  local queue="$1" dlq="${1}-dlq" attrs
  aws sqs create-queue --queue-name "$dlq" \
    --attributes "MessageRetentionPeriod=${DLQ_RETENTION_SECONDS}" >/dev/null
  attrs=$(mktemp)
  cat > "$attrs" <<EOF
{
  "RedrivePolicy": "{\"deadLetterTargetArn\":\"$(queue_arn "$dlq")\",\"maxReceiveCount\":\"${MAX_RECEIVES}\"}"
}
EOF
  aws sqs create-queue --queue-name "$queue" --attributes "file://$attrs" >/dev/null
  rm -f "$attrs"
}

# subscribe_queue <topic> <queue>: raw delivery, no filter policy (the
# filter policies of the real subscriptions are infrastructure's).
subscribe_queue() {
  aws sns subscribe \
    --topic-arn "$(topic_arn "$1")" \
    --protocol sqs \
    --notification-endpoint "$(queue_arn "$2")" \
    --attributes RawMessageDelivery=true >/dev/null
}

# snake_case file stem -> PascalCase Glue schema name.
pascal() { printf '%s' "$1" | awk -F_ '{ for (i = 1; i <= NF; i++) printf "%s%s", toupper(substr($i,1,1)), substr($i,2) }'; }

# ── Published topic and its subscriber queues ───────────────────────────
aws sns create-topic --name tender-events >/dev/null
for q in tender-audit-q tender-notification-q tender-llm-ingestion-q tender-gateway-q; do
  create_queue_with_dlq "$q"
  subscribe_queue tender-events "$q"
done

# ── Inbound queues (§6.3.1) and local stand-ins of their source topics ──
#    queue                      source topic (stand-in)
inbound=(
  "wf-workflow-tender-q        wf-workflow-events"
  "membership-tender-q         iam-membership-events"
  "llm-document-tender-q       llm-document-events"
  "llm-generation-tender-q     llm-generation-events"
  "entitlements-tender-q       entitlement-events"
  "serviceaccount-tender-q     iam-serviceaccount-events"
  "domainprofile-tender-q      domainprofile-events"
  "companyrecords-tender-q     companyrecords-events"
  "documentscan-tender-q       documentscan-events"
)
for pair in "${inbound[@]}"; do
  read -r queue topic <<<"$pair"
  aws sns create-topic --name "$topic" >/dev/null
  create_queue_with_dlq "$queue"
  subscribe_queue "$topic" "$queue"
done

# ── Glue schema registry ────────────────────────────────────────────────
aws glue create-registry --registry-name "$REGISTRY" >/dev/null
schema_count=0
if [ -d "$SCHEMAS_DIR" ]; then
  for file in "$SCHEMAS_DIR"/*.json; do
    [ -f "$file" ] || continue
    name=$(pascal "$(basename "$file" .json)")
    aws glue create-schema \
      --registry-id "RegistryName=${REGISTRY}" \
      --schema-name "$name" \
      --data-format JSON \
      --compatibility BACKWARD \
      --schema-definition "file://${file}" >/dev/null
    schema_count=$((schema_count + 1))
  done
else
  echo "no schema directory at $SCHEMAS_DIR yet: registry $REGISTRY left empty"
fi

# ── Sentinel ────────────────────────────────────────────────────────────
aws sqs create-queue --queue-name floci-init-done >/dev/null

echo "Floci init complete."
echo "  SNS topics:        $(aws sns list-topics --query 'length(Topics)' --output text) (expected 10)"
echo "  SQS queues:        $(aws sqs list-queues --query 'length(QueueUrls)' --output text) (expected 27: 13 pairs and the sentinel)"
echo "  SNS subscriptions: $(aws sns list-subscriptions --query 'length(Subscriptions)' --output text) (expected 13)"
echo "  Glue schemas:      ${schema_count} in ${REGISTRY}"
