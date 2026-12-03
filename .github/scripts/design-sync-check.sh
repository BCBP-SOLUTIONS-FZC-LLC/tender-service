#!/usr/bin/env bash
# Fails when a document kept both in this repository and in the design repository differs. The design
# repository is tender-hld-docs, and the service's folder there is LLD/tender_service. Edit both copies
# in the same change.
#
# Usage: design-sync-check.sh [DESIGN_DIR]
#   DESIGN_DIR (the argument, else the environment variable) is a local checkout of the service's folder,
#   <tender-hld-docs checkout>/LLD/tender_service. Without it each file is fetched with gh from
#   DESIGN_REPO (default BCBP-SOLUTIONS-FZC-LLC/tender-hld-docs) at DESIGN_REF (default main), under
#   DESIGN_PREFIX (default LLD/tender_service), which needs GH_TOKEN with read access.
#
# Each line of .github/scripts/design-sync.manifest is:  <kind> <repo path> <design path>
#   raw  compared byte for byte
#   lld  Markdown, compared after dropping in-repo banner lines and the first H1 title
#   dir  every file of the design directory must equal the same-named file of the repo directory
# A design file that cannot be read, or is not there, fails the check.
set -euo pipefail

root="${DESIGN_SYNC_ROOT:-$(cd "$(dirname "$0")/../.." && pwd)}"
manifest="${DESIGN_SYNC_MANIFEST:-$root/.github/scripts/design-sync.manifest}"
design_dir="${1:-${DESIGN_DIR:-}}"
design_repo="${DESIGN_REPO:-BCBP-SOLUTIONS-FZC-LLC/tender-hld-docs}"
design_ref="${DESIGN_REF:-main}"
design_prefix="${DESIGN_PREFIX:-LLD/tender_service}"

if [[ -n "$design_dir" && ! -d "$design_dir" ]]; then
  echo "✗ design directory $design_dir is not a directory" >&2
  exit 1
fi

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

normalise_lld() {
  awk '/^> .*[Ii]n-repo copy/ { next } NR <= 8 && /^# / && !title { title = 1; next } { print }' | sed '/./,$!d'
}

# fetch_design <design path> <output file>: copies the design file to the output file.
fetch_design() {
  local path="$1" out="$2"
  if [[ -n "$design_dir" ]]; then
    [[ -f "$design_dir/$path" ]] && cp "$design_dir/$path" "$out"
  else
    gh api -H 'Accept: application/vnd.github.raw' "repos/$design_repo/contents/$design_prefix/$path?ref=$design_ref" >"$out"
  fi
}

design_files_in() {
  local path="$1"
  if [[ -n "$design_dir" ]]; then
    [[ -d "$design_dir/$path" ]] && (cd "$design_dir/$path" && find . -maxdepth 1 -type f | sed 's|^\./||' | sort)
  else
    gh api "repos/$design_repo/contents/$design_prefix/$path?ref=$design_ref" --jq '.[] | select(.type == "file") | .name'
  fi
}

status=0

compare() {
  local kind="$1" repo_path="$2" design_path="$3"
  local repo_file="$work/repo" design_file="$work/design"
  if [[ ! -f "$root/$repo_path" ]]; then
    echo "✗ $repo_path: not in this repository" >&2
    status=1
    return
  fi
  if ! fetch_design "$design_path" "$design_file"; then
    echo "✗ $repo_path: cannot read $design_path from the design repository" >&2
    status=1
    return
  fi
  if [[ "$kind" == lld ]]; then
    normalise_lld <"$root/$repo_path" >"$repo_file"
    normalise_lld <"$design_file" >"$design_file.norm"
    mv "$design_file.norm" "$design_file"
  else
    cp "$root/$repo_path" "$repo_file"
  fi
  if cmp -s "$repo_file" "$design_file"; then
    echo "✓ $repo_path matches $design_path"
  else
    diff -u --label "repo:$repo_path" --label "design:$design_path" "$repo_file" "$design_file" >&2 || true
    echo "✗ $repo_path differs from $design_path; copy the newer one over the older, in both repositories' history" >&2
    status=1
  fi
}

compare_dir() {
  local repo_dir="$1" design_path="$2" names name
  if ! names="$(design_files_in "$design_path")"; then
    echo "✗ $repo_dir: cannot list $design_path in the design repository" >&2
    status=1
    return
  fi
  while IFS= read -r name; do
    [[ -z "$name" ]] && continue
    compare raw "$repo_dir/$name" "$design_path/$name"
  done <<<"$names"
}

while read -r kind repo_path design_path extra; do
  [[ -z "${kind:-}" || "$kind" == \#* ]] && continue
  if [[ -z "${repo_path:-}" || -z "${design_path:-}" || -n "${extra:-}" ]]; then
    echo "✗ manifest line needs <kind> <repo path> <design path>: $kind ${repo_path:-} ${design_path:-} ${extra:-}" >&2
    status=1
    continue
  fi
  case "$kind" in
    lld | raw) compare "$kind" "$repo_path" "$design_path" ;;
    dir) compare_dir "$repo_path" "$design_path" ;;
    *)
      echo "✗ unknown kind '$kind' in the manifest" >&2
      status=1
      ;;
  esac
done <"$manifest"

if [[ "$status" -ne 0 ]]; then
  echo "design sync check failed: a document differs from the design repository" >&2
else
  echo "design sync check passed"
fi
exit "$status"
