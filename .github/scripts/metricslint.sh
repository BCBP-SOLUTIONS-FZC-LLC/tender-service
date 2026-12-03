#!/usr/bin/env bash
# Runs platform-gincommon's metricslint (the Enterprise Platform Observability
# Standard's own linter, version pinned by go.mod) against this service, in
# strict mode with the platform libraries' own metrics allowed (LLD §17.5
# rule 2, §13.1).
#
#   1. check: a real /metrics scrape from the production registration order.
#      METRICS_SCRAPE_PKG and METRICS_SCRAPE_TEST name the test that records
#      one sample on every collector and writes the scrape to
#      $METRICS_SCRAPE_OUT, so every label set is validated.
#   2. inventory: every service metric of the scrape, with its labels, is
#      listed in docs/observability/metric-registry.md
#      (.github/scripts/metrics-inventory.py --check).
#   3. refs:  alert rules, recording rules and runbooks under deploy/ and
#      docs/ for legacy or unregistered metric names.
set -euo pipefail

ALLOW_PROPOSED_OWNERS="platform-gincommon,platform-events,platform-pgcommon"
METRICS_SCRAPE_PKG="${METRICS_SCRAPE_PKG:-./internal/adapter/outbound/metrics/}"
METRICS_SCRAPE_TEST="${METRICS_SCRAPE_TEST:-TestStandard_LibrariesShareRegistryCollectors}"

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

go build -o "$work/metricslint" github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/cmd/metricslint

if ! go list "$METRICS_SCRAPE_PKG" >/dev/null 2>&1; then
  echo "::error::metrics scrape package $METRICS_SCRAPE_PKG does not exist yet; set METRICS_SCRAPE_PKG"
  exit 1
fi

METRICS_SCRAPE_OUT="$work/scrape.txt" \
  go test "$METRICS_SCRAPE_PKG" -count=1 -run "^${METRICS_SCRAPE_TEST}\$" >/dev/null
if [ ! -s "$work/scrape.txt" ]; then
  echo "::error::$METRICS_SCRAPE_TEST wrote no scrape to METRICS_SCRAPE_OUT"
  exit 1
fi

set +e
"$work/metricslint" check -strict -allow-proposed-owner "$ALLOW_PROPOSED_OWNERS" "$work/scrape.txt" >"$work/check.txt" 2>&1
check_rc=$?
set -e
cat "$work/check.txt"
if [ "$check_rc" -gt 1 ]; then
  echo "metricslint check: usage or I/O error (exit $check_rc)" >&2
  exit "$check_rc"
fi
if [ "$check_rc" -ne 0 ]; then
  echo "::error::metricslint check found violations of the observability standard (see above)."
  exit 1
fi
echo "metricslint check passed."

# Every service metric the scrape holds, with its labels, is listed in the registry document.
gincommon_dir=$(go list -m -f '{{.Dir}}' github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2)
gincommon_version=$(go list -m -f '{{.Version}}' github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2)
python3 .github/scripts/metrics-inventory.py "$gincommon_dir/internal/obsregistry/registry.json" \
  "$work/scrape.txt" "$gincommon_version" --check docs/observability/metric-registry.md

"$work/metricslint" refs deploy docs
echo "metricslint refs passed."
