#!/usr/bin/env bash
# Enforces that platform-events' outbox tables (outbox_events, outbox_dead_letters) are never written by
# hand-rolled SQL. Every write goes through the library: the ordered enqueue inside the business
# transaction (LLD §8.4, §17.1.3 rule 2), the relay in the worker (publish, back off, dead-letter), and
# Runner.PrunePublished in the pruning CronJob (§17.1.3 rule 7).
#
# Reads are allowed. A read never changes what the relay or the library guarantees.
#
# Detection: Go raw-string (backtick) literals and sqlc query files only, not prose, so a comment that
# describes the mechanism does not trip the check. A literal that INSERTs INTO, UPDATEs, DELETEs FROM or
# TRUNCATEs an outbox table is a violation.
#
# Scope: cmd/ and internal/ production Go files (the sqlcgen packages and the port mocks excluded) and
# db/queries/. Migrations are not scanned: they may add this service's own indexes and row-level
# security policies on the library-owned tables, which is DDL and not a data write.
set -euo pipefail

python3 - <<'PYEOF'
import re
import sys
from pathlib import Path

WRITE_RE = re.compile(
    r'\b(insert\s+into|update|delete\s+from|truncate(\s+table)?)\s+(public\.)?outbox_(events|dead_letters)\b',
    re.IGNORECASE)
BACKTICK_RE = re.compile(r'`([^`]*)`', re.DOTALL)
violations = []

for root in ("cmd", "internal"):
    for path in sorted(Path(root).rglob("*.go")):
        posix = path.as_posix()
        if posix.endswith("_test.go") or "/sqlcgen/" in posix or "/mocks/" in posix:
            continue
        text = path.read_text(encoding="utf-8")
        for m in BACKTICK_RE.finditer(text):
            if WRITE_RE.search(m.group(1)):
                violations.append(f"{posix}:{text.count(chr(10), 0, m.start()) + 1}")

for path in sorted(Path("db/queries").rglob("*.sql")):
    if WRITE_RE.search(path.read_text(encoding="utf-8")):
        violations.append(path.as_posix())

if violations:
    for v in violations:
        print(f"::error file={v}::hand-rolled SQL write against platform-events' outbox tables; "
              "enqueue through the outbox writer inside the caller's transaction, and let the relay publish "
              "and dead-letter and Runner.PrunePublished prune")
    print(f"\n{len(violations)} violation(s). See .github/scripts/check-outbox-access.sh for the rationale.")
    sys.exit(1)

print("  ok  no hand-rolled SQL writes against outbox_events / outbox_dead_letters")
PYEOF
