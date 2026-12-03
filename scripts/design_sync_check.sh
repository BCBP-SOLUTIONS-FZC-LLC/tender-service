#!/usr/bin/env bash
# Compares this repository's copy of the Tender Service design with the design
# repository's LLD folder. docs/lld and the api contract files must equal it
# byte for byte; edit both copies in the same change.
#
# Usage: design_sync_check.sh <DESIGN_DIR>
#   DESIGN_DIR is <tender-hld-docs checkout>/LLD/tender_service.
set -euo pipefail

DESIGN_DIR="${1:?usage: design_sync_check.sh <DESIGN_DIR>}"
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

for f in tender_service.md tender_service_decisions.md tender_deployment_notes.md \
         tender_alerts.yaml tender_alerts_test.yaml; do
  compare "docs/lld/$f" "$DESIGN_DIR/$f"
done

compare api/openapi.yaml  "$DESIGN_DIR/tender_openapi.yaml"
compare api/asyncapi.yaml "$DESIGN_DIR/tender_asyncapi.yaml"

# Schema reference: the same set of DBML files on both sides.
shopt -s nullglob
for f in docs/lld/db/*.dbml; do
  compare "$f" "$DESIGN_DIR/db/$(basename "$f")"
done
for f in "$DESIGN_DIR"/db/*.dbml; do
  [ -f "docs/lld/db/$(basename "$f")" ] || compare "docs/lld/db/$(basename "$f")" "$f"
done

if [ "$failed" -ne 0 ]; then
  echo "design sync check failed: docs/lld and api differ from $DESIGN_DIR" >&2
  exit 1
fi
echo "design sync check passed: docs/lld and api equal $DESIGN_DIR"
