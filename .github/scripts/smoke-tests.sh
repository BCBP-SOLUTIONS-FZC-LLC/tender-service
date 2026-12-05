#!/usr/bin/env bash
# Image size and startup gate smoke tests for the CI-built image. ci.yml runs
# it once per binary (server, worker, reconciler, migrate; all four ship in the
# same image) with IMAGE_TAG and BINARY set, and ENTRYPOINT set for every
# binary except the server, which is the image's default command.
set -euo pipefail

: "${IMAGE_TAG:?IMAGE_TAG is required}"
: "${BINARY:?BINARY is required}"
ENTRYPOINT_ARGS=()
if [ -n "${ENTRYPOINT:-}" ]; then
  ENTRYPOINT_ARGS=(--entrypoint "${ENTRYPOINT}")
fi

echo "::group::Image size check (${BINARY}, linux/amd64)"
# Generous on purpose: it catches an accidental COPY of build output or test
# assets, not normal variance. The four stripped binaries are about 200 MB.
MAX_MB=300
size=$(docker image inspect "${IMAGE_TAG}" --format='{{.Size}}')
mb=$((size / 1024 / 1024))
echo "Image size: ${mb} MB (limit: ${MAX_MB} MB)"
size_ok=0
[ "${mb}" -le "${MAX_MB}" ] || size_ok=1
echo "::endgroup::"

echo "::group::Startup gate (${BINARY})"
# With no configuration the binary must exit non-zero, which proves its
# configuration check runs. A hang until the timeout (124, or 137 after KILL)
# is a failure: that binary never reached the check.
exit_code=0
timeout 10s docker run --rm ${ENTRYPOINT_ARGS[@]+"${ENTRYPOINT_ARGS[@]}"} "${IMAGE_TAG}" 2>/dev/null || exit_code=$?
echo "Container exit code: ${exit_code} (expected non-zero)"
start_ok=0
if [ "${exit_code}" -eq 0 ] || [ "${exit_code}" -eq 124 ] || [ "${exit_code}" -eq 137 ]; then
  start_ok=1
fi
echo "::endgroup::"

if [ "${size_ok}" -ne 0 ]; then
  echo "::error title=Image size (${BINARY})::Image is ${mb} MB, over the ${MAX_MB} MB limit; check the Dockerfile COPY lines"
  exit 1
fi
if [ "${start_ok}" -ne 0 ]; then
  echo "::error title=Startup gate (${BINARY})::Binary exited ${exit_code} with no configuration; it must exit non-zero promptly (0 = no check, 124/137 = hung until the 10s timeout)"
  exit 1
fi

{
  echo "### Smoke test results - ${BINARY}"
  echo "- Startup gate: binary exits ${exit_code} with no configuration"
  echo "- Image size (linux/amd64): **${mb} MB** (limit: ${MAX_MB} MB)"
} >> "${GITHUB_STEP_SUMMARY:-/dev/null}"
