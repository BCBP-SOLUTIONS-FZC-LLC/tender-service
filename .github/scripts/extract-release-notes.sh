#!/usr/bin/env bash
# Writes release-notes.md for a release tag: the CHANGELOG.md section of that version, then the image
# reference and how to verify its signature and SBOM attestation (LLD §17.5 rule 8). A tag with no
# CHANGELOG section fails, because VERSIONING.md requires CHANGELOG.md to list each release.
#
# A section heading is `## [0.2.0]` or `## 0.2.0`, optionally followed by a date.
#
#   RELEASE_TAG     the tag, e.g. v0.2.0 (required)
#   IMAGE_NAME      the image repository, e.g. ghcr.io/bcbp-solutions-fzc-llc/tender-service (required)
#   IMAGE_DIGEST    the pushed image digest, sha256:... (required)
#   CHANGELOG_FILE  default CHANGELOG.md
#   NOTES_FILE      default release-notes.md
set -euo pipefail

: "${RELEASE_TAG:?RELEASE_TAG is required}"
: "${IMAGE_NAME:?IMAGE_NAME is required}"
: "${IMAGE_DIGEST:?IMAGE_DIGEST is required}"
changelog="${CHANGELOG_FILE:-CHANGELOG.md}"
notes="${NOTES_FILE:-release-notes.md}"

version="${RELEASE_TAG#v}"
section=$(awk -v v="$version" '
  /^## / {
    heading = $2
    gsub(/[][]/, "", heading)
    if (found) exit
    if (heading == v) { found = 1; next }
  }
  found { print }
' "$changelog" | sed -e '/./,$!d')

if [ -z "$section" ]; then
  echo "::error file=${changelog}::no section for ${version} in ${changelog}; add one before tagging ${RELEASE_TAG}"
  exit 1
fi

# shellcheck disable=SC2016 # backticks are Markdown, not expansions
{
  printf '%s\n\n' "$section"
  printf -- '---\n\n'
  printf 'Image: `%s@%s`\n\n' "$IMAGE_NAME" "$IMAGE_DIGEST"
  printf 'Verify with `cosign verify` and `cosign verify-attestation --type cyclonedx` (keyless, GitHub OIDC).\n'
} >"$notes"
echo "wrote ${notes} for ${RELEASE_TAG}"
