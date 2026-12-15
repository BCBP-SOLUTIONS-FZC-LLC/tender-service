#!/usr/bin/env python3
"""Counts the deployed operations the Hurl suite calls.

The operations are the routes the running blackbox server registered (its
startup log lists them, filtered to the deployed phase), so the list cannot
drift from the code. An operation is called when a request of a file under
test/hurl matches it; it is on its main path when one such request expects a
2xx answer.

Usage: python3 test/hurl/coverage.py [server-log]
"""
import os
import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
LOG = Path(sys.argv[1]) if len(sys.argv) > 1 else ROOT / os.environ.get("BLACKBOX_DIR", "build/blackbox") / "server.log"
ROUTE = re.compile(r"^\[GIN-debug\] (GET|POST|PUT|PATCH|DELETE)\s+(/api/\S+)\s+-->")
REQUEST = re.compile(r"^(GET|POST|PUT|PATCH|DELETE) \{\{base_url\}\}(\S+)")
STATUS = re.compile(r"^HTTP (\d{3})")


def routes():
    if not LOG.exists():
        sys.exit(f"{LOG} is missing: start the stack with make blackbox")
    out = {}
    for line in LOG.read_text().splitlines():
        m = ROUTE.match(line)
        if m:
            path = m.group(2).replace("\\:", ":")
            pattern = re.sub(r"/:[a-z_]+", "/[^/]+", path)
            out[f"{m.group(1)} {path}"] = re.compile(f"^{m.group(1)} {re.escape(pattern).replace(re.escape('[^/]+'), '[^/]+')}$")
    return out


def calls():
    for f in sorted((ROOT / "test/hurl").rglob("*.hurl")):
        lines = f.read_text().splitlines()
        for i, line in enumerate(lines):
            m = REQUEST.match(line)
            if not m:
                continue
            path = re.sub(r"\{\{[^}]+\}\}", "x", m.group(2).split("?")[0])
            status = next((int(s.group(1)) for s in map(STATUS.match, lines[i + 1:]) if s), 0)
            yield f"{m.group(1)} {path}", status


def main():
    ops = routes()
    called, main_path = set(), set()
    for call, status in calls():
        for op, pattern in ops.items():
            if pattern.match(call):
                called.add(op)
                if 200 <= status < 300:
                    main_path.add(op)
                break
    print(f"deployed operations: {len(ops)}")
    print(f"called by the Hurl suite: {len(called)}")
    print(f"with a 2xx expectation: {len(main_path)}")
    for op in sorted(set(ops) - called):
        print(f"  not called: {op}")
    for op in sorted(called - main_path):
        print(f"  refusals only: {op}")


if __name__ == "__main__":
    main()
