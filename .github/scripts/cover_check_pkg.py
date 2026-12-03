#!/usr/bin/env python3
"""Per-package statement coverage gate (LLD §18.13).

Reads a Go coverage profile, computes statement coverage per package, skips
generated query code (any package path containing /sqlcgen), prints a table
sorted by coverage, and exits 1 when any package is below the threshold.

A block that appears more than once (merged profiles) counts once, covered
when any occurrence has a non-zero count.

Usage: cover_check_pkg.py <coverage.out> <threshold-percent>
"""
import sys
from collections import defaultdict


def main(argv):
    if len(argv) != 3:
        print("usage: cover_check_pkg.py <coverage.out> <threshold-percent>", file=sys.stderr)
        return 2
    profile, threshold_arg = argv[1], argv[2]
    try:
        threshold = float(threshold_arg)
    except ValueError:
        print(f"threshold is not a number: {threshold_arg}", file=sys.stderr)
        return 2

    # block key -> (statements, covered)
    blocks = {}
    try:
        with open(profile, encoding="utf-8") as fh:
            for line in fh:
                line = line.strip()
                if not line or line.startswith("mode:"):
                    continue
                # file.go:startLine.startCol,endLine.endCol numStmts count
                parts = line.rsplit(" ", 2)
                if len(parts) != 3:
                    continue
                key, stmts_s, count_s = parts
                try:
                    stmts, count = int(stmts_s), int(count_s)
                except ValueError:
                    continue
                prev = blocks.get(key)
                covered = count > 0 or (prev is not None and prev[1])
                blocks[key] = (stmts, covered)
    except FileNotFoundError:
        print(f"coverage profile not found: {profile}", file=sys.stderr)
        return 2

    totals = defaultdict(lambda: [0, 0])  # package -> [statements, covered]
    for key, (stmts, covered) in blocks.items():
        filename = key.split(":", 1)[0]
        pkg = filename.rsplit("/", 1)[0] if "/" in filename else "."
        if "/sqlcgen" in pkg:
            continue
        totals[pkg][0] += stmts
        if covered:
            totals[pkg][1] += stmts

    if not totals:
        print("no packages in the coverage profile", file=sys.stderr)
        return 1

    rows = []
    for pkg, (stmts, covered) in totals.items():
        pct = 100.0 if stmts == 0 else 100.0 * covered / stmts
        rows.append((pct, pkg, covered, stmts))
    rows.sort(key=lambda r: (r[0], r[1]))

    width = max(len(r[1]) for r in rows)
    print(f"{'package':<{width}}  {'covered':>9}  {'coverage':>8}")
    failed = []
    for pct, pkg, covered, stmts in rows:
        mark = "" if pct >= threshold else "  BELOW"
        print(f"{pkg:<{width}}  {covered:>4}/{stmts:<4}  {pct:7.1f}%{mark}")
        if pct < threshold:
            failed.append(pkg)

    if failed:
        print(f"\n{len(failed)} package(s) below {threshold:g}%", file=sys.stderr)
        return 1
    print(f"\nevery package at or above {threshold:g}%")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
