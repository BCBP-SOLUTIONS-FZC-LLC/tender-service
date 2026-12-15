#!/usr/bin/env bash
# Writes the local secret files that .env-example points at (LLD §17.8: every
# secret is a mounted file named by a *_FILE variable). Local development
# only: the values match docker-compose.yml, scripts/init-db.sql and
# scripts/pgbouncer/userlist.txt. .secrets/ is git-ignored.
#
# Run after `make docker-up`. The trust files of the timestamp authority and of
# the sealing certificates are not secrets: the test PKI (pki in
# docker-compose.yml) writes them to build/pki at each start, where .env-example
# points.
#
# Usage: bash scripts/dev-secrets.sh [secrets-dir]
# PGBOUNCER_ADDR and POSTGRES_ADDR override the compose defaults, as the
# blackbox stack does.
set -euo pipefail

DIR="${1:-.secrets}"
PGBOUNCER="${PGBOUNCER_ADDR:-localhost:6442}"   # docker-compose pgbouncer
POSTGRES="${POSTGRES_ADDR:-localhost:5442}"     # docker-compose postgres, direct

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
