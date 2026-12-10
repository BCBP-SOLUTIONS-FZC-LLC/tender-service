#!/usr/bin/env bash
# Creates the GitHub Release for a tag, with the notes from extract-release-notes.sh and the CycloneDX
# SBOM of the image attached. A tag with a pre-release suffix (v0.2.0-rc.1) is marked as a pre-release.
#
#   RELEASE_TAG  the tag (required)
#   GH_TOKEN     token with contents: write (required unless DRY_RUN=1)
#   NOTES_FILE   default release-notes.md
#   SBOM_FILE    default sbom.cyclonedx.json
#   DRY_RUN=1    print the gh command instead of running it
set -euo pipefail

: "${RELEASE_TAG:?RELEASE_TAG is required}"
notes="${NOTES_FILE:-release-notes.md}"
sbom="${SBOM_FILE:-sbom.cyclonedx.json}"

for f in "$notes" "$sbom"; do
  if [ ! -s "$f" ]; then
    echo "::error::release asset missing or empty: ${f}"
    exit 1
  fi
done

args=(release create "$RELEASE_TAG" "$sbom" --title "$RELEASE_TAG" --notes-file "$notes" --verify-tag)
case "$RELEASE_TAG" in
  *-*) args+=(--prerelease) ;;
esac

if [ "${DRY_RUN:-}" = "1" ]; then
  echo "gh ${args[*]}"
  exit 0
fi

: "${GH_TOKEN:?GH_TOKEN is required}"
gh "${args[@]}"
