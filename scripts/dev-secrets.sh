#!/usr/bin/env bash
# Writes the local secret files that .env-example points at (LLD §17.8: every
# secret is a mounted file named by a *_FILE variable). Local development
# only: the values match docker-compose.yml, scripts/init-db.sql and
# scripts/pgbouncer/userlist.txt. .secrets/ is git-ignored.
#
# Run after `make docker-up`, and again after the tsa container restarts (its
# in-memory signer gets a new certificate chain on every start).
#
# Usage: bash scripts/dev-secrets.sh [secrets-dir]
# PGBOUNCER_ADDR, POSTGRES_ADDR and TSA_CERTCHAIN_URL override the compose
# defaults, as the blackbox stack does.
set -euo pipefail

DIR="${1:-.secrets}"
PGBOUNCER="${PGBOUNCER_ADDR:-localhost:6442}"   # docker-compose pgbouncer
POSTGRES="${POSTGRES_ADDR:-localhost:5442}"     # docker-compose postgres, direct
TSA_CERTCHAIN_URL="${TSA_CERTCHAIN_URL:-http://localhost:3004/api/v1/timestamp/certchain}"

umask 077
mkdir -p "$DIR"

write() { printf '%s' "$2" > "$DIR/$1"; echo "wrote $DIR/$1"; }

# Pools through the pooler (§17.1.2 rule 1), one login per role (§12.13).
write database_url           "postgres://tender_app:devpassword@${PGBOUNCER}/tender?sslmode=disable"
write loop_database_url      "postgres://tender_loop:devpassword@${PGBOUNCER}/tender?sslmode=disable"
write system_database_url    "postgres://tender_system:devpassword@${PGBOUNCER}/tender?sslmode=disable"
write purge_database_url     "postgres://tender_purge:devpassword@${PGBOUNCER}/tender?sslmode=disable"
write relay_database_url     "postgres://tender_relay:devpassword@${PGBOUNCER}/tender?sslmode=disable"
# The migration runs directly against PostgreSQL as the superuser (§17.4 rule 2).
write migration_database_url "postgres://postgres:devpassword@${POSTGRES}/tender?sslmode=disable"
write valkey_password        "devpassword"
# The OpenBao dev server root token (docker-compose.yml), read through OPENBAO_TOKEN_FILE.
write openbao_token          "dev-root-token"

# Trust bundle of the local timestamp authority (§16.17 rule 3).
if curl -fsS --max-time 5 "$TSA_CERTCHAIN_URL" -o "$DIR/tsa-trust-bundle.pem" 2>/dev/null; then
  echo "wrote $DIR/tsa-trust-bundle.pem (from $TSA_CERTCHAIN_URL)"
else
  : > "$DIR/tsa-trust-bundle.pem"
  echo "warning: $TSA_CERTCHAIN_URL is not reachable; wrote an empty $DIR/tsa-trust-bundle.pem." >&2
  echo "         Start the stack (make docker-up) and run this script again." >&2
fi
