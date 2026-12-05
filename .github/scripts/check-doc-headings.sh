#!/usr/bin/env bash
# Enforces that every markdown heading under docs/ (the LLD in docs/lld/ included) is a short noun phrase,
# never a question or a sentence, at every level and numbered or not ("Encryption and reads", not "What is
# encrypted and what is read together").
#
# Rules:
#   1. A heading does not end with "?".
#   2. A heading does not start with What, When, How, Who, Why or Which (case-insensitive), after its numbering
#      and any emphasis marks are removed.
#
# Fenced code blocks (``` and ~~~) are skipped, so a shell comment in an example is not read as a heading.
#
# Limit: the scan catches questions and the six interrogative openings. A heading that is a sentence in some
# other form ("The service stores the key") still needs a reviewer.
set -euo pipefail

python3 - <<'PYEOF'
import re
import sys
from pathlib import Path

HEADING = re.compile(r"^ {0,3}(#{1,6})[ \t]+(.+?)[ \t#]*$")
OPENING = re.compile(r"^(what|when|how|who|why|which)\b", re.IGNORECASE)
NUMBERING = re.compile(r"^(?:§\s*)?(?:[A-Z][.)])?(?:\d+(?:\.\d+)*[.)]?)?\s*")
errors = []

for path in sorted(Path("docs").rglob("*.md")):
    fence = None
    for number, line in enumerate(path.read_text(encoding="utf-8").splitlines(), 1):
        marker = re.match(r"^\s*(```+|~~~+)", line)
        if marker:
            if fence is None:
                fence = marker.group(1)[:3]
            elif marker.group(1).startswith(fence):
                fence = None
            continue
        if fence is not None:
            continue
        m = HEADING.match(line)
        if not m:
            continue
        text = m.group(2).strip()
        bare = NUMBERING.sub("", text.replace("*", "").replace("`", "")).strip()
        if text.endswith("?"):
            errors.append(f"::error file={path.as_posix()},line={number}::heading is a question: {text}")
        elif OPENING.match(bare):
            errors.append(f"::error file={path.as_posix()},line={number}::heading starts with an interrogative: {text}")

if errors:
    for e in errors:
        print(e)
    print(f"\n{len(errors)} violation(s). See .github/scripts/check-doc-headings.sh for the rationale.")
    sys.exit(1)

print("  ok  doc headings: noun phrases, no questions, no interrogative openings")
PYEOF
