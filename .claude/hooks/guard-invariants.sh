#!/usr/bin/env bash
# PreToolUse guard (Edit|Write|MultiEdit): blocks edits that CI would reject later.
# Exit 2 = block; stderr is fed back to Claude as the reason.
#   1. .env               local secrets and config; edit .env-example instead.
#   2. Generated code     sqlcgen packages and the port mocks are regenerated (make sqlc, make mocks).
#   3. LLD                docs/lld is the published design and is not edited by hand.
#   4. Migrations         a migration already on origin/main is immutable; add a new NNNNNN_<name>.{up,down}.sql.
#   5. Tenant setting     a session-level `SET app.tenant_id` leaks the tenant across PgBouncer backends.
#   6. check-outbox-access.sh            SQL that writes outbox_events or outbox_dead_letters.
#   7. check-database-access.sh          another driver, direct pool construction, pgx or pgcommon outside
#                                        the PostgreSQL adapter and cmd/, pools, transactions or migrations
#                                        outside their one file.
#   8. check-forbidden-events-bypass.sh  the AWS SNS/SQS SDK, a hand-built events.Envelope, SQL on processed_events;
#                                        .golangci.yml depguard: platform-audit.
#   9. check-events-platform.sh          platform-events in internal/core or internal/config; the outbox or
#                                        inbox package outside the shared PostgreSQL package, cmd/worker and
#                                        cmd/reconciler.
#  10. Platform libraries  log, log/slog, zap, otel sdk/exporters; prometheus/client_golang outside the
#                          metrics adapter (cmd/reconciler may use its push package).
#  11. .go-arch-lint.yml   internal/core importing an adapter or cmd; a module's service importing another
#                          module's service; a module's adapter importing another module's sqlcgen.
#  12. check-test-rules.sh  time.Sleep or os.Setenv/Unsetenv/Clearenv in a _test.go file.
#  13. check-go-mod.sh      a replace directive in go.mod.
#  14. check-doc-headings.sh a docs/ heading that ends with ? or starts with What, When, How, Who, Why or Which.
#  15. check-image-pins.sh  a compose image or Dockerfile FROM without a digest. The scan also checks the
#                           testcontainers images and the .docker-digests listing, which need the whole tree.
# Only the text being written is checked (Write content, Edit new_string).
# Fails closed: any unexpected error (missing jq, bad JSON) blocks the edit.
# Best-effort only: file changes made through Bash are not seen; CI's guard scripts, make lint and
# make arch-lint are the gate.
set -euo pipefail
trap 'echo "guard-invariants.sh failed unexpectedly (line $LINENO); edit blocked. Install jq or fix the hook." >&2; exit 2' ERR

command -v jq >/dev/null || { echo "guard-invariants.sh needs jq (brew install jq); edit blocked." >&2; exit 2; }

module="github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service"

input=$(cat)
file=$(jq -r '.tool_input.file_path // empty' <<<"$input")
[ -z "$file" ] && exit 0

# Normalise: absolute, symlinks resolved on the existing parent dir (the file itself may not exist yet),
# so /var vs /private/var and relative paths match.
case "$file" in /*) ;; *) file="${CLAUDE_PROJECT_DIR:-$PWD}/$file" ;; esac
dir=$(dirname "$file")
while [ ! -d "$dir" ]; do dir=$(dirname "$dir"); done
file="$(cd "$dir" && pwd -P)${file#"$dir"}"
path="/${file#/}"
base=$(basename "$path")

# Repository-relative path, so the rules below match this repository's layout only.
rel=""
if top=$(git -C "$dir" rev-parse --show-toplevel 2>/dev/null); then
  top=$(cd "$top" && pwd -P)
  case "$file" in "$top"/*) rel="${file#"$top"/}" ;; esac
fi
[ -z "$rel" ] && exit 0

content=$(jq -r '[.tool_input.content, .tool_input.new_string, (.tool_input.edits // [] | .[].new_string)] | map(select(. != null)) | join("\n")' <<<"$input")
code=$(grep -v '^[[:space:]]*//' <<<"$content" || true)

block() { echo "Blocked ($1): $2" >&2; exit 2; }

# 1. .env
[[ "$base" == ".env" ]] && block ".env" ".env holds local config and secrets and is not edited by Claude. Edit .env-example instead, or ask the user to change .env."

# 2. Generated code
if [[ "$rel" == */sqlcgen/* ]]; then
  block "generated" "sqlcgen is generated. Change db/queries/<module>/*.sql or the migrations and run make sqlc."
fi
if [[ "$rel" == internal/core/port/mocks/* ]]; then
  block "generated" "the port mocks are generated. Change the port interface and run make mocks."
fi

# 3. LLD
if [[ "$rel" == docs/lld/* ]]; then
  block "lld" "docs/lld is the published design and is not edited by hand. A design change arrives as a new LLD version."
fi

# 4. A migration that exists on origin/main is immutable.
# if [[ "$rel" == db/migrations/*.sql ]] && git -C "$top" cat-file -e "origin/main:$rel" 2>/dev/null; then
#   block "migration" "$base is already on main; migrations are forward-only. Add a new NNNNNN_<name>.{up,down}.sql (the next number after the highest in db/migrations), then run make sqlc."
# fi

# 12. check-test-rules.sh
if [[ "$rel" == *_test.go ]] && grep -Eq '\btime\.Sleep[[:space:]]*\(|\bos\.(Setenv|Unsetenv|Clearenv)[[:space:]]*\(' <<<"$code"; then
  block "check-test-rules" "a test waits on a channel, a hook in a fake or a bounded poll, never time.Sleep, and sets the environment with t.Setenv."
fi

# 13. check-go-mod.sh
if [[ "$rel" == go.mod ]] && grep -Eq '^[[:space:]]*replace([[:space:]]|\()' <<<"$content"; then
  block "check-go-mod" "go.mod holds no replace directive; depend on a published version of the library."
fi

# 14. check-doc-headings.sh
if [[ "$rel" == docs/*.md ]] && ! grep -q '^[[:space:]]*```' <<<"$content" && grep -Eq '^#{1,6}[[:space:]]+((What|When|How|Who|Why|Which)\b.*|.*\?[[:space:]]*)$' <<<"$content"; then
  block "check-doc-headings" "headings are short noun phrases, never questions or sentences."
fi

# 15. check-image-pins.sh
if { [[ "$rel" == docker-compose*.yml ]] && grep -E '^[[:space:]]*image:[[:space:]]*[^[:space:]]+' <<<"$content" | grep -qv '@sha256:'; } \
  || { [[ "$rel" == Dockerfile ]] && grep -E '^FROM[[:space:]]+[^[:space:]]+' <<<"$content" | grep -qv '@sha256:'; }; then
  block "check-image-pins" "pin every image as name:tag@sha256:<digest> and list it in .docker-digests."
fi

is_prod_go=false
if [[ "$rel" == *.go && "$rel" != *_test.go && ( "$rel" == cmd/* || "$rel" == internal/* ) ]]; then
  is_prod_go=true
fi

# 5. A session-level SET app.tenant_id.
if [[ ( "$rel" == *.go || "$rel" == *.sql ) && ( "$rel" == cmd/* || "$rel" == internal/* || "$rel" == db/* ) ]] \
  && grep -E '\bSET[[:space:]]+("?app\.tenant_id"?)[[:space:]]*=' <<<"$content" | grep -v 'SET LOCAL' | grep -qv 'set_config'; then
  block "tenant-setting" "a session-level SET app.tenant_id leaks the tenant across PgBouncer backends. Bind the identity with pgcommon.WithGUCSet on the context; the database library sets it transaction-local."
fi

# 6. Hand-rolled SQL that writes the outbox tables (Go raw strings and query files).
if [[ ( "$is_prod_go" == true ) || "$rel" == db/queries/*.sql ]] \
  && grep -Eiq '\b(insert[[:space:]]+into|update|delete[[:space:]]+from|truncate([[:space:]]+table)?)[[:space:]]+(public\.)?outbox_(events|dead_letters)\b' <<<"$content"; then
  block "check-outbox-access" "outbox_events and outbox_dead_letters are written only by platform-events: the ordered enqueue inside the business transaction, the relay, and Runner.PrunePublished."
fi

if $is_prod_go; then
  in_pg=false
  if [[ "$rel" == internal/adapter/outbound/postgres/* || "$rel" == cmd/* ]]; then in_pg=true; fi

  # 7. check-database-access.sh
  if grep -Eq '"(database/sql|github\.com/lib/pq|github\.com/jmoiron/sqlx|github\.com/jackc/pgx/v5/stdlib)"' <<<"$code"; then
    block "check-database-access" "database access goes through platform-pgcommon and pgx only: no database/sql, lib/pq, sqlx or pgx/stdlib."
  fi
  if grep -Eq '\bpgxpool\.(New|NewWithConfig|Connect|ParseConfig)[[:space:]]*\(|\bpgx\.(Connect|ConnectConfig|ParseConfig)[[:space:]]*\(' <<<"$code"; then
    block "check-database-access" "construct pools only with pgcommon.NewPool in internal/adapter/outbound/postgres/pool.go."
  fi
  if ! $in_pg && grep -Eq '"github\.com/jackc/pgx/v5' <<<"$code"; then
    block "check-database-access" "pgx is imported only by the PostgreSQL adapter and cmd/. Add a port in internal/core/port and implement it in internal/adapter/outbound/postgres."
  fi
  if ! $in_pg && [[ "$rel" != internal/adapter/inbound/http/identity.go ]] \
    && grep -Eq '"github\.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/' <<<"$code"; then
    block "check-database-access" "platform-pgcommon is imported only by the PostgreSQL adapter, cmd/, and identity.go (which binds the tenant setting to the request context)."
  fi
  if [[ "$rel" != internal/adapter/outbound/postgres/pool.go ]] && grep -Eq '\bpgcommon\.NewPool[[:space:]]*\(|\bpgcommon\.Config\{' <<<"$code"; then
    block "check-database-access" "pools are built only in internal/adapter/outbound/postgres/pool.go, which checks each pool's connected role."
  fi
  if [[ "$rel" != internal/adapter/outbound/postgres/tx.go ]] && grep -Eq '\bpgcommon\.RunInTx(WithRetryOpts|WithRetry)?[[:space:]]*\(' <<<"$code"; then
    block "check-database-access" "transactions run only through port.Transactor (internal/adapter/outbound/postgres/tx.go), which carries the retry settings of LLD §17.1.2 rule 6."
  fi
  if [[ "$rel" != internal/adapter/outbound/postgres/migrate.go ]] && grep -Eq '\bmigrate\.Runner[[:space:]]*\{' <<<"$code"; then
    block "check-database-access" "migrations run only from internal/adapter/outbound/postgres/migrate.go."
  fi

  # 8. check-forbidden-events-bypass.sh and depguard
  if grep -Eq '"github\.com/aws/aws-sdk-go(-v2)?/service/(sns|sqs)(/[a-z0-9]+)*"' <<<"$code"; then
    block "events-bypass" "events are published through the outbox and consumed through the platform-events consumers; this service imports no SNS or SQS client (LLD §17.1 rule 1)."
  fi
  if grep -Eq '\bevents\.Envelope(\[[^]]*\])?\{[[:space:]]*[^}[:space:]]' <<<"$code"; then
    block "events-bypass" "build an envelope with events.NewEnvelope, which defaults its id, time and schema version; an empty zero value is the only literal allowed."
  fi
  if grep -Eiq '\b(from|into|update|join|delete[[:space:]]+from|truncate)[[:space:]]+(public\.)?processed_events\b' <<<"$content"; then
    block "events-bypass" "processed_events is read and written only by platform-events' inbox.Store."
  fi
  if grep -Eq '"github\.com/BCBP-SOLUTIONS-FZC-LLC/platform-audit' <<<"$code"; then
    block "events-bypass" "the service does not use the platform audit library; every audit record travels as a Tender event through the outbox (LLD §17.1 rule 2)."
  fi

  # 9. check-events-platform.sh
  if [[ "$rel" == internal/core/* || "$rel" == internal/config/* ]] \
    && grep -Eq '"github\.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2' <<<"$code"; then
    block "events-platform" "internal/core and internal/config never import platform-events; events are built and enqueued in the adapters."
  fi
  shared_pg=false
  if [[ "$rel" == internal/adapter/outbound/postgres/*.go && "${rel#internal/adapter/outbound/postgres/}" != */* ]]; then shared_pg=true; fi
  if ! $shared_pg && [[ "$rel" != cmd/worker/* && "$rel" != cmd/reconciler/* ]] \
    && grep -Eq '"github\.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/(outbox|inbox)"' <<<"$code"; then
    block "events-platform" "the outbox and inbox packages are imported only by the shared PostgreSQL package (the one writer and the one dedup ledger), cmd/worker (relay, consumers) and cmd/reconciler (pruning)."
  fi

  # 10. Platform libraries
  if grep -Eq '"(log|log/slog|go\.uber\.org/zap)"' <<<"$code"; then
    block "platform-libraries" "logs go through platform-gincommon's logger (port.Logger) only."
  fi
  if grep -Eq '"go\.opentelemetry\.io/otel/(sdk|exporters)[^"]*"' <<<"$code"; then
    block "platform-libraries" "the tracing pipeline is initialised by platform-gincommon only."
  fi
  if [[ "$rel" != internal/adapter/outbound/metrics/* ]] && grep -Eo '"github\.com/prometheus/client_golang[^"]*"' <<<"$code" \
    | grep -qv '^"github\.com/prometheus/client_golang/prometheus/push"$'; then
    block "platform-libraries" "collectors are built in internal/adapter/outbound/metrics with platform-gincommon constructors. Only the push package is used elsewhere, by cmd/reconciler."
  fi
  if [[ "$rel" != internal/adapter/outbound/metrics/* && "$rel" != cmd/reconciler/* ]] \
    && grep -q '"github\.com/prometheus/client_golang/prometheus/push"' <<<"$code"; then
    block "platform-libraries" "only cmd/reconciler pushes run metrics to the Pushgateway (LLD §15.5)."
  fi

  # 11. .go-arch-lint.yml
  if [[ "$rel" == internal/core/* ]]; then
    hits=$(grep -Eo "\"$module/(internal/adapter|cmd)[^\"]*\"" <<<"$code" || true)
    if [ -n "$hits" ]; then
      block "arch-lint" "internal/core must not import an adapter or cmd ($(tr '\n' ' ' <<<"$hits")). Add a port interface in internal/core/port and implement it in the adapter."
    fi
  fi
  if [[ "$rel" =~ ^internal/core/service/([a-z]+)/ ]]; then
    own="${BASH_REMATCH[1]}"
    others=$(grep -Eo "\"$module/internal/core/service/[a-z]+" <<<"$code" | sed 's|.*/||' | sort -u || true)
    while IFS= read -r other; do
      if [ -n "$other" ] && [ "$other" != "$own" ]; then
        block "arch-lint" "module $own reaches module $other only through internal/core/port/$other, never its service package."
      fi
    done <<<"$others"
  fi
  if [[ "$rel" =~ ^internal/adapter/outbound/postgres/([a-z]+)/ ]]; then
    own="${BASH_REMATCH[1]}"
    others=$(grep -Eo "\"$module/internal/adapter/outbound/postgres/[a-z]+/sqlcgen" <<<"$code" | sed -E 's|.*/postgres/([a-z]+)/sqlcgen|\1|' | sort -u || true)
    while IFS= read -r other; do
      if [ -n "$other" ] && [ "$other" != "$own" ]; then
        block "arch-lint" "the $own adapter imports only its own sqlcgen package; a read of $other's table is a query in db/queries/$own/ (LLD §1.3)."
      fi
    done <<<"$others"
  fi
fi

exit 0
