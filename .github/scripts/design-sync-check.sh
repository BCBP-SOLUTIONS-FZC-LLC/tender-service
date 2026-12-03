#!/usr/bin/env bash
# Compares this repository's copy of the Tender Service design with the design
# repository's LLD folder: the LLD, the API contracts and the alert rules must
# equal it byte for byte; edit both copies in the same change.
#
# Usage: design-sync-check.sh <DESIGN_DIR>
#   DESIGN_DIR is <tender-hld-docs checkout>/LLD/tender_service.
set -euo pipefail

DESIGN_DIR="${1:?usage: design-sync-check.sh <DESIGN_DIR>}"
if [ ! -d "$DESIGN_DIR" ]; then
  echo "design directory not found: $DESIGN_DIR" >&2
  exit 2
fi

failed=0

compare() {
  local local_file="$1" design_file="$2"
  if [ ! -f "$local_file" ]; then
    echo "MISSING here:   $local_file (design has $design_file)"
    failed=1
  elif [ ! -f "$design_file" ]; then
    echo "MISSING design: $design_file (here: $local_file)"
    failed=1
  elif ! cmp -s "$local_file" "$design_file"; then
    echo "DIFFERS:        $local_file <> $design_file"
    failed=1
  fi
}

compare docs/lld/tender_service.md "$DESIGN_DIR/tender_service.md"
compare api/openapi.yaml  "$DESIGN_DIR/tender_openapi.yaml"
compare api/asyncapi.yaml "$DESIGN_DIR/tender_asyncapi.yaml"
compare deploy/helm/tender-service/files/tender_alerts.yaml      "$DESIGN_DIR/tender_alerts.yaml"
compare deploy/helm/tender-service/files/tender_alerts_test.yaml "$DESIGN_DIR/tender_alerts_test.yaml"

if [ "$failed" -ne 0 ]; then
  echo "design sync check failed: the LLD, contracts or alerts differ from $DESIGN_DIR" >&2
  exit 1
fi
echo "design sync check passed: the LLD, contracts and alerts equal $DESIGN_DIR"
