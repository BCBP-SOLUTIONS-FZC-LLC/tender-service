#!/usr/bin/env bash
# Enforces the total coverage threshold (default 95%, LLD §18.13) on the merged coverage profile that
# `make test-ci` writes. `make cover-check-pkg` holds every package to the same threshold; this gate
# reports the total and fails on it. Writes `pct` to GITHUB_OUTPUT when set, before the gate, so the
# value is available to the PR summary even when coverage fails.
#
#   COVERAGE_FILE       profile to read (default coverage.out)
#   COVERAGE_THRESHOLD  percentage (default 95, the Makefile's COVERAGE_THRESHOLD)
set -euo pipefail

profile="${COVERAGE_FILE:-coverage.out}"
threshold="${COVERAGE_THRESHOLD:-95}"

if [ ! -f "$profile" ]; then
  echo "::error file=${profile},title=Coverage gate::${profile} is missing; run 'make test-ci' before the coverage gate"
  exit 1
fi

pct=$(go tool cover -func="$profile" | tail -1 | awk '{print $3}' | tr -d '%')
echo "Total coverage: ${pct}% (threshold ${threshold}%)"

if [ -n "${GITHUB_OUTPUT:-}" ]; then
  echo "pct=${pct}" >>"$GITHUB_OUTPUT"
fi

if awk -v p="$pct" -v t="$threshold" 'BEGIN { exit !(p + 0 < t + 0) }'; then
  echo "::error file=${profile},title=Coverage gate::Total coverage is ${pct}%, below the ${threshold}% threshold. Run 'make cover' to see the uncovered lines."
  exit 1
fi
echo "Coverage gate passed."
