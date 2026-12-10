#!/usr/bin/env bash
# Enforces the Enterprise Platform Events Standard (LLD §17.1 rule 1, §17.1.3): every event publication,
# outbox write, consumer dedup and events-metric initialisation passes through platform-events/v2, and
# each seam sits in one place.
#
# It complements check-forbidden-events-bypass.sh (WHAT may be used: no AWS SNS or SQS client, no
# hand-built envelope, no hand-written inbox SQL) with the rule of WHERE the platform-events seams live,
# so a second outbox writer, a second relay or a second dedup ledger cannot appear.
#
# Rules:
#   1. platform-events is imported only under internal/adapter/ and cmd/. internal/core and
#      internal/config never import it.
#   2. The outbox and inbox packages are imported only by the shared PostgreSQL package
#      (internal/adapter/outbound/postgres/*.go, not a module's subpackage), cmd/worker/ and
#      cmd/reconciler/. The shared package applies their schemas (migrate.go) and holds the one outbox
#      writer and the one inbox store. The worker runs the relay and the consumers (§17.6). The pruning
#      CronJob deletes published outbox rows and old inbox rows through the library (§17.1.3 rule 7).
#   3. events.NewSNSPublisher and the SQS consumers are constructed only in cmd/worker/: one publisher
#      and the consumers, in the worker Deployment. outbox.NewRunner is called only in cmd/worker/ (the
#      relay) and cmd/reconciler/ (Runner.PrunePublished for the pruning CronJob).
#   4. inbox.NewStore is called only in the shared PostgreSQL package: one dedup ledger.
#   5. events.InitMetrics (the platform-events metrics identity) is called only in cmd/internal/boot/.
#
# Scope: cmd/ and internal/, production Go files (the sqlcgen packages and the port mocks excluded).
set -euo pipefail

python3 - <<'PYEOF'
import re
import sys
from pathlib import Path

ROOTS = ["cmd", "internal"]
PG_DIR = "internal/adapter/outbound/postgres/"
errors = []


def production_files():
    for root in ROOTS:
        for path in sorted(Path(root).rglob("*.go")):
            posix = path.as_posix()
            if posix.endswith("_test.go") or "/sqlcgen/" in posix or "/mocks/" in posix:
                continue
            yield posix, path.read_text(encoding="utf-8")


def shared_pg(posix):
    return posix.startswith(PG_DIR) and "/" not in posix[len(PG_DIR):]


def worker(posix):
    return posix.startswith("cmd/worker/")


def reconciler(posix):
    return posix.startswith("cmd/reconciler/")


def scan(pattern, message, allowed):
    regex = re.compile(pattern)
    for posix, text in production_files():
        if allowed(posix):
            continue
        for number, line in enumerate(text.splitlines(), 1):
            if line.strip().startswith("//"):
                continue
            if regex.search(line):
                errors.append(f"{posix}:{number}: {message}")


scan(r'"github\.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2',
     "imports platform-events outside internal/adapter/ and cmd/",
     lambda p: p.startswith("internal/adapter/") or p.startswith("cmd/"))
scan(r'"github\.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/(outbox|inbox)"',
     "imports platform-events' outbox or inbox package outside the shared PostgreSQL package, cmd/worker "
     "and cmd/reconciler",
     lambda p: shared_pg(p) or worker(p) or reconciler(p))
scan(r'\bevents\.(NewSNSPublisher|NewSQSConsumer\w*|NewSQSBatchConsumer\w*)\s*\(',
     "publisher or consumer constructed outside cmd/worker",
     worker)
scan(r'\boutbox\.NewRunner\s*\(',
     "outbox runner constructed outside cmd/worker and cmd/reconciler",
     lambda p: worker(p) or reconciler(p))
scan(r'\binbox\.NewStore\s*\(',
     "inbox.NewStore outside the shared PostgreSQL package: a second dedup ledger",
     shared_pg)
scan(r'\bevents\.InitMetrics\s*\(',
     "events metrics identity initialised outside cmd/internal/boot",
     lambda p: p.startswith("cmd/internal/boot/"))

if errors:
    for e in errors:
        print(f"::error::{e}")
    print(f"\n{len(errors)} violation(s). See .github/scripts/check-events-platform.sh for the rules.")
    sys.exit(1)

print("  ok  events: platform-events only in adapters and cmd/, one outbox writer and inbox store, "
      "publisher, consumers and relay only in the worker")
PYEOF
