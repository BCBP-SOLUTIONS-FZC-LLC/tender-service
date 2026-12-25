# tender-service

The Go service at the centre of the Tender subsystem. It holds each Tender from receipt to its final state, the documents and Key Tender Information, the bid's Deliverables and their review, the sealed decisions and artifacts, the procurement registers and the commercial records, with one evidence chain per Tender. Its design is the Tender Service LLD in [docs/lld/tender_service.md](docs/lld/tender_service.md).

## Mental model

- A **Tender** moves through the states of LLD §2.1. Each move is one database transaction that also appends an evidence entry and enqueues an event.
- A Tender's bid work runs in **Stages**, each bound to a workflow of the Workflow Engine (LLD §2.2).
- Every write appends to the Tender's **evidence chain**, a hash chain that integrity jobs verify (LLD §2.16, §10.5).
- **Events** leave through the transactional outbox and reach consumers through the `tender-events` SNS topic. Inbound events arrive on SQS queues and are deduplicated in the inbox (LLD §6).
- **Tenants** are isolated by row-level security on every tenant-scoped table (LLD §3.2).
- The service ships in **release phases** (LLD §1.3). A build serves the routes, jobs and peers of its phase and earlier phases.

## Why this service exists

A bid passes through many hands and several services. The Tender Service is the one record of what happened to each Tender, who did it and in what order, with sealed artifacts and an evidence chain that a tenant can rely on in a dispute. It keeps the lifecycle, the documents, the authoring and the sealing in one transaction boundary, so a state change and its evidence never diverge (Tender HLD §4.2).

## Contents

- [Private module access](#private-module-access)
- [Quick start](#quick-start)
- [Local development](#local-development)
- [Project layout](#project-layout)
- [Architecture](#architecture)
- [API overview](#api-overview)
- [Input validation](#input-validation)
- [Errors](#errors)
- [Integrating with other services](#integrating-with-other-services)
- [Configuration](#configuration)
- [Environment variables](#environment-variables)
- [Cross-service dependencies](#cross-service-dependencies)
- [Docker](#docker)
- [Deployment](#deployment)
- [Observability](#observability)
- [Security](#security)
- [Testing](#testing)
- [CI](#ci)
- [Versioning and releases](#versioning-and-releases)
- [Out of scope](#out-of-scope)
- [Contributing](#contributing)
- [License / ownership](#license--ownership)
- [See also](#see-also)

## Private Module Access

The platform libraries (`platform-gincommon`, `platform-pgcommon`, `platform-events`, `platform-sealing`) are private modules of the `BCBP-SOLUTIONS-FZC-LLC` organisation. The Makefile exports `GOPRIVATE` and `GONOSUMDB` for them. Git needs a token with read access to the organisation's repositories:

```sh
git config --global url."https://x-access-token:${GO_PRIVATE_TOKEN}@github.com/".insteadOf "https://github.com/"
```

The Docker build reads the same token as the build secret `go_private_token`. CI reads it from the `GO_PRIVATE_TOKEN` secret.

## Quick start

Needs Go 1.27 or later, Docker logged in to `ghcr.io` (`docker login ghcr.io` with a token that has `read:packages`, for the private PAdES augmenter image), and `sqlc` 1.31.1 (the version that generated the committed query code).

```sh
make setup       # copy .env-example to .env and install the git hooks
make docker-up   # PostgreSQL 19, PgBouncer, Valkey, the AWS emulator, MinIO, OpenBao, the test PKI, the timestamp server, the PAdES augmenter, the Pushgateway
make dev-secrets # write the secret files under .secrets/ that .env points at
make run         # apply the migrations, then start the API on port 8080
```

`curl localhost:8080/readyz` answers once the database is reachable.

## Local development

| Task | Command |
| :--- | :--- |
| Before a commit | `make check`: format, vet, lint, architecture lint, sqlc drift, unit tests |
| Database tests | `make test-postgres` (Docker) |
| Full CI gate | `make ci` |
| Before a push | `make ci-local`: the CI gate plus module verify, workflow lint, govulncheck, the end-to-end, Hurl and Schemathesis suites, metrics lint, Helm, schemas, the image Trivy scan and smoke tests |
| Build the test PKI the local and blackbox stacks mount | `make pkisrv` (`make docker-up` runs it first) |
| Build the Document Scan Service stub those stacks mount | `make scanstub` (`make docker-up` runs it first) |
| Regenerate query code | `make sqlc` |
| Regenerate port mocks | `make mocks` |
| Apply migrations only | `make migrate` |
| Stop the stack | `make docker-down` |
| Every target | `make help` |

- The git hooks run `fmt-check`, `vet` and `lint` before a commit, and `platform-guards`, `test-unit` and `arch-lint` before a push.
- `.env` is loaded by the Makefile, so no value in it may contain `$`.
- The worker and the reconciler run with `go run ./cmd/worker` and `go run ./cmd/reconciler --job <name>` after loading `.env`.
- The full stack with the peer services and cross-service Hurl flows is the `tender-local-stack` repository.

## Project layout

```
cmd/server/        the API (Deployment tender-service)
cmd/worker/        loops, consumers, outbox relay, gauges (Deployment tender-worker)
cmd/reconciler/    one CronJob run per invocation, --job <name>
cmd/migrate/       the migration Job
cmd/internal/      start-up and shutdown shared by the binaries
internal/config/   every variable of LLD §17.7 except the sealing ones, which the platform-sealing library reads at start (cmd/internal/storage)
internal/core/     domain, ports and services, per module
internal/adapter/  inbound HTTP per module and worker loops; outbound PostgreSQL per module, cache and peer clients
api/               openapi.yaml and asyncapi.yaml
db/                migrations and sqlc queries per module
deploy/helm/       the chart, with the alert rules in files/
docs/lld/          the LLD
docs/architecture/ workloads, modules and boundaries
docs/observability/ metric registry and runbooks
test/postgres/     database tests on PostgreSQL 19
test/integration/  adapter tests against MinIO and Valkey
test/e2e/          end-to-end flows over the built binaries
test/hurl/         Hurl suite against the blackbox stack
test/stubs/        WireMock mappings of the peers that do not run from their image
test/peers/        Databases and rows of the real peers of the blackbox stack
test/schemathesis/ Schemathesis run script, hooks and baseline
```

## Architecture

The service is one module with four binaries and six modules: Lifecycle (with the evidence log), Documents, Authoring, Sealing, Procurement and Commercial. Each module follows the same ports-and-adapters layout, and a module reaches another only through its ports. `.go-arch-lint.yml` enforces the boundaries.

- [ARCHITECTURE.md](ARCHITECTURE.md): binaries, layout, shared packages, test tiers
- [docs/architecture/README.md](docs/architecture/README.md): workloads of LLD §17.6, modules and phases of LLD §1.3

## API overview

`api/openapi.yaml` holds 212 operations on 171 paths.

| Class | Prefix | Caller | Identity |
| :--- | :--- | :--- | :--- |
| User routes | `/api/v1` | The gateway, for a person | `x-user-id`, `x-tenant-id`, `x-tenant-roles` and the claims headers of LLD §5.1.1 |
| Internal routes | `/api/v1/internal` | Other services over the mesh | The system caller (`iam-system`) and an admitted mesh principal (LLD §12.9) |
| Probes | `/healthz`, `/readyz` | Kubernetes | None |
| Metrics | `/metrics` on port 9090 | Prometheus | None |

- Each route names its release phase. A route of a later phase than the build's is absent.
- Every reconciler job of release phases 1 and 2 is built. A CronJob whose logic is not built exits with `job is not built` ([cmd/reconciler/main.go](cmd/reconciler/main.go)).
- Six routes require a recent sign-in through `x-auth-time`, the six of LLD §12.8: rejection, decision creation, decision approval and Deliverable approval in release phase 1, and the erasure request and the subject access request in release phase 2.
- Each module lists its routes in `internal/adapter/inbound/http/<module>/`, and [cmd/server/wire.go](cmd/server/wire.go) joins the lists. All 146 release phase 1 routes are built: Lifecycle 39, Documents 19, Authoring and Review 49, Sealing and Decisions 25 and Commercial Records 14. Of release phase 2, 57 routes are built: Procurement and Registers 12, Commercial Records 29 (invitations 6, securities 6, pricing hand-offs 6, the outcome read 1, joint-venture partners 4, Client Packaging 6), Lifecycle 11 (privacy requests 5, tenant export 4, the key destructions read 1, the internal reporting export 1), Documents 3 (tenant-level upload URLs, recording and the internal version read), library promotion in Authoring and Review, and the Package issue in Sealing and Decisions; they are served. Of release phase 3, the 9 mail handover routes are built (held list, detail, decision, reopening, the three link routes, and the intake's delivery and upload slots); `config.DeployedPhase` is 3.

## Input validation

- A JSON body must be `application/json` and at most 1 MB (LLD §12.10). An unknown field, a second JSON value or trailing data is refused.
- Text fields must be valid UTF-8 with no NUL or control character, within each field's length.
- Identity headers are checked before the platform library's protected chain, so a refusal carries the codes of LLD §12.4.
- An internal route refuses a request whose `x-tenant-id` differs from the tenant in its path.
- `Idempotency-Key` holds at most 255 characters (LLD §10.3).

The checks are in [request.go](internal/adapter/inbound/http/request.go) and [identity.go](internal/adapter/inbound/http/identity.go).

## Errors

Every error is an RFC 9457 problem built by the platform HTTP library.

- The type URI is `https://errors.company.com/tender/<code>`, with the code in lower case and `-` for `_`.
- The catalogue holds 273 codes, one per row of LLD Appendix A, in [internal/core/domain/errcode](internal/core/domain/errcode). A test checks the catalogue against the LLD.
- A validation failure lists each field in `validationErrors`.
- A `500` carries no detail and no extension member.
- A `429`, and a `503` that carries a retry interval, set `Retry-After`.

## Integrating with other services

- **Events out.** The service publishes to the `tender-events` SNS topic through the outbox and its relay, ordered per Tender. Payloads are in `api/asyncapi.yaml` and are registered in the `tender-events` Glue schema registry. The outbox stores plain JSON; the relay frames each payload with the 18-byte Glue header of its schema version and names that version in `dataschema` ([internal/adapter/outbound/eventbus](internal/adapter/outbound/eventbus)). The worker looks up the version of every produced event type once, by the schema definition it embeds, when it starts, and stops with the type named when the registry does not hold it. The registry must therefore hold the release's schemas before the worker starts (`make schema-verify` checks it), and the worker's IAM role needs `glue:GetSchemaByDefinition` on the registry and its schemas, with the Glue endpoint reachable as SNS is.
- **Events in.** The worker consumes the SQS queues of LLD §6.3.1 (Workflow Engine, Org & Membership, the LLM subsystem, Entitlements, service accounts, Domain Profile, Company Records, the Document Scan Service's verdicts on `documentscan-tender-q`, and the membership events `TenantStateChanged` and `TenantMembershipsPurged`, which move a departing tenant's record). Each message is claimed once in the inbox, and one dispatcher runs every module's handlers for a message in that transaction. A handler may add an after step that runs once a new claim has committed ([internal/adapter/inbound/consumer](internal/adapter/inbound/consumer)).
- **Internal routes.** A service calls `/api/v1/internal` over the mesh as the system caller. Each route names its admitted callers in the route table and in the chart's authorization policy.

## Configuration

Configuration comes from environment variables, read and validated per workload by [internal/config](internal/config). Secrets come from mounted files named by `*_FILE` variables (LLD §17.8). A missing required variable stops the process at start with an error that names it. `config.DeployedPhase` is a build constant and is 3: the settings of release phases 1 to 3 are required, and the routes, jobs and queues of all three are served.

## Environment variables

[.env-example](.env-example) lists every variable a local run needs, grouped and commented. LLD §17.7 is the full reference with defaults. [internal/config](internal/config) reads every variable of it except the sealing ones (`TRANSIT_SEALING_*`, `TSA_*`, `SEALING_*`, `AUGMENTER_*`), which the platform-sealing library reads at start ([cmd/internal/storage](cmd/internal/storage)).

| Group | Examples |
| :--- | :--- |
| Process and telemetry | `APP_ENV`, `SERVICE_NAME`, `OBSERVABILITY_DOMAIN`, `HTTP_PORT`, `METRICS_PORT`, `LOG_LEVEL`, `OTEL_EXPORTER_OTLP_ENDPOINT` |
| Database | `DATABASE_URL_FILE`, `LOOP_DATABASE_URL_FILE`, `SYSTEM_DATABASE_URL_FILE`, `OUTBOX_RELAY_DATABASE_URL_FILE`, `MIGRATION_DATABASE_URL_FILE`, `PG_BOUNCER_MODE` |
| Cache | `VALKEY_ADDR`, `VALKEY_PASSWORD_FILE` |
| Events | `TENDER_EVENTS_TOPIC_ARN`, `SCHEMA_REGISTRY_NAME`, `QUEUE_URL_*` |
| Object storage | `DOCUMENT_BUCKET`, `ARTIFACT_BUCKET`, and optionally `REPLICA_REGION`, `REPLICA_DOCUMENT_BUCKET`, `REPLICA_ARTIFACT_BUCKET` (all three or none) |
| Keys and timestamps | `OPENBAO_ADDR` (https outside a local environment), `OPENBAO_AUTH_ROLE`, `OPENBAO_DEPARTURE_AUTH_ROLE` (default `tender-departure`, the key destroyer's role), `OPENBAO_CA_FILE`, `OPENBAO_TOKEN_FILE`, `TRANSIT_MOUNT`, platform-encryption's `TRANSIT_ERASURE_KEY_TEMPLATE`, `TRANSIT_DOCUMENT_KEY_TEMPLATE`, `ENCRYPTION_TRANSIT_TIMEOUT`, `ENCRYPTION_TRANSIT_RETRIES`, `ENCRYPTION_PROBE_TENANT_ID` (optional, Platform's probe tenant for the `/readyz` key check and for confirming an absent key at departure), and the platform-sealing library's own `TRANSIT_SEALING_KEY_TEMPLATE`, `TRANSIT_SEALING_CHAIN_PATH_TEMPLATE`, `TSA_URL`, `TSA_POLICY_OID`, `TSA_TRUST_BUNDLE_ROOTS_FILE`, `SEALING_TRUST_BUNDLE_ROOTS_FILE`, `AUGMENTER_URL` (see the library's ARCHITECTURE.md for the rest) |
| Peers | `<PEER>_BASE_URL`, such as `WORKFLOW_EXECUTION_BASE_URL` and `TENDER_ACL_BASE_URL`; from release phase 2, which this build serves, `COMPANY_RECORDS_BASE_URL`, `TENDER_REPORTING_BASE_URL`, `CONVERTER_BASE_URL` (reconciler) and `RENDERER_BASE_URL` (API and reconciler), with `CALLER_COMPANY_RECORDS` and `CALLER_TENDER_REPORTING` for the API; `DOCUMENT_SCAN_BASE_URL` for the worker (the Document Scan Service; `DOCUMENT_SCAN_TIMEOUT`, 2s by default); from release phase 3, `CALLER_MAIL_INTAKE` for the API, and `EMAIL_INGESTION_BASE_URL` (the Email Intake Service), which is optional; `AUDIT_LOG_BASE_URL` is optional and only the `restore_reconciliation` job requires it |
| Malware scan | `SCAN_STATUS_AFTER` (5m, the wait before the status route is read and between reads), `SCAN_ATTEMPT_TIMEOUT` (60m, the end of an attempt with no answer), `SCAN_MAX_ATTEMPTS` (5, then the file is quarantined with `engine_error`) |
| Tenant departure | `TENANT_EXPORT_LINK_BASE_URL` (the page of the emailed export link, an absolute https URL, required by the API) and `TENANT_EXPORT_WINDOW` (how long the link lasts, 720h by default, above zero) |

## Cross-service dependencies

| Dependency | Used for | LLD |
| :--- | :--- | :--- |
| PostgreSQL 19 through PgBouncer | Every table, the outbox and the inbox | §3, §17.1.2 |
| Valkey | Caches and rate-limit counters | §11 |
| SNS, SQS and the Glue schema registry | Events out and in; the registry gives the worker the schema version of each produced event at its start | §6, §17.1.3 |
| S3 with object lock | Documents and sealed artifacts | §16.15 |
| OpenBao transit engine | Erasure, document and sealing keys, through platform-encryption and platform-sealing | §16.16 |
| RFC 3161 timestamp service | Timestamps on sealed artifacts | §16.17 |
| PAdES augmenter (`platform-pades-augmenter`) | Revocation evidence added to a sealed PDF (PAdES-B-LT), called by the API only | §16.17 |
| Workflow Engine | Stage workflows, tasks and approvals | §16.2 |
| Tender ACL Service | Grants on restricted Tenders | §16.3 |
| IAM Audit Log | The tenant entry read of the `restore_reconciliation` job, which replays restrictions and erasure requests after a restore (`AUDIT_LOG_BASE_URL`, required by that job only) | §16.8, §20.6 |
| IAM: Org & Membership, User Profile, Token Service, Catalog, Entitlements, Delegation | Departments, signatures, tokens, plans, delegations | §16.4 to §16.9, §16.18 |
| Document Scan Service | The malware verdict of every stored file; a file is not opened until it is clean | §16.14, §7.2.22 |
| Email Intake Service | Delivers mail handovers, and deletes a departed tenant's mail records, from release phase 3 | §16.14, §19.6 |
| LLM subsystem | Retrieval, generation and ingestion | §16.10, §16.11 |
| Domain Profile Service | The tenant's domain profile, the files of its Word templates, and the delete of its overrides at departure | §16.12 |
| Converter (Gotenberg) | PDF and PDF/A conversion for Client Packaging, from release phase 2 | §7.4.26, §12.11 |
| Renderer (Gotenberg) | PDF of a Deliverable filled into the company's Word template | §7.4.10, §12.11 |
| Company Records and Tender Reporting services | Phase 2 copies, library promotion, the tenant document version read, the reporting export, the tenant data delete at departure and, from phase 3, the match of a mail's sender to a client | §16.19, §16.20 |

Readiness depends on the database only. A peer outage degrades the routes that need that peer (LLD §16.1.5).

## Docker

- [Dockerfile](Dockerfile) builds one image holding `/server`, `/worker`, `/reconciler` and `/migrate`, on a distroless base. Every image the repository runs (the Dockerfile bases, the compose services and the testcontainers images) is pinned by exact tag and digest and listed in `.docker-digests`; `check-image-pins.sh` fails otherwise.
- The build needs the secret `go_private_token`: `docker build --secret id=go_private_token,src=<token-file> .`
- [docker-compose.yml](docker-compose.yml) runs the local dependencies only. The service runs on the host. Host ports are offset so the IAM stacks can run beside it: PostgreSQL 5442, PgBouncer 6442, Valkey 6382, the AWS emulator 4568, MinIO 9002, OpenBao 8202, the timestamp server 3004, the PAdES augmenter 3005, the test PKI 8091, the Document Scan Service stub 8096, the Pushgateway 9092. The `scanstub` container runs `test/e2e/scanstub`: it reads the stored object, chooses its verdict from the content (the EICAR test file is `infected`; a file starting `SCAN-STUB:` picks the other answers, as the document scan contract lists), publishes to `documentscan-events`, and answers `503` while `PUT /control/unavailable` holds `{"unavailable":true}`. `make docker-up` first builds `build/pkisrv`, the test PKI of `test/e2e/pkisrv`, which the `pki` container runs; it writes the trust files the service reads (`.env-example`) to `build/pki` at each start, and the timestamp server signs with a key it issues. `openbao-init` creates the dev tenant's keys and has the PKI certify its sealing key, writing the chain to OpenBao KV (`secret/data/tender-sealing/{tenant_id}`), so a PDF seal on the local stack finds it; after a PKI restart (a new root), restart the timestamp server and the augmenter and run `docker compose up openbao-init` again. The `augmenter` is the private `platform-pades-augmenter` image, so `docker login ghcr.io` with a token that has `read:packages` first. The image is `linux/amd64` only: on Apple Silicon it runs emulated, starts in a minute or more, and the stack raises its queue wait to 1500 ms (`AUGMENTER_QUEUE_WAIT`) so a seal does not answer `503 busy`.

## Deployment

- The chart is [deploy/helm/tender-service](deploy/helm/tender-service), with values for `dev`, `staging` and `prod`.
- It deploys the API and worker Deployments, one CronJob per reconciler job, the converter Deployment, Service and NetworkPolicy (a Gotenberg pod only the packaging job reaches, rendered when the `packaging` CronJob is enabled), the renderer with the same three parts (a second Gotenberg pod for the API and the `authoring_runs` job), the migration Job as a pre-install and pre-upgrade hook, the service monitor, the PrometheusRule, network policies and the mesh authorization policies.
- The chart requires a digest-pinned image.
- `make helm-check` lints the chart, validates the rendered manifests for every environment, and checks the peers and the identity of the jobs that call other services.
- Workloads, configuration, migrations and pipeline gates are in LLD §17.

## Observability

- Logs, metrics and traces go through `platform-gincommon`. Metrics are served on port 9090.
- [docs/observability/README.md](docs/observability/README.md) describes the tiers and the checks.
- [docs/observability/metric-registry.md](docs/observability/metric-registry.md) lists every metric, with a Built column that says which series the metrics adapter emits and which belong to a later phase.
- [docs/runbooks.md](docs/runbooks.md) indexes the runbooks by alert.
- The alert rules ship in the chart and are tested with `make alerts-check`.

## Security

- Tenant isolation is row-level security on `app.tenant_id`, set transaction-local by the database library from the verified identity.
- Each pool logs in as its own role and refuses to start when the connected role differs (LLD §17.2 rule 3).
- Secrets are read from mounted files named by the `*_FILE` variables (LLD §17.8).
- The image is scanned by Trivy, signed with Cosign, and carries an SBOM and build provenance.
- Report a vulnerability through [.github/SECURITY.md](.github/SECURITY.md).

## Testing

| Tier | Command | Needs |
| :--- | :--- | :--- |
| Unit | `make test-unit` | Nothing |
| Database | `make test-postgres` | Docker; PostgreSQL 19 through testcontainers |
| Integration | `make test-integration` | Docker |
| End to end | `make test-e2e` | Docker, logged in to `ghcr.io` with a `read:packages` token (private augmenter image) |
| All tiers with coverage, race on unit packages | `make test-ci` | Docker |
| Changed tests, five repeats (race on unit packages) | `make test-stable` | Docker; compares with `origin/main`; run once after a large piece of work, not with every `ci-local` |
| Changed test packages whole, five repeats with race on every tier | `make test-stable-full` | Docker; before a release |
| Blackbox HTTP suite | `make hurl` | Docker and [Hurl](https://hurl.dev) 8: `brew install hurl`, or a release binary from the Hurl GitHub releases |
| Contract fuzzing | `make schemathesis` | Docker and [uv](https://docs.astral.sh/uv/) (`brew install uv`); runs Schemathesis 4.33.2 through `uvx` |

- Unit tests sit beside the code. The database tests are in `test/postgres` with the `integration` tag.
- The end-to-end suite in `test/e2e` (tag `e2e`) builds the server, worker, reconciler and migrate binaries, runs them as child processes against PostgreSQL, Valkey, MinIO, OpenBao, Floci, the test PKI, the timestamp server (signing with a key the PKI issues) and the real augmenter in containers, and answers for every peer with in-test fakes. Each tenant's sealing certificate comes from the test PKI, and the approval flow checks the stored PDF offline with the library's `pades.Verifier` and asserts PAdES-B-LT. The augmenter image is private: log in to `ghcr.io` before the first run, and in CI the job's own `GITHUB_TOKEN` does it. It walks one flow per module and one Tender from creation to Won, then purge and restore.
- `make blackbox` starts the blackbox stack: the compose dependencies under their own project and ports (`docker-compose.blackbox.yml`), the real Catalog Admin and Org & Membership from their published images (private: log in to `ghcr.io` with a token that has `read:packages`; `scripts/blackbox.sh tenant <id>` creates a tenant in them), WireMock answering for the other peers from `test/stubs/<peer>/`, the test PKI, timestamp server and augmenter, the Document Scan Service stub (`make blackbox` builds `build/pkisrv` and `build/scanstub` first; the PKI files are under `build/blackbox/pki`), and the server and worker binaries at `BLACKBOX_URL` (default `http://localhost:28080`). It stays up until `make blackbox-down`. `make hurl` starts it when it is down, runs `test/hurl` and writes a JUnit report to `build/hurl/`. `make hurl-coverage` counts the deployed operations the suite calls.
- `make schemathesis` runs the examples, coverage, fuzzing and stateful phases over the deployed operations of `api/openapi.yaml` against the same stack, with the seed, one worker and the expected statuses of `schemathesis.toml`, and writes a JUnit report to `build/schemathesis/`. `test/schemathesis/baseline.json` holds the failures recorded as findings, each with its reason; any other failure fails the run.
- Every package under `internal/` must reach 95% coverage, generated code excepted (`make cover-check-pkg`).

## CI

`.github/workflows/ci.yml` runs on every pull request and every push to `main`.

| Job | Runs |
| :--- | :--- |
| Validate / Test | Every test tier with merged coverage (the unit tier with the race detector), the per-package and total coverage gates, the end-to-end tier, the architecture lint. The five-repeat run of the changed tests, Hurl and Schemathesis run locally in `make ci-local` |
| Validate / Quality | Format, tidy, vet, lint, the platform guards, the test-rule, `go.mod` and doc-heading guards, actionlint, sqlc drift, `govulncheck`, Dockerfile pins, alert rules, metrics lint, Helm, event schema validation, the `CHANGELOG.md` entry a code change needs |
| Validate / Dependencies | OWASP Dependency-Check on `go.mod`, failing at CVSS 7; suppressions only in `config/dependency-check-suppressions.xml` |
| Build image | Hadolint, then the image build into the cache |
| Trivy | The image scan, with SARIF upload on `main` |
| Push | On `main` only: push, sign, SBOM and provenance |
| PR summary | One comment with each job's result and the total coverage |

Other workflows: `schema-registry.yml` (registers the event schemas), `schema-prune.yml` (monthly orphan report), `schema-health-quarterly.yml` (lifecycle and version review), `release.yml` (tagged releases).

## Versioning and releases

- The service follows semantic versioning on `api/openapi.yaml` and `api/asyncapi.yaml` ([VERSIONING.md](VERSIONING.md)).
- A tag `vMAJOR.MINOR.PATCH` runs `release.yml`: both validation workflows, the schema registration check, then the signed image and the GitHub Release.
- The release notes are the tag's section of [CHANGELOG.md](CHANGELOG.md), and a tag without a section fails.
- No release has been tagged yet.

## Out of scope

- The Tender HLD and the other Tender services: Company Records, Tender Reporting, Domain Profile.
- Identity and access, which belong to IAM and the gateway.
- Workflow execution, which belongs to the Workflow Engine.
- Reading mailboxes, which belongs to the email intake service (it delivers to the handover routes), and the Notification Service, which reads the Tender through the notification-context route.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md).

## License / ownership

Private and proprietary to BCBP Solutions, with no `LICENSE` file. Code owners are listed in [.github/CODEOWNERS](.github/CODEOWNERS).

## See also

- [docs/lld/tender_service.md](docs/lld/tender_service.md): the design
- [ARCHITECTURE.md](ARCHITECTURE.md), [docs/architecture/README.md](docs/architecture/README.md)
- [docs/observability/README.md](docs/observability/README.md)
- [CHANGELOG.md](CHANGELOG.md), [VERSIONING.md](VERSIONING.md)
