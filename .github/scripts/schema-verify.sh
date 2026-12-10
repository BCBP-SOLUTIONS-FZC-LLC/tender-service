#!/usr/bin/env bash
# Verifies that every event schema the Tender Service produces is registered,
# with exactly this definition and status AVAILABLE, in the Glue schema
# registry (LLD §6.1, §17.1.4). The publisher's Glue encoder resolves each
# schema version by its definition, so an unregistered definition fails the
# pod at start; run this before an image is promoted (`make schema-verify`).
#
# Needs the aws CLI with credentials for the target account.
#   SCHEMA_REGISTRY_NAME  registry name (default tender-events)
#   AWS_REGION            region of the registry (required)
set -euo pipefail

REGISTRY="${SCHEMA_REGISTRY_NAME:-tender-events}"
: "${AWS_REGION:?AWS_REGION is not set - add it to .env or the environment}"
command -v aws >/dev/null || { echo "aws CLI not found" >&2; exit 2; }

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
bash .github/scripts/stage-produced-event-schemas.sh "$work" >/dev/null

failed=""
count=0
for file in "$work"/*.json; do
  name=$(basename "$file" .json)
  count=$((count + 1))
  def=$(python3 -c 'import json,sys; sys.stdout.write(json.dumps(json.load(open(sys.argv[1])), separators=(",", ":")))' "$file")
  status=$(aws glue get-schema-by-definition \
      --schema-id "RegistryName=$REGISTRY,SchemaName=$name" \
      --schema-definition "$def" \
      --region "$AWS_REGION" --query Status --output text 2>/dev/null || true)
  if [ "$status" != "AVAILABLE" ]; then
    failed="$failed $name(${status:-not-registered})"
  fi
done

if [ -n "$failed" ]; then
  echo "schema verify failed in $REGISTRY:$failed" >&2
  exit 1
fi
echo "schema verify passed: $count produced schema(s) registered in $REGISTRY"
