#!/usr/bin/env bash
# Enforces the Enterprise Platform Database Access Standard (LLD §17.1 rule 1, §17.1.2): every database
# connection, setting and transaction in this service goes through platform-pgcommon, and only the
# PostgreSQL adapter and the composition roots touch the database.
#
# It complements golangci-lint's forbidigo rules (.golangci.yml) with a plain source scan, so the
# enforcement survives a linter upgrade that changes how a rule resolves a qualified identifier.
#
# Rules:
#   1. No database/sql, lib/pq, sqlx or pgx/stdlib import: pools and queries go through pgcommon and pgx.
#   2. pgx and pgxpool are imported only under internal/adapter/outbound/postgres/ and cmd/.
#   3. platform-pgcommon is imported only under internal/adapter/outbound/postgres/ and cmd/. The one
#      exception is internal/adapter/inbound/http/identity.go, which binds the verified gateway identity
#      to the request context with pgcommon.WithGUCSet (§17.1.2 rule 3).
#   4. No pgxpool.New / NewWithConfig / Connect / ParseConfig and no pgx.Connect / ConnectConfig /
#      ParseConfig call: connections are built by pgcommon.NewPool.
#   5. pgcommon.NewPool and a pgcommon.Config literal appear only in internal/adapter/outbound/postgres/
#      pool.go, which checks each pool's connected role at start (§17.2 rule 3).
#   6. pgcommon.RunInTx / RunInTxWithRetry / RunInTxWithRetryOpts are called only in internal/adapter/
#      outbound/postgres/tx.go, the one transaction seam (port.Transactor).
#   7. migrate.Runner is built only in internal/adapter/outbound/postgres/migrate.go.
#
# Scope: cmd/ and internal/, production Go files. Tests, the generated sqlcgen packages and the port
# mocks are excluded.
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


def in_db_layer(posix):
    return posix.startswith(PG_DIR) or posix.startswith("cmd/")


def scan(pattern, message, allowed=lambda posix: False):
    regex = re.compile(pattern)
    for posix, text in production_files():
        if allowed(posix):
            continue
        for number, line in enumerate(text.splitlines(), 1):
            if line.strip().startswith("//"):
                continue
            if regex.search(line):
                errors.append(f"{posix}:{number}: {message}")


scan(r'"(database/sql|github\.com/lib/pq|github\.com/jmoiron/sqlx|github\.com/jackc/pgx/v5/stdlib)"',
     "forbidden database driver import; database access goes through platform-pgcommon and pgx only")
scan(r'"github\.com/jackc/pgx/v5(/[a-z0-9/]+)?"',
     "pgx imported outside the PostgreSQL adapter and cmd/",
     allowed=in_db_layer)
scan(r'"github\.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/',
     "platform-pgcommon imported outside the PostgreSQL adapter and cmd/",
     allowed=lambda posix: in_db_layer(posix) or posix == "internal/adapter/inbound/http/identity.go")
scan(r'\bpgxpool\.(New|NewWithConfig|Connect|ParseConfig)\s*\(|\bpgx\.(Connect|ConnectConfig|ParseConfig)\s*\(',
     "direct pool or connection construction; build pools with pgcommon.NewPool")
scan(r'\bpgcommon\.NewPool\s*\(|\bpgcommon\.Config\{',
     "pool construction outside internal/adapter/outbound/postgres/pool.go",
     allowed=lambda posix: posix == PG_DIR + "pool.go")
scan(r'\bpgcommon\.RunInTx(WithRetryOpts|WithRetry)?\s*\(',
     "pgcommon transaction helper outside internal/adapter/outbound/postgres/tx.go",
     allowed=lambda posix: posix == PG_DIR + "tx.go")
scan(r'\bmigrate\.Runner\s*\{',
     "schema migration runner outside internal/adapter/outbound/postgres/migrate.go",
     allowed=lambda posix: posix == PG_DIR + "migrate.go")

if errors:
    for e in errors:
        print(f"::error::{e}")
    print(f"\n{len(errors)} violation(s). See .github/scripts/check-database-access.sh for the rules.")
    sys.exit(1)

print("  ok  database access: pgcommon and pgx only in the PostgreSQL adapter and cmd/, pools only in pool.go, "
      "transactions only in tx.go, migrations only in migrate.go")
PYEOF
