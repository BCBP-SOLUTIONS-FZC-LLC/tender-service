#!/usr/bin/env bash
# Enforces the Enterprise Platform Observability Standard's construction, naming and label rules
# (LLD §13.1, §17.1.1 rule 11). Two scopes:
#
#   1. Codebase-wide: no non-test Go file outside internal/adapter/outbound/metrics/ builds a
#      collector with prometheus.New* directly. Every collector comes from a gincommon constructor,
#      which injects the {domain, service, environment} const labels and validates the name.
#
#   2. The metrics package (internal/adapter/outbound/metrics/), once it exists:
#      - no prometheus.New*
#      - NewShared*Vec builds only registry names: platform_*, or tender_management_* names that the
#        Tender Service and the Domain Profile Service share (§13.1 naming rule 5)
#      - gincommon.NewCounterVec / NewCounter / NewGaugeVec / NewGauge / NewHistogramVec build only
#        tender_management_tender_service_* names: snake_case, _total on counters, _seconds on
#        histograms, no _total on gauges (§13.1 type rules 1 and 2)
#      - every metric name is a string literal, so this lint can read it
#      - label names are snake_case and never end in _id, never email or an IP, and never `job`
#        (§13.1 label rules 1 and 5)
#
# The tier classification itself (shared or service-specific) is a review-time call. Dynamic label
# values and registry conformance are checked by platform-gincommon's metricslint over a real scrape
# (.github/scripts/metricslint.sh).
set -euo pipefail

python3 - "internal/adapter/outbound/metrics" <<'PYEOF'
import glob
import os
import re
import sys

pkg = sys.argv[1]
SERVICE_PREFIX = "tender_management_tender_service_"
DOMAIN_PREFIX = "tender_management_"
errors = []

NEW_PATTERN = re.compile(
    r"prometheus\.New(Counter|CounterVec|Gauge|GaugeVec|Histogram|HistogramVec|Summary|SummaryVec)\("
)
SKIP_DIRS = {"vendor", ".git", "bin", "docs", "deploy", "scripts", ".githooks", "test", ".tmp", ".coverage"}

# 1. Codebase-wide: no prometheus.New* outside the metrics package.
for root, dirs, files in os.walk("."):
    dirs[:] = [d for d in dirs if d not in SKIP_DIRS]
    for fname in files:
        if not fname.endswith(".go") or fname.endswith("_test.go"):
            continue
        fpath = os.path.normpath(os.path.join(root, fname))
        if fpath.startswith(pkg + os.sep):
            continue
        text = open(fpath, encoding="utf-8").read()
        for m in NEW_PATTERN.finditer(text):
            line = text[: m.start()].count("\n") + 1
            errors.append(
                f"{fpath}:{line}: prometheus.New{m.group(1)} outside {pkg}/; build collectors there with "
                "gincommon constructors so the {domain, service, environment} labels are injected centrally"
            )

# 2. Metrics package.
count = 0
sources = {
    p: open(p, encoding="utf-8").read()
    for p in sorted(glob.glob(f"{pkg}/**/*.go", recursive=True))
    if not p.endswith("_test.go")
}

PROHIBITED_LABELS = [
    (re.compile(r".*_id$"), "ends in _id: a high-cardinality identifier (§13.1 label rule 1)"),
    (re.compile(r"^email$|.*_email$"), "an email label is prohibited"),
    (re.compile(r"^ip$|.*_ip$"), "an IP address label is prohibited"),
    (re.compile(r"^job$"), "Prometheus sets job on every scraped series; use cronjob or workload (§13.1 label rule 5)"),
]


def call_args(text, start):
    """Return the argument text of the call whose opening parenthesis is at text[start]."""
    depth = 0
    for i in range(start, len(text)):
        if text[i] == "(":
            depth += 1
        elif text[i] == ")":
            depth -= 1
            if depth == 0:
                return text[start + 1 : i]
    return text[start + 1 :]


CTOR = re.compile(r"gincommon\.New(SharedCounterVec|SharedGaugeVec|SharedHistogramVec|CounterVec|Counter|GaugeVec|Gauge|HistogramVec)\(")
STRING = re.compile(r'"((?:[^"\\]|\\.)*)"')

for path, text in sources.items():
    for m in NEW_PATTERN.finditer(text):
        line = text[: m.start()].count("\n") + 1
        # platform_dependency_request_seconds is registered by platform-events with its own help text, and
        # gincommon.NewSharedHistogramVec registers the same name with a different one, so the two conflict. The one
        # collector built with platform-events' help text carries the marker and is the only exception.
        if "// metric-guard: shared with platform-events" in text[: m.start()].rsplit("\n", 2)[-2]:
            continue
        errors.append(f"{path}:{line}: prometheus.New{m.group(1)}; build collectors with gincommon's constructors")

    for m in CTOR.finditer(text):
        kind = m.group(1)
        line = text[: m.start()].count("\n") + 1
        args = call_args(text, m.end() - 1)
        parts = [a.strip() for a in args.split(",", 2)]
        name_arg = parts[1] if len(parts) > 1 else ""
        name_match = re.fullmatch(r'"([^"]+)"', name_arg)
        if not name_match:
            errors.append(f"{path}:{line}: gincommon.New{kind}: the metric name must be a string literal")
            continue
        name = name_match.group(1)
        count += 1
        if kind.startswith("Shared"):
            if not (name.startswith("platform_") or (name.startswith(DOMAIN_PREFIX) and not name.startswith(SERVICE_PREFIX))):
                errors.append(f'{path}:{line}: "{name}": NewShared*Vec builds registry metrics only (platform_* or shared tender_management_*)')
            continue
        if not re.fullmatch(SERVICE_PREFIX + r"[a-z0-9_]+", name):
            errors.append(f'{path}:{line}: "{name}": service metrics are {SERVICE_PREFIX}<snake_case> (§13.1 naming rule 4)')
        if kind.startswith("Counter") and not name.endswith("_total"):
            errors.append(f'{path}:{line}: "{name}": a counter must end in _total')
        if kind.startswith("Histogram") and not name.endswith("_seconds"):
            errors.append(f'{path}:{line}: "{name}": a histogram must end in _seconds')
        if kind.startswith("Gauge") and name.endswith("_total"):
            errors.append(f'{path}:{line}: "{name}": a gauge must not end in _total')
        # The help text is the second string literal; every later literal is a label name.
        for label in STRING.findall(args)[2:]:
            if not re.fullmatch(r"[a-z][a-z0-9_]*", label):
                errors.append(f'{path}:{line}: "{name}": label "{label}" is not snake_case')
            for pattern, reason in PROHIBITED_LABELS:
                if pattern.match(label):
                    errors.append(f'{path}:{line}: "{name}": label "{label}": {reason}')

if errors:
    for e in errors:
        print(f"::error::{e}")
    print(f"\n{len(errors)} violation(s) across {count} collectors.")
    sys.exit(1)

if not sources:
    print(f"  ok  no prometheus.New* outside {pkg}/; {pkg}/ is not built yet, so no service collector to check")
else:
    print(f"  ok  {count} collectors built with gincommon constructors; naming, suffix and label rules hold")
PYEOF
