#!/usr/bin/env bash
# Copies the schema files of the events the Tender Service PRODUCES into DEST,
# renamed to their PascalCase Glue name.
#
# schema-gov extract writes snake_case files under SCHEMA_DIR, and that
# directory may also hold consumed (other-service-owned) schemas kept for
# schema-gov's coverage check. schema-gov diff, register and the registry
# lookups need the Glue name, which is the message name, and only the produced
# subset. Produced events are the messages of the `tender/events` channel of
# api/asyncapi.yaml, so no hand-kept list is needed.
#
# Usage: stage-produced-event-schemas.sh DEST
#   SCHEMA_DIR  default internal/adapter/outbound/eventbus/schemas
#   ASYNCAPI    default api/asyncapi.yaml
set -euo pipefail

DEST="${1:?destination directory required}"
SCHEMA_DIR="${SCHEMA_DIR:-internal/adapter/outbound/eventbus/schemas}"
ASYNCAPI="${ASYNCAPI:-api/asyncapi.yaml}"

[ -d "$SCHEMA_DIR" ] || { echo "schema directory not found: $SCHEMA_DIR" >&2; exit 2; }

# "<GlueName> <snake_case stem>" per produced message.
produced=$(python3 - "$ASYNCAPI" <<'PY'
import re, sys
in_channels = in_events = in_messages = False
names = []
for line in open(sys.argv[1], encoding="utf-8").read().splitlines():
    if re.match(r"^\S", line):
        in_channels = line.startswith("channels:")
        in_events = in_messages = False
        continue
    if not in_channels:
        continue
    if re.match(r"^  \S", line):
        in_events = line.strip() == "tender/events:"
        in_messages = False
        continue
    if not in_events:
        continue
    if re.match(r"^    \S", line):
        in_messages = line.strip() == "messages:"
        continue
    m = re.match(r"^      ([A-Za-z0-9]+):\s*$", line)
    if in_messages and m:
        names.append(m.group(1))
for n in names:
    stem = re.sub(r"([a-z0-9])([A-Z])", r"\1_\2", n)
    stem = re.sub(r"([A-Z]+)([A-Z][a-z])", r"\1_\2", stem).lower()
    print(n, stem)
PY
)

if [ -z "$produced" ]; then
  echo "no produced messages found in the tender/events channel of $ASYNCAPI" >&2
  exit 1
fi

mkdir -p "$DEST"
copied=0
missing=""
while read -r name stem; do
  if [ -f "$SCHEMA_DIR/$stem.json" ]; then
    cp "$SCHEMA_DIR/$stem.json" "$DEST/$name.json"
    copied=$((copied + 1))
  else
    missing="$missing $stem.json"
  fi
done <<<"$produced"

if [ -n "$missing" ]; then
  echo "produced messages without a schema file in $SCHEMA_DIR:$missing" >&2
  exit 1
fi
echo "staged $copied produced schema(s) into $DEST"
