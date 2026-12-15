#!/usr/bin/env bash
# Enforces the standing test rules (deterministic tests, and the test file layout) on every *_test.go file.
# A test passes or fails only because of the behaviour it checks, never because of timing, order or shared state.
#
# Rules:
#   1. No time.Sleep. Wait on a channel, a hook in a fake, or a bounded poll of an observable condition.
#   2. No os.Setenv, os.Unsetenv or os.Clearenv. A test sets an environment variable with t.Setenv.
#   3. No fixed port. A listen or dial address is ":0", "127.0.0.1:0" or the refused-port idiom "127.0.0.1:1".
#      A literal such as ":8080" or "localhost:5432" is flagged wherever it appears, because a literal of that
#      shape in a test is an address a test binds or dials. The allow list below holds the literals that only
#      appear in an assertion on configuration and are never bound or dialled.
#   4. The host clock is not compared with a time another clock set. An assertion that compares a value with
#      the host clock is flagged: WithinDuration against time.Now(), x.After(time.Now()...), time.Now().Sub(x),
#      and time.Since or time.Until inside an assertion. A time.Now() passed as an input to the code under test
#      is not flagged. Derive the expectation from the
#      same clock that set the value (the database's clock_timestamp(), the row's own timestamp, an injected
#      clock) or assert the configured value.
#   5. Test file layout (CLAUDE.md, CONTRIBUTING "Testing requirements"):
#      - a unit test file foo_test.go sits beside foo.go in the same directory, so main_test.go needs main.go;
#      - no *_internal_test.go split;
#      - a file in test/postgres or test/integration is named <module>_<source>_integration_test.go after a
#        source file <source>.go (or a package directory <source>) under a directory named <module>, or
#        <source>_integration_test.go after a source file anywhere under cmd/ and internal/. The names in
#        LAYOUT_ALLOW hold the shared files that have no single source;
#      - a file in test/e2e follows the same rule with the suffix _e2e_test.go, and E2E_LAYOUT_ALLOW holds its
#        shared files.
#
# Limits: the scan reads one physical line at a time. A time.Now() stored in a variable and compared on a later
# line (now := time.Now(); assert.WithinDuration(t, now, got, d)), an assertion that spans lines, a port built by
# fmt.Sprintf and a sleep behind a helper are not detected. Comments and generated files are skipped.
#
# Scope: every *_test.go file outside vendor, sqlcgen and the port mocks.
set -euo pipefail

python3 - <<'PYEOF'
import os
import re
import sys
from pathlib import Path

SKIP_DIRS = {".git", "vendor", "node_modules", "sqlcgen", "mocks", ".claude"}
errors = []

# (file, literal) pairs that look like a fixed port but are only compared, never bound or dialled.
PORT_ALLOW = {
    ("cmd/internal/boot/boot_test.go", ":8080"): "asserts the address NewServer derives from its port argument",
    ("test/e2e/main_e2e_test.go", "0.0.0.0:8081"): "the test PKI's listen address inside its own container; the host reaches it on a mapped port",
    ("test/e2e/harness_e2e_test.go", "http://localhost:4566/"): "the queue URL inside the Floci container, read by the AWS CLI run "
                                                                 "there; the host reaches Floci on a mapped port",
}

# Shared test files with no single source file, by name without the _integration_test.go suffix.
LAYOUT_ALLOW = {
    "main": "TestMain: starts the container for the whole package",
    "helpers": "shared fixtures and helpers of the package",
    "schema": "the migrated schema as a whole: tables, policies, triggers and the up/down round trip",
    "http_harness": "the in-process router and request helpers the http_* files share",
}

# Shared files of the end-to-end suite, by name without the _e2e_test.go suffix.
E2E_LAYOUT_ALLOW = {
    "main": "TestMain: builds the binaries, starts the containers, the worker and the server for the whole suite",
    "harness": "process control, the HTTP client, the database reads and the event sender every e2e file shares",
    "fakes": "the httptest fakes of the HTTP peers, keyed by tenant",
}

ASSERTION = re.compile(
    r"\b(assert|require)\.(Equal|NotEqual|Greater|GreaterOrEqual|Less|LessOrEqual|True|False|WithinDuration|InDelta|Condition)\(")
CLOCK_COMPARE = re.compile(
    r"WithinDuration\([^\n]*\btime\.(Now|Since|Until)\("
    r"|\btime\.(Since|Until)\("
    r"|\.(After|Before|Equal|Compare|Sub)\(\s*time\.Now\(\)"
    r"|\btime\.Now\(\)(\.[A-Za-z]+\([^()]*\))*\.(After|Before|Equal|Compare|Sub)\(")
SLEEP = re.compile(r"\btime\.Sleep\s*\(")
ENV_WRITE = re.compile(r"\bos\.(Setenv|Unsetenv|Clearenv)\s*\(")
STRING_LITERAL = re.compile(r'"(?:[^"\\\n]|\\.)*"')
HOST_PORT = re.compile(r"(?:^|[/@\"])(?:localhost|127\.0\.0\.1|0\.0\.0\.0|\[::1?\]):(\d+)")
BARE_PORT = re.compile(r'^":(\d+)"$')


def strip_comment(line):
    quote = None
    i = 0
    while i < len(line):
        c = line[i]
        if quote is not None:
            if c == "\\" and quote != "`":
                i += 2
                continue
            if c == quote:
                quote = None
        elif c in "\"'`":
            quote = c
        elif line.startswith("//", i):
            return line[:i]
        i += 1
    return line


def test_files():
    for root, dirs, files in os.walk("."):
        dirs[:] = sorted(d for d in dirs if d not in SKIP_DIRS)
        for name in sorted(files):
            if not name.endswith("_test.go"):
                continue
            path = Path(root, name)
            text = path.read_text(encoding="utf-8")
            if "Code generated" in "\n".join(text.splitlines()[:5]):
                continue
            yield path.as_posix().removeprefix("./"), text


def add(posix, number, message):
    errors.append(f"::error file={posix},line={number}::{message}")


def production_index():
    files = {}
    dirs = {}
    for top in ("cmd", "internal", "api"):
        for root, dnames, fnames in os.walk(top):
            dnames[:] = [d for d in dnames if d not in SKIP_DIRS]
            for d in dnames:
                dirs.setdefault(d, []).append(Path(root, d).as_posix())
            for name in fnames:
                if name.endswith(".go") and not name.endswith("_test.go"):
                    files.setdefault(name[:-3], []).append(Path(root).as_posix())
    return files, dirs


FILES, DIRS = production_index()


def has_source(module, source):
    if module is None:
        return source in FILES or source in DIRS
    in_file_dir = any(module in d.split("/") for d in FILES.get(source, []))
    as_package = any(module in d.split("/")[:-1] for d in DIRS.get(source, []))
    return in_file_dir or as_package


def check_layout(posix, number=1):
    directory, name = posix.rsplit("/", 1) if "/" in posix else (".", posix)
    if name.endswith("_internal_test.go"):
        add(posix, number, "no _internal_test split: put the tests in the file named after the source file")
        return
    if directory in ("test/postgres", "test/integration", "test/e2e"):
        suffix, allow, allow_name = "_integration_test.go", LAYOUT_ALLOW, "LAYOUT_ALLOW"
        if directory == "test/e2e":
            suffix, allow, allow_name = "_e2e_test.go", E2E_LAYOUT_ALLOW, "E2E_LAYOUT_ALLOW"
        if not name.endswith(suffix):
            add(posix, number, f"a file in {directory} is named <module>_<source>{suffix}")
            return
        stem = name[: -len(suffix)]
        if stem in allow:
            return
        module, _, source = stem.partition("_")
        if source == "":
            module, source = None, stem
        if not has_source(module, source):
            wanted = f"{source}.go under a directory named {module}" if module else f"{source}.go under cmd/ or internal/"
            add(posix, number, f"{name} has no source file: expected {wanted}, or add the name to {allow_name} "
                               "in .github/scripts/check-test-rules.sh with its reason")
        return
    stem = name[: -len("_test.go")]
    if not Path(directory, stem + ".go").is_file():
        add(posix, number, f"{name} has no {stem}.go beside it: a test file is named after the one source file it tests")


for posix, text in test_files():
    check_layout(posix)
    for number, raw in enumerate(text.splitlines(), 1):
        line = strip_comment(raw)
        if not line.strip():
            continue
        if SLEEP.search(line):
            add(posix, number, "time.Sleep waits on the clock; wait on a channel, a hook in a fake or a bounded poll")
        if ENV_WRITE.search(line):
            add(posix, number, "set an environment variable with t.Setenv, which restores it and refuses parallel tests")
        for literal in STRING_LITERAL.findall(line):
            m = HOST_PORT.search(literal) or BARE_PORT.match(literal)
            if m and m.group(1) not in ("0", "1") and (posix, literal.strip('"')) not in PORT_ALLOW:
                add(posix, number, f"fixed port in {literal}: listen on 127.0.0.1:0, or use 127.0.0.1:1 for a refused connection")
        if ASSERTION.search(line) and CLOCK_COMPARE.search(line):
            add(posix, number, "an assertion reads the host clock; derive the expectation from the clock that set the "
                               "value (database clock_timestamp(), the row's own time, an injected clock) or assert the configured value")

if errors:
    for e in errors:
        print(e)
    print(f"\n{len(errors)} violation(s). See .github/scripts/check-test-rules.sh for the rationale.")
    sys.exit(1)

print("  ok  test rules: no sleeps, no os.Setenv, no fixed ports, no host-clock assertions, test files named after their source")
PYEOF
