#!/usr/bin/env bash
# Proves that every test a branch adds or changes is stable: each one runs five times, so a test that flakes,
# depends on the order of another or leaks state into the next run fails here before it reaches main.
#
# The changes are those between the merge base with <base> and the working tree, plus untracked test files. The
# base is the branch's upstream, so a push repeats only what changed since the last push, which was repeated
# before it; a branch with no upstream compares with origin/main.
# Within a changed *_test.go file only the Test functions whose lines changed are repeated. A new file repeats
# every Test function in it. A change outside any Test function (a helper, an import) repeats every Test function
# of its file, since a helper serves the tests of its own file. A change to a file with no Test function (shared
# helpers) or to a TestMain repeats the whole package. Unit packages run with the race detector; the Docker tiers under test/
# do not, and make test-stable-full runs them with it before a release.
#
# STABLE_FULL=1 repeats every changed package whole, all of them with the race detector (make test-stable-full).
#
# Environment: STABLE_BASE (default the upstream, else origin/main), STABLE_PLAN (1 prints the plan and runs nothing), STABLE_COUNT (default 5), TEST_POSTGRES_PARALLEL (default 4),
# STABLE_TAGS (default integration,e2e), STABLE_TIMEOUT (default 5400s, per package), STABLE_FULL (default 0).
set -euo pipefail

upstream=$(git rev-parse --abbrev-ref --symbolic-full-name '@{upstream}' 2>/dev/null || true)
base="${STABLE_BASE:-${upstream:-origin/main}}"
count="${STABLE_COUNT:-5}"
parallel="${TEST_POSTGRES_PARALLEL:-4}"
tags="${STABLE_TAGS:-integration,e2e}"
timeout="${STABLE_TIMEOUT:-5400s}"
full="${STABLE_FULL:-0}"

if ! git rev-parse --verify --quiet "$base" >/dev/null; then
  echo "test-stable: $base is not available, so there is nothing to compare with; skipped"
  exit 0
fi
mb=$(git merge-base "$base" HEAD)

changed=$( {
  git diff --name-only --diff-filter=ACMR "$mb" -- '*_test.go'
  git ls-files --others --exclude-standard -- '*_test.go'
} | sort -u)

# tests_in prints the Test functions declared in a file.
tests_in() {
  sed -n 's/^func \(Test[A-Za-z0-9_]*\)(.*/\1/p' "$1"
}

# changed_tests prints the Test functions enclosing the file's changed lines, or "*" when a changed line lies
# outside every Test function.
changed_tests() {
  local file=$1
  git diff -U0 "$mb" -- "$file" |
    sed -n 's/^@@ -[0-9,]* +\([0-9]*\)\(,\([0-9]*\)\)\{0,1\} @@.*/\1 \3/p' |
    while read -r start len; do
      len=${len:-1}
      if [ "$len" -eq 0 ]; then len=1; fi
      awk -v s="$start" -v n="$len" '
        /^func / { name = $0; sub(/^func /, "", name); sub(/\(.*/, "", name); if ($0 ~ /^func \(/) name = "" }
        NR >= s && NR < s + n { if (name ~ /^Test[A-Za-z0-9_]*$/) print name; else print "*" }
      ' "$file"
    done | sort -u
}

# One "package name" line per Test function to repeat; the name "*" repeats the whole package.
plan=$(printf '%s\n' "$changed" | while IFS= read -r file; do
  [ -n "$file" ] && [ -f "$file" ] || continue
  pkg="./$(dirname "$file")"
  if [ "$full" = 1 ]; then
    echo "$pkg *"
  elif git cat-file -e "$mb:$file" 2>/dev/null; then
    names=$(changed_tests "$file")
    if grep -qx '\*' <<<"$names" && [ -n "$(tests_in "$file")" ]; then
      names=$(tests_in "$file")
    fi
    printf '%s\n' "$names" | sed "s|^|$pkg |"
  else
    tests_in "$file" | sed "s|^|$pkg |"
  fi
done | sed 's/ TestMain$/ */' | sort -u)

pkgs=$(printf '%s\n' "$plan" | awk 'NF { print $1 }' | sort -u)
if [ -z "$pkgs" ]; then
  echo "test-stable: no test changed since $base; nothing to repeat"
  exit 0
fi

if [ "${STABLE_PLAN:-0}" = 1 ]; then
  printf '%s\n' "$plan"
  exit 0
fi

status=0
for pkg in $pkgs; do
  set -- -tags="$tags" -count="$count" -timeout "$timeout" -parallel "$parallel"
  case "$pkg" in
    ./test/*) if [ "$full" = 1 ]; then set -- "$@" -race; fi ;;
    *) set -- "$@" -race ;;
  esac
  names=$(printf '%s\n' "$plan" | awk -v p="$pkg" '$1 == p { print $2 }')
  # A here-string, not a pipe: under pipefail, grep -q stopping early on a long list fails the printf with SIGPIPE.
  if ! grep -qx '\*' <<<"$names"; then
    set -- "$@" -run "^($(printf '%s\n' "$names" | paste -sd '|' -))\$"
  fi
  echo "test-stable: $pkg $*"
  go test "$pkg" "$@" || status=1
done
exit "$status"
