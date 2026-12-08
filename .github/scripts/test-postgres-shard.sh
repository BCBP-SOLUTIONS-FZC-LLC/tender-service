#!/usr/bin/env bash
# Runs one shard of the database tier (test/postgres) with coverage, so the tier runs as
# several processes at once, each with its own PostgreSQL container. The Test functions are sorted by name and dealt
# round-robin, so a shard always holds the same tests and a failure can be re-run locally with the same arguments.
#
#   test-postgres-shard.sh <index> <count> <coverprofile>   run shard <index> of <count> (1-based)
#   test-postgres-shard.sh --list <index> <count>           print the shard's test names, one per line
#
# Environment: GO (default go), RACE (-race to add the race detector), COVERPKG (the -coverpkg list),
# SHARD_TIMEOUT (default 900s).
set -euo pipefail

list_shard() {
  grep -hoE '^func Test[A-Za-z0-9_]+\(t \*testing\.T\)' test/postgres/*_test.go |
    sed -E 's/^func (Test[A-Za-z0-9_]+).*/\1/' |
    LC_ALL=C sort -u |
    awk -v i="$1" -v n="$2" '(NR - 1) % n == i - 1'
}

if [ "${1:-}" = "--list" ]; then
  list_shard "$2" "$3"
  exit 0
fi

index="$1" count="$2" profile="$3"
tests=$(list_shard "$index" "$count")
if [ -z "$tests" ]; then
  echo "postgres shard ${index}/${count}: no tests"
  exit 0
fi
echo "postgres shard ${index}/${count}: $(wc -l <<<"$tests" | tr -d ' ') tests; list them with: $0 --list ${index} ${count}"
pattern="^($(paste -sd'|' - <<<"$tests"))\$"

"${GO:-go}" test ./test/postgres -tags=integration ${RACE:+"$RACE"} -count=1 -timeout "${SHARD_TIMEOUT:-900s}" -run "$pattern" \
  ${COVERPKG:+-coverpkg="$COVERPKG"} -coverprofile="$profile" 2>&1 | sed -u "s/^/[postgres ${index}\/${count}] /"
exit "${PIPESTATUS[0]}"
