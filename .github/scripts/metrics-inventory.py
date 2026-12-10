#!/usr/bin/env python3
"""Render the metrics the Tender Service emits, or check them against docs/observability/metric-registry.md.

Two sources of truth:

  * The Platform Observability Registry shipped with the pinned platform-gincommon
    (internal/obsregistry/registry.json): every Tier 1 metric owned by a platform library this service
    links (platform-gincommon, platform-events, platform-pgcommon).
  * A real /metrics scrape: every Tier 3 tender_management_tender_service_* metric with its type, labels
    and help text. "-" stands for no scrape, while internal/adapter/outbound/metrics is not built.

Usage:
  metrics-inventory.py <registry.json> <scrape.txt|-> <gincommon-version>
      writes the Markdown inventory to stdout
  metrics-inventory.py <registry.json> <scrape.txt|-> <gincommon-version> --check <metric-registry.md>
      fails when an emitted Tier 3 metric, or one of its labels, is missing from the registry document
      (the planned metrics of LLD §13.4 and §13.5), when a row's Built column disagrees with the collectors
      named in the Go source under internal/ and cmd/, and lists the planned metrics not emitted yet

.github/scripts/metricslint.sh runs the check after its scrape.
"""
import json
import pathlib
import re
import sys

LIBRARIES = ("platform-gincommon", "platform-events", "platform-pgcommon")
BUILT_VALUES = ("yes", "phase 2", "phase 3", "not built")
SOURCE_DIRS = ("internal", "cmd")
IGNORED_LABELS = {"domain", "service", "environment", "le", "quantile"}
SERVICE_PREFIX = "tender_management_tender_service_"


def md(text):
    return (text or "").replace("|", "\\|").replace("\n", " ").strip()


def parse_scrape(path):
    """Return {family: {"type", "help", "labels"}} from Prometheus text, or {} for "-"."""
    families = {}
    if path == "-":
        return families
    for line in open(path, encoding="utf-8"):
        line = line.rstrip("\n")
        if line.startswith("# HELP "):
            name, _, help_text = line[len("# HELP "):].partition(" ")
            families.setdefault(name, {"labels": set()})["help"] = help_text
        elif line.startswith("# TYPE "):
            name, _, mtype = line[len("# TYPE "):].partition(" ")
            families.setdefault(name, {"labels": set()})["type"] = mtype
        elif line and not line.startswith("#"):
            m = re.match(r"([a-zA-Z_:][a-zA-Z0-9_:]*)(\{([^}]*)\})?", line)
            if not m:
                continue
            family = m.group(1)
            for suffix in ("_bucket", "_sum", "_count"):
                if family.endswith(suffix) and family[: -len(suffix)] in families:
                    family = family[: -len(suffix)]
            labels = re.findall(r'([a-zA-Z_][a-zA-Z0-9_]*)="', m.group(3) or "")
            families.setdefault(family, {"labels": set()})["labels"].update(
                label for label in labels if label not in IGNORED_LABELS
            )
    return families


def render(registry, scrape, gincommon_version):
    out = []
    w = out.append
    w("# Emitted metrics: tender-service")
    w("")
    w(f"Rendered by .github/scripts/metrics-inventory.py from the registry of platform-gincommon "
      f"{gincommon_version} and a /metrics scrape.")
    w("")
    w("## Tier 1: platform metrics")
    w("")
    w("| Metric | Emitted by | Type | Status | Labels | Meaning |")
    w("|---|---|---|---|---|---|")
    for entry in registry["metrics"]:
        if entry.get("tier") != "platform" or entry.get("owner") not in LIBRARIES:
            continue
        if entry["name"].startswith("platform_grpc_"):
            continue
        labels = ", ".join(f"`{label}`" for label in entry.get("labels") or []) or "-"
        w(f"| `{entry['name']}` | {entry['owner']} | {entry.get('type', '')} | {entry.get('status', '')} "
          f"| {labels} | {md(entry.get('help'))} |")
    w("")
    w(f"## Tier 3: service metrics (`{SERVICE_PREFIX}*`)")
    w("")
    tier3 = sorted(n for n in scrape if n.startswith(SERVICE_PREFIX))
    if not tier3:
        w("No scrape, or the scrape holds no service metric yet.")
    else:
        w("| Metric | Type | Labels | Meaning |")
        w("|---|---|---|---|")
        for name in tier3:
            fam = scrape[name]
            labels = ", ".join(f"`{label}`" for label in sorted(fam["labels"])) or "-"
            w(f"| `{name}` | {fam.get('type', '')} | {labels} | {md(fam.get('help'))} |")
    w("")
    return "\n".join(out)


def documented(doc_path):
    """Return {short name: set(label names)} from the Tier 3 tables of the registry document.

    A row names its metric as `..._<short>` in the first cell and its label names, each in backticks,
    in the third cell (Metric | Type | Labels | Values | ...). Its last cell is the Built value."""
    rows = {}
    built = {}
    for line in open(doc_path, encoding="utf-8"):
        if not line.startswith("| `..._"):
            continue
        cells = [c.strip() for c in line.strip().strip("|").split("|")]
        short = cells[0].strip("`")[len("..._"):]
        labels = set()
        if len(cells) > 2:
            labels = set(re.findall(r"`([^`]+)`", cells[2]))
        rows[short] = labels
        built[short] = cells[-1]
    return rows, built


def source_metrics():
    """Return the short names of the service metrics the Go source names in a string literal."""
    names = set()
    for root in SOURCE_DIRS:
        for path in pathlib.Path(root).rglob("*.go"):
            if path.name.endswith("_test.go"):
                continue
            for name in re.findall(r'"(' + SERVICE_PREFIX + r'[a-z0-9_]+)"', path.read_text(encoding="utf-8")):
                names.add(name[len(SERVICE_PREFIX):])
    return names


def check(scrape, doc_path):
    planned, built = documented(doc_path)
    errors = []
    in_source = source_metrics()
    for short in sorted(planned):
        status = built[short]
        if status not in BUILT_VALUES:
            errors.append(f"{SERVICE_PREFIX}{short} has Built value '{status}', not one of {', '.join(BUILT_VALUES)}")
        elif status == "yes" and short not in in_source:
            errors.append(f"{SERVICE_PREFIX}{short} is marked built in {doc_path} but no collector in the source names it")
        elif status != "yes" and short in in_source:
            errors.append(f"{SERVICE_PREFIX}{short} is marked '{status}' in {doc_path} but a collector in the source names it")
    emitted = sorted(n for n in scrape if n.startswith(SERVICE_PREFIX))
    for name in emitted:
        short = name[len(SERVICE_PREFIX):]
        if short not in planned:
            errors.append(f"{name} is emitted but not listed in {doc_path}")
            continue
        extra = sorted(scrape[name]["labels"] - planned[short])
        if extra:
            errors.append(f"{name} carries label(s) {', '.join(extra)} that {doc_path} does not list")
    for e in errors:
        print(f"::error file={doc_path}::{e}")
    missing = sorted(set(planned) - {n[len(SERVICE_PREFIX):] for n in emitted})
    print(f"{len(emitted)} service metric(s) emitted; {len(planned)} planned in {doc_path}; "
          f"{len(missing)} planned and not emitted yet.")
    return 1 if errors else 0


def main(argv):
    if len(argv) not in (3, 5) or (len(argv) == 5 and argv[3] != "--check"):
        print(__doc__, file=sys.stderr)
        return 2
    registry = json.load(open(argv[0], encoding="utf-8"))
    scrape = parse_scrape(argv[1])
    if len(argv) == 5:
        return check(scrape, argv[4])
    print(render(registry, scrape, argv[2]))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
