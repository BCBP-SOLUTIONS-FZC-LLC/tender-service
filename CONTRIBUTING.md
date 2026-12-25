# Contributing

## Prerequisites

| Tool | Version | Used by |
| :--- | :--- | :--- |
| Go | 1.27.5 (the `go` directive of `go.mod`) | Every build and test |
| Docker | Recent, with Compose; logged in to `ghcr.io` with a token that has `read:packages` | `make docker-up`, the database, integration and end-to-end tests (the PAdES augmenter image is private, linux/amd64 only and runs emulated on Apple Silicon) |
| sqlc | 1.31.1 | `make sqlc`, `make sqlc-check` |
| promtool | Prometheus 3.x | `make alerts-check` |
| helm, kubeconform | Installed by `make helm-check` when missing | `make helm-check` |
| A token with read access to the organisation's private repositories | | The platform libraries ([README](README.md#private-module-access)) |

`golangci-lint` and `mockgen` run as Go tool dependencies (`go tool ...`), so `go.mod` pins their versions.

## Development setup

```sh
make setup       # .env from .env-example, and the git hooks
make docker-up   # local dependencies, with the test PKI and the PAdES augmenter
make dev-secrets # secret files under .secrets/
make run         # migrate, then start the API
```

The pre-commit hook runs `fmt-check`, `vet` and `lint`. The pre-push hook runs `platform-guards`, `test-unit` and `arch-lint`.

## Project layout

The layout is in [README.md](README.md#project-layout), and the layers and module boundaries are in [ARCHITECTURE.md](ARCHITECTURE.md) and [docs/architecture/README.md](docs/architecture/README.md).

## Extending the service

### Design first

Every change implements a section of the LLD ([docs/lld/tender_service.md](docs/lld/tender_service.md)). The LLD is not edited by hand here: a design change comes as a new LLD version. When the LLD is silent or contradicts itself, raise the question with the design owners and note the choice the code makes in the pull request.

### A route

1. Find the operation in `api/openapi.yaml`, with its method, path, schemas, statuses and `x-fresh-auth` marking.
2. Write the handler in the module's package, `internal/adapter/inbound/http/<module>/`, with the shared helpers of `internal/adapter/inbound/http` (`ReadBody`, `DecodeJSON`, `CheckText`, `IdempotencyKey`, `ParseLimit`, `DecodeCursor`).
3. Write the use case in `internal/core/service/<module>/`. A command runs in one `port.Transactor` call that writes the change, appends the evidence entry and enqueues the event, and honours `Idempotency-Key`.
4. Add the route to the module's `Routes` with its phase, its fresh-authentication flag and, for an internal route, its callers. The router refuses a route that is not an OpenAPI operation, and the module's `routes_test.go` checks the phase and fresh-authentication flags against the spec.

### An error code

Error codes come from LLD Appendix A. A new code is added to the LLD first, then to `internal/core/domain/errcode` and to the `errorCode` values of `api/openapi.yaml`. The catalogue test compares the code list with the LLD.

### An event

1. The event is a message of `api/asyncapi.yaml`: the `tender/events` channel for a produced event, or its queue's channel for a consumed one.
2. A produced event is enqueued through `port.Outbox` inside the transaction of its state change, ordered by the Tender id.
3. A consumed event's handler claims the envelope id in the inbox in the same transaction as its writes.
4. The worker embeds the payload schema (`make extract-schemas`). `schema-registry.yml` registers it when the change reaches `main`, and the worker stops at start while the registry lacks it (`make schema-verify`).

### A migration or a query

1. Until the first deployment, change `000001_initial.up.sql` and its `.down.sql` in `db/migrations/`, and recreate the local database (`docker compose down -v`). From the first deployment on, add the next numbered pair `NNNNNN_<name>.up.sql` and `.down.sql`; a migration already on `main` is then never edited.
2. A tenant-scoped table enables and forces row-level security on `app.tenant_id` (LLD §3.2).
3. Put queries in `db/queries/<module>/` and run `make sqlc`. Commit the regenerated `sqlcgen` package.
4. Add a test in `test/postgres` for the policy, trigger or query.

### A port

Add the interface to `internal/core/port/` (shared) or `internal/core/port/<module>/`, implement it in an adapter, and run `make mocks`. Commit the regenerated mocks.

### A peer client

An outbound client records `platform_dependency_request_seconds` with its `dependency` value from LLD §13.1, propagates the trace context, and sets the identity headers of LLD §16.1.1. Its calls run outside every transaction. It is built with `peer.WithMetrics`, and a refusal that no mapping covers goes through `Unmapped`, which answers 500 `INTERNAL_ERROR` and counts it (LLD §16.1.5 rule 4). A cached read goes through `port.Lookup` and records the cache counter for its family (LLD §11.1 rule 8).

### A metric or an alert

A metric is built in `internal/adapter/outbound/metrics` with a gincommon constructor and listed in `docs/observability/metric-registry.md`. An alert is added to the rule file in `deploy/helm/tender-service/files/`, with its promtool test, and listed in `docs/runbooks.md`.

### A CronJob or a loop

A CronJob is a row of the job table in `cmd/reconciler/main.go`, with its phase, and a CronJob entry in the chart's values. A loop runs in the worker and exports its heartbeat (LLD §15.4, §13.5). Work left for a later run is reported with `port.ItemResult`, so the run counts as a failure and the staleness alert sees it. A job that calls a peer is named in that peer's `workloads` in `mesh.peers`.

## Testing requirements

- Tests come first.
- Unit tests sit beside the code and need no Docker (`make test-unit`).
- A test file is named after the one source file it tests, in the same package: `stages.go` → `stages_test.go`. No names from work items or tickets, no `_internal_test` split, and no test file without a matching source file. A test too large for its file means the source file should be split.
- A database test file is named after the source file it exercises: `test/postgres/<module>_<source>_integration_test.go`.
- Database behaviour, row-level security and triggers are tested in `test/postgres` with the `integration` tag against PostgreSQL 19 (`make test-postgres`).
- An end-to-end test file is named `test/e2e/<module>_<source>_e2e_test.go` after a source file, with the `e2e` tag (`make test-e2e`). It drives the built binaries through their HTTP API, the queues and the reconciler jobs; peers are fakes in the test.
- A new route gets its main path and main refusals in the Hurl suite (`test/hurl/<module>/`, `make hurl`), and any peer call it makes a WireMock mapping in `test/stubs/<peer>/`, unless the blackbox stack runs that peer from its image (Catalog Admin, Org & Membership). A route goes in the folder of its module (`test/hurl/<module>/`), a phase 2 route in `test/hurl/phase2/` and a phase 3 route in `test/hurl/phase3/`; `make hurl` runs them all. A route of a phase later than the deployed one is not served and has no Hurl case. `make hurl-coverage` shows the deployed operations the suite does not call.
- `make schemathesis` fuzzes the deployed operations of `api/openapi.yaml`. A server error or a schema violation it finds is fixed in the code, test first; a difference between the code and the spec or the LLD is raised with the design owners and recorded, with its reason, in `test/schemathesis/baseline.json`. A create route that returns an id gets an OpenAPI link to the routes that read it.
- Every package under `internal/` holds 95% coverage, generated code and mocks excepted. `make test-ci` then `make cover-check-pkg` checks it. The threshold is not lowered.
- `make test-ci` splits the database tier into `POSTGRES_SHARDS` processes (default 4). A failing line carries its shard, `[postgres 2/4]`; `.github/scripts/test-postgres-shard.sh --list 2 4` lists that shard's tests, and `.github/scripts/test-postgres-shard.sh 2 4 out.cov` re-runs it.
- A test runs clean under the race detector.
- A test is deterministic: no `time.Sleep`, no `os.Setenv` (use `t.Setenv`), no fixed port, no assertion that compares the host clock with a time the database or another clock set, and no assertion that depends on map order. `check-test-rules.sh` scans for the first four.
- A new or changed test passes five repeats, with the race detector for a unit test. `make test-stable` repeats the changed Test functions since `origin/main` (the whole package when a helper or `TestMain` changed); it runs on its own, once after a large piece of work, and neither `make ci-local` nor CI runs it. `make test-stable-full` repeats every changed package whole with the race detector on every tier, before a release.

## Linting

| Check | Command |
| :--- | :--- |
| Format | `make fmt-check` (`make fmt` to fix) |
| Vet, with and without the test tags | `make vet` |
| golangci-lint, with and without the test tags | `make lint` |
| Layers and module boundaries | `make arch-lint` |
| Query code drift | `make sqlc-check` |
| Mock drift | `make mocks-check` |
| Vulnerabilities | `make vuln-check` |
| Alert rules | `make alerts-check` |
| Helm chart | `make helm-check` |
| Workflows | `actionlint` |

## Guardrails and forbidden patterns

CI's quality job runs these scans directly. Each prints the file and line of a violation.

| Script | Forbids |
| :--- | :--- |
| `.github/scripts/check-database-access.sh` | `database/sql` and other drivers; pgx or pgcommon outside the PostgreSQL adapter and `cmd/`; pools outside `pool.go`; transactions outside `tx.go`; migrations outside `migrate.go` |
| `.github/scripts/check-forbidden-events-bypass.sh` | The AWS SNS or SQS client; a hand-built `events.Envelope`; SQL on `processed_events` |
| `.github/scripts/check-events-platform.sh` | `platform-events` in `internal/core`; the outbox or inbox package outside the shared PostgreSQL package, `cmd/worker` and `cmd/reconciler` |
| `.github/scripts/check-outbox-access.sh` | SQL that writes `outbox_events` or `outbox_dead_letters` |
| `.github/scripts/check-metric-naming.sh` | `prometheus.New*` outside the metrics adapter; service metric names, suffixes and labels outside LLD §13.1 |
| `.github/scripts/check-test-rules.sh` | In a `*_test.go` file: `time.Sleep`; `os.Setenv`, `os.Unsetenv`, `os.Clearenv`; a fixed port in a listen or dial address; an assertion that compares a value with `time.Now()`, `time.Since` or `time.Until`; a test file with no source file of its name beside it, an `_internal_test.go` file, and a `test/postgres` or `test/integration` file not named `<module>_<source>_integration_test.go` after a source file |
| `.github/scripts/check-go-mod.sh` | A `replace` directive in `go.mod` |
| `.github/scripts/check-doc-headings.sh` | A heading under `docs/` that ends with `?` or starts with What, When, How, Who, Why or Which |
| `.github/scripts/check-image-pins.sh` | A Dockerfile `FROM`, compose `image:` or testcontainers image without an exact tag and digest, or missing from `.docker-digests` |

`make platform-guards` runs all of them. Each script lists its limits in its header: the test-rule scan reads one line at a time, so a clock read stored in a variable and compared on a later line is not caught.

Also forbidden, and caught by `.golangci.yml`, `.go-arch-lint.yml` or the quality job:

- the `platform-audit` library, and any logger other than the platform one;
- a session-level `SET app.tenant_id`;
- in a test, `time.Sleep`, `os.Unsetenv`, `os.Clearenv` (`forbidigo`) and `os.Setenv` (`usetesting`);
- a module importing another module's service or `sqlcgen` package;
- an unpinned `FROM` in the Dockerfile.

`.claude/hooks/guard-invariants.sh` blocks the same patterns when Claude Code edits a file, apart from the test-file layout and host-clock rules, which need the whole tree.

## Documentation update checklist

| Change | Update |
| :--- | :--- |
| Route | `api/openapi.yaml`, the route table, the Hurl suite and its stubs, `CHANGELOG.md` |
| Error code | LLD Appendix A, `errcode`, `api/openapi.yaml` |
| Event | `api/asyncapi.yaml`, the schemas from `make extract-schemas`, `CHANGELOG.md` |
| Environment variable | `internal/config`, `.env-example`, the Helm values, the README variable groups |
| Migration | `CHANGELOG.md`; the LLD's table section if the design changed |
| Metric | `docs/observability/metric-registry.md` |
| Alert | The rule files in `deploy/helm/tender-service/files/`, `docs/runbooks.md` |
| Package or binary | `ARCHITECTURE.md`, `docs/architecture/README.md`, `.claude/key-files.md` |
| Makefile target | `make help`, the README tables |
| Convention | This file, `.claude/CLAUDE.md` |

## Branch naming

`<type>/<short-description>`, with the types of the commit style below: `feat/lifecycle-assessing-move`, `fix/evidence-chain-lock`. One work item per branch.

## Pull request checklist

The [pull request template](.github/pull_request_template.md) holds the checklist. In short:

- `make check` passes, and `make test-postgres` when the database is involved;
- the platform guards pass;
- the event schemas validate (`make schema-validate`);
- `CHANGELOG.md` has an entry under `Unreleased` for a change under `cmd/`, `internal/`, `db/`, `api/` or `deploy/` (the quality job enforces it).

## Commit style

[Conventional Commits](https://www.conventionalcommits.org/): `<type>(<scope>): <summary>`, for example `feat(lifecycle): move a Tender to Assessing` or `fix(db): force row-level security on handover`. The scope is a module, `db`, `http`, `config`, `ci` or `docs`.

## Releases and deployment

- A release is a tag `vMAJOR.MINOR.PATCH` on `main`, chosen under [VERSIONING.md](VERSIONING.md).
- Before tagging, move the `Unreleased` entries of `CHANGELOG.md` under a heading for the version. The release fails when the tag has no section.
- The release workflow runs both validation workflows, checks that every produced event schema is registered, then pushes, scans, signs and attests the image and creates the GitHub Release.
- Deployment is the Helm chart in `deploy/helm/tender-service`, described in LLD §17.
