# Architecture

The Tender Service is one Go module with four binaries. Its design is the Tender Service LLD (`docs/lld/tender_service.md`; the version is in its header).

## Binaries

| Binary | Runs as | Does |
| :--- | :--- | :--- |
| `cmd/server` | `tender-service` Deployment | The HTTP API: user routes under `/api/v1`, service-to-service routes under `/api/v1/internal`, probes, and metrics on a separate port |
| `cmd/worker` | `tender-worker` Deployment | Event consumers (including the membership events that move a departing tenant's record), the outbox relay and the loops. The relay frames each payload in the Glue schema registry format, after resolving the schema versions of every produced event at start. It serves probes and metrics only |
| `cmd/reconciler` | One CronJob per job | Runs one named job and exits. The job list and phases are in `cmd/reconciler/main.go`; the phase 2 jobs are `company_copy_resync`, `erasure`, `subject_access`, `departure`, `destruction_reconciler` and `packaging` |
| `cmd/migrate` | The pre-upgrade Job | Applies the events library's outbox and inbox migrations, then the service migrations |

The chart adds two more workloads from one Gotenberg image, kept apart because the converter opens uploaded files and the renderer makes the documents people approve (LLD §12.11 rules 11 and 12). The renderer (`tender-renderer`) converts a Deliverable filled into the company's Word template for the API and the `authoring_runs` job, which find it through `RENDERER_BASE_URL`. The converter is a Gotenberg Deployment and Service (`tender-converter`) that converts a file to PDF or PDF/A for the `packaging` job. A NetworkPolicy admits only that job's pods and allows no egress. It is not a binary of this module, and the packaging job finds it through `CONVERTER_BASE_URL`.

## Modules

The six modules of LLD §1.3 each follow the same hexagonal layout:

```
internal/core/domain/<module>/                 entities, states, legal moves, domain errors
internal/core/port/<module>/                   the module's repository, peer and publisher interfaces
internal/core/service/<module>/                use cases
internal/adapter/inbound/http/<module>/        handlers
internal/adapter/outbound/postgres/<module>/   repositories, with sqlc output in sqlcgen/
```

The modules are `lifecycle` (including the evidence log), `documents`, `authoring`, `sealing`, `procurement` and `commercial`. Every module's release phase 1 routes are built. Release phase 2 adds vendor procurement: Packages, their issue to vendors, proposed vendor issues and the Procurement work list, and the post-bid register in `procurement`; invitations and a vendor's invitation history in `commercial`; vendor selection decisions in `sealing`; and the Package workflow Stages started at the package list approval, which cross from `sealing` to `procurement` through the sealing port (`port/sealing/packages.go`). It also adds, in `commercial`, security records with their deadline passes, pricing hand-offs, the Tender outcome record, the joint-venture partners and Client Packaging (the packaging rules, the package requests and the `packaging` job, which converts through the converter port in `port/commercial`), with the bid cost by category, the internal reporting export, privacy requests (the `erasure` and `subject_access` jobs) and tenant export and departure in `lifecycle`; and, in `sealing`, revised offer decisions and Submissions. Tenant-level documents are in `documents`, and library promotion in `authoring`, which calls the Company Records Service through its own port (`port/authoring/promotion.go`).

Release phase 3 adds the mail handover in `documents` (`service/documents/handover*.go`): the email intake service delivers a mail over the mesh, which is filed as a new Tender for a known contact and held for a person otherwise. A person decides, reopens and resolves the links of held mail, and the `deadline` job expires it. The handover and link rows are written by `lifecycle`'s store, and Company Records is asked who sent a mail through a port of `documents` (LLD §7.1.15 to §7.1.19).

Tenant export and departure runs in `lifecycle`. The worker moves a tenant's departure record on `TenantStateChanged` and `TenantMembershipsPurged`. The `departure` job builds the export in encrypted parts with a signed manifest and then destroys the tenant's data step by step: the deletes at the Domain Profile, Company Records, Tender Reporting and Email Intake services (`adapter/outbound/tenantdelete`), the Tender purges, the object and cache removal and the destruction of the tenant's keys. The `destruction_reconciler` job reports a destroyed key found again. After a database restore the `restore_reconciliation` job reads the tenant's `TenderRestricted`, erasure and key destruction entries from the IAM Audit Log (`adapter/outbound/auditlog`), restricts the Tenders again, files the lost erasure requests and lists the lost applied erasures and the key destructions after the restore point for the operator to run again. It runs under the worker's ServiceAccount, which the Audit Log admits (LLD §16.8, §20.6). The export routes serve the parts to the tenant, to a person with the emailed link, and the link itself to the Notification Service (LLD §5.2.1.12.4, §5.2.1.14, §19.6).

Where a module needs another inside its transaction it calls a port the other implements, wired in `cmd/`: Documents calls Authoring's required-document check and citation notice (`port/documents/hooks.go`), Lifecycle calls Documents' addendum flag and Authoring's Stage Deliverables (`port/lifecycle`, `port/authoring`), and Authoring calls Documents' key-field supply and term check (`port/authoring/documents.go`). From release phase 2, Sealing calls Procurement's Package issue checks, package Stage start and vendor selection (`port/sealing/packages.go`) and the post-bid register's condition item (`port/sealing/responses.go`), Procurement calls Commercial's invitation effects (`port/procurement/packages.go`) and Lifecycle's service Stages (`port/lifecycle/tenders.go`), and Documents calls Procurement's offer arrival (`port/documents/hooks.go`). Sealing and Lifecycle call Commercial's security, pricing and outcome effects (`port/commercial`), Documents calls Commercial's active-partner check (`port/documents/hooks.go`), and Sealing reads Commercial's partner roles for a Submission record (`port/commercial/partners.go`). The reporting export in Lifecycle reads the export stores of Lifecycle, Authoring and Commercial (`port/*/export.go`) in one snapshot transaction.

Their boundaries:

- A module reaches another module only through that module's `port` package.
- A module's adapter imports only its own `sqlcgen` package.
- A read that joins another module's table stays in the reading module's own queries, as LLD §1.3 allows.

`.go-arch-lint.yml` enforces these boundaries.

## Shared packages

| Package | Holds |
| :--- | :--- |
| `internal/config` | Every variable of LLD §17.7 except the sealing ones, which the platform-sealing library reads at start (`cmd/internal/storage`), loaded per workload. Secrets are read from mounted files (§17.8) |
| `internal/core/domain/errcode` | The error catalogue of LLD Appendix A. A test checks it against the LLD |
| `internal/adapter/inbound/http` | The router, problem responses (RFC 9457), probes, and route registration by phase |
| `internal/adapter/outbound/postgres` | The pools, with the start-up check of each pool's role (§17.4), and the migrations |
| `internal/core/service/write` | The keyed write runner of §10.3: `Local`, `Remote` (call then commit, with a lease) and `Replay` before the checks |
| `internal/core/service/ratelimit` | The service's own limiters of §14.5 over Valkey counters |
| `internal/core/service/filecontent` | The one read of a clean file version's bytes: unwraps its data key, decrypts and checks size and hash (§7.2.19) |
| `internal/adapter/inbound/consumer` | The inbound dispatcher: one inbox claim per message, every module's handlers in that transaction, and after-commit steps |
| `cmd/internal/{boot,lifecycle}` | Start-up and the drain-then-stop shutdown |

## Phases

`config.DeployedPhase` is the release phase this build serves: 3. A build serves the routes, jobs, inbound queues, peers and callers of its phase and earlier phases.

The migrations create all 51 tables in every phase: `000001_initial` is the only migration until the first deployment, and holds the tables of LLD §1.3 with their triggers, roles and claim functions. Each phase decides which of the following run:

- routes, each of which names its phase in its module's route list (`internal/adapter/inbound/http/<module>/routes.go`);
- reconciler jobs;
- inbound queues;
- peers;
- callers.

## Tests

| Tier | Make target | Needs |
| :--- | :--- | :--- |
| Unit | `make test-unit` | Nothing |
| Database | `make test-postgres` | Docker. Starts PostgreSQL 19 through testcontainers |
| Integration | `make test-integration` | Docker |
| End to end | `make test-e2e` | Docker, logged in to `ghcr.io` with a `read:packages` token (private augmenter image) |

`make ci` runs the full gate, including 95% coverage per package.
