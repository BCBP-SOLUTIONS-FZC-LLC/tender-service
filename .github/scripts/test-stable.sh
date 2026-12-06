#!/usr/bin/env bash
# Proves that every test file a branch adds or changes is stable: the packages holding a *_test.go file that
# differs from the base run five times with the race detector. A test that flakes, depends on the order of
# another or leaks state into the next run fails here before it reaches main.
#
# The changed files are those of "git diff <base>...HEAD" (the commits of the branch) , of the working tree
# against HEAD, and the untracked test files (what is not yet committed). Every package runs with the integration tags, so test/postgres and
# test/integration are included. Nothing changed, or no <base> to compare with, is a no-op.
#
# Environment: STABLE_BASE (default origin/main), STABLE_COUNT (default 5), TEST_POSTGRES_PARALLEL (default 4),
# STABLE_TAGS (default integration,e2e), STABLE_TIMEOUT (default 5400s, for all repeats of one package).
set -euo pipefail

base="${STABLE_BASE:-origin/main}"
count="${STABLE_COUNT:-5}"
parallel="${TEST_POSTGRES_PARALLEL:-4}"
tags="${STABLE_TAGS:-integration,e2e}"
timeout="${STABLE_TIMEOUT:-5400s}"

if ! git rev-parse --verify --quiet "$base" >/dev/null; then
  echo "test-stable: $base is not available, so there is nothing to compare with; skipped"
  exit 0
fi

changed=$( {
  git diff --name-only --diff-filter=ACMR "$base"...HEAD -- '*_test.go'
  git diff --name-only --diff-filter=ACMR HEAD -- '*_test.go'
  git ls-files --others --exclude-standard -- '*_test.go'
} | sort -u)
if [ -z "$changed" ]; then
  echo "test-stable: no test file changed since $base; nothing to repeat"
  exit 0
fi

pkgs=$(printf '%s\n' "$changed" | while IFS= read -r file; do
  if [ -f "$file" ]; then
    echo "./$(dirname "$file")"
  fi
done | sort -u)
if [ -z "$pkgs" ]; then
  echo "test-stable: every changed test file is deleted in the working tree; nothing to repeat"
  exit 0
fi

echo "test-stable: packages with a changed test file, -count=$count -race"
printf '%s\n' "$pkgs" | sed 's/^/  /'
# shellcheck disable=SC2086 # the package list is newline-separated paths without spaces
go test $pkgs -tags="$tags" -race -count="$count" -timeout "$timeout" -parallel "$parallel"
