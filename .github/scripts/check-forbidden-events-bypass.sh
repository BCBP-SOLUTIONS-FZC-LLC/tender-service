#!/usr/bin/env bash
# Events CI gate (LLD §17.1 rule 1): reject application code that talks to SNS or SQS directly,
# hand-builds an events.Envelope, or writes SQL against platform-events' inbox table, instead of going
# through platform-events.
#
# The only way to publish is the outbox: the ordered enqueue inside the business transaction, then the
# relay in the worker (§8.4, §17.1.3). Consumed events arrive through the platform-events SQS consumers.
# Consumer dedup (processed_events) goes through platform-events' inbox.Store, in the handler's
# transaction (§10.6, §17.1.3 rule 8).
#
# Rules:
#   1. No aws-sdk-go-v2 or aws-sdk-go sns or sqs import (glue and s3 are allowed: the Glue codec and
#      object storage use them). golangci-lint's depguard holds the same rule.
#   2. No non-empty events.Envelope struct literal: build one with events.NewEnvelope, which defaults
#      the id, the time and the schema version. An empty zero value (`events.Envelope[T]{}`) is allowed
#      as a return value.
#   3. No hand-written SQL against processed_events: the inbox is read and written by inbox.Store only.
#
# Scope: cmd/ and internal/, production Go files (the sqlcgen packages and the port mocks excluded),
# and the sqlc queries under db/queries/.
set -euo pipefail

python3 - <<'PYEOF'
import re
import sys
from pathlib import Path

ROOTS = ["cmd", "internal"]
errors = []

SDK_RE = re.compile(r'"github\.com/aws/aws-sdk-go(-v2)?/service/(sns|sqs)(/[a-z0-9]+)*"')
ENVELOPE_RE = re.compile(r'\bevents\.Envelope(\[[^\]]*\])?\s*\{\s*[^}\s]')
BACKTICK_RE = re.compile(r'`([^`]*)`', re.DOTALL)
INBOX_SQL_RE = re.compile(r'\b(from|into|update|join|delete\s+from|truncate)\s+(public\.)?processed_events\b', re.IGNORECASE)

for root in ROOTS:
    for path in sorted(Path(root).rglob("*.go")):
        posix = path.as_posix()
        if posix.endswith("_test.go") or "/sqlcgen/" in posix or "/mocks/" in posix:
            continue
        text = path.read_text(encoding="utf-8")
        for number, line in enumerate(text.splitlines(), 1):
            if line.strip().startswith("//"):
                continue
            if SDK_RE.search(line):
                errors.append(f"{posix}:{number}: imports the AWS SNS or SQS SDK; publish through the outbox "
                              "and consume through the platform-events consumers")
            if ENVELOPE_RE.search(line):
                errors.append(f"{posix}:{number}: events.Envelope struct literal; build it with events.NewEnvelope")
        for m in BACKTICK_RE.finditer(text):
            if INBOX_SQL_RE.search(m.group(1)):
                line = text.count("\n", 0, m.start()) + 1
                errors.append(f"{posix}:{line}: hand-written SQL against processed_events; use inbox.Store")

for path in sorted(Path("db/queries").rglob("*.sql")):
    if INBOX_SQL_RE.search(path.read_text(encoding="utf-8")):
        errors.append(f"{path.as_posix()}: sqlc query against processed_events; use inbox.Store")

if errors:
    for e in errors:
        print(f"::error::{e}")
    print(f"\n{len(errors)} violation(s). See .github/scripts/check-forbidden-events-bypass.sh for the rules.")
    sys.exit(1)

print("  ok  events: no AWS SNS/SQS SDK, no hand-built envelope, no hand-written inbox SQL")
PYEOF
