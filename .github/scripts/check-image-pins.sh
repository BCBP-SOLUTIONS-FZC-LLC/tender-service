#!/usr/bin/env bash
# Enforces that every container image the repository runs is pinned by exact tag and digest and listed in
# .docker-digests. A floating tag (latest, a major tag) can be overwritten upstream, so a build or a test run
# would change under the same commit.
#
# Scanned: the Dockerfile FROM lines, every image: line of the compose files, and the testcontainers images of the
# Go tests (an Image: field, a tcpostgres.Run image argument, or an image constant). Each reference must read
# name:tag@sha256:<digest>, with a tag other than latest, and .docker-digests must hold the line "name:tag sha256:<digest>".
set -euo pipefail

python3 - <<'PYEOF'
import glob
import re
import sys

PINNED = re.compile(r"^(?P<name>[a-z0-9][a-z0-9./_-]*):(?P<tag>[A-Za-z0-9._-]+)@(?P<digest>sha256:[0-9a-f]{64})$")
SOURCES = [
    ("Dockerfile", re.compile(r"^FROM\s+(\S+)")),
    ("docker-compose*.yml", re.compile(r"^\s*image:\s*(\S+)")),
    ("test/**/*.go", re.compile(r'(?:Image:\s*|tcpostgres\.Run\(\s*ctx,\s*|[iI]mage\s*=\s*)"([^"]+)"')),
    ("cmd/**/*_test.go", re.compile(r'(?:Image:\s*|tcpostgres\.Run\(\s*ctx,\s*|[iI]mage\s*=\s*)"([^"]+)"')),
    ("internal/**/*_test.go", re.compile(r'(?:Image:\s*|tcpostgres\.Run\(\s*ctx,\s*|[iI]mage\s*=\s*)"([^"]+)"')),
]

listed = set()
with open(".docker-digests", encoding="utf-8") as f:
    for line in f:
        parts = line.split()
        if len(parts) == 2:
            listed.add((parts[0], parts[1]))

errors = []
seen = 0
for pattern, ref in SOURCES:
    for path in sorted(glob.glob(pattern, recursive=True)):
        with open(path, encoding="utf-8") as f:
            for number, line in enumerate(f, 1):
                m = ref.search(line)
                if not m:
                    continue
                image = m.group(1)
                seen += 1
                p = PINNED.match(image)
                if not p:
                    errors.append(f"::error file={path},line={number}::{image}: pin the image as name:tag@sha256:<digest>")
                    continue
                if p["tag"] == "latest":
                    errors.append(f"::error file={path},line={number}::{image}: name an exact tag, not latest")
                if (p["name"] + ":" + p["tag"], p["digest"]) not in listed:
                    errors.append(f"::error file={path},line={number}::{image}: list \"{p['name']}:{p['tag']} {p['digest']}\" in .docker-digests")

if errors:
    for e in errors:
        print(e)
    print(f"\n{len(errors)} violation(s). See .github/scripts/check-image-pins.sh for the rationale.")
    sys.exit(1)

print(f"  ok  {seen} image references are pinned by tag and digest and listed in .docker-digests")
PYEOF
