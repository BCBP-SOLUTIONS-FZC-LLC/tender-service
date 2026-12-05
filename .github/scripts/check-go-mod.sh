#!/usr/bin/env bash
# Enforces that go.mod holds no replace directive. A replace points a build at a local path or a fork, so the
# service would compile on one machine and fail in CI and in the image. A dependency change is a version bump
# of the required module, never a redirect.
#
# Both forms are caught: the one-line directive ("replace a => ../a") and a replace block ("replace (").
set -euo pipefail

python3 - <<'PYEOF'
import re
import sys

REPLACE = re.compile(r"^\s*replace\b")
errors = []

with open("go.mod", encoding="utf-8") as f:
    for number, line in enumerate(f, 1):
        if REPLACE.match(line):
            errors.append(f"::error file=go.mod,line={number}::replace directive: require a released version of the module instead")

if errors:
    for e in errors:
        print(e)
    print(f"\n{len(errors)} violation(s). See .github/scripts/check-go-mod.sh for the rationale.")
    sys.exit(1)

print("  ok  go.mod holds no replace directive")
PYEOF
