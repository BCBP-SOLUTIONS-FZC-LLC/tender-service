# Architecture

The Tender Service is one Go module with four binaries and six modules. Its design is the Tender Service LLD ([docs/lld/tender_service.md](../lld/tender_service.md); the version is in its header). The package layout and its rules are in [ARCHITECTURE.md](../../ARCHITECTURE.md). This page adds the workloads of LLD §17.6 and the modules and phases of LLD §1.3.

## Workloads

| Workload | Kubernetes object | Binary | Service account | Database credentials | Serves |
| :--- | :--- | :--- | :--- | :--- | :--- |
| API | Deployment `tender-service` | `cmd/server` | `tender-service` | Application role, one pool | User routes under `/api/v1` and internal routes under `/api/v1/internal` on port 8080; metrics on port 9090 |
| Worker | Deployment `tender-worker` | `cmd/worker` | `tender-worker` | Loop login `tender_loop` in the loop and inbox pools, the relay role, the system role for the gauges | The loops of LLD §15.4, the inbound consumers (including `TenantStateChanged` and `TenantMembershipsPurged` for tenant departure), the outbox relay (which frames each payload in the Glue schema registry format and needs the release's schemas registered before it starts) and the database-state gauges; health and metrics on port 9090 |
| CronJobs | One CronJob per job of LLD §15.2 | `cmd/reconciler --job <name>` | `tender-service`, or `tender-departure` for `departure` and `destruction_reconciler` | The role LLD §15.2 names for the job | Nothing |
| Migration | Helm pre-install and pre-upgrade hook Job | `cmd/migrate` | `tender-service` | Migration role | Nothing |
| Converter | Deployment and Service `tender-converter`, rendered when the `packaging` CronJob is enabled | Gotenberg image, not a binary of this module | None; no service account token | None | PDF and PDF/A conversion for the `packaging` job on the converter port. A NetworkPolicy admits that job's pods only and allows no egress |
| Renderer | Deployment and Service `tender-renderer` | The same Gotenberg image | None; no service account token | None | PDF of a Deliverable filled into the company's Word template, for the API and the `authoring_runs` job. A NetworkPolicy admits their pods only and allows no egress |

- Neither the API nor the worker holds a purge or migration credential.
- Each workload refuses to start when a pool's connected role differs from the role that pool expects (LLD §17.2 rule 3).
- The CronJob list and the phase of each job are in [cmd/reconciler/main.go](../../cmd/reconciler/main.go). The phase 2 jobs are `company_copy_resync`, `erasure`, `subject_access`, `departure`, `destruction_reconciler` and `packaging`; the packaging job reaches the converter through `CONVERTER_BASE_URL`.
- The `restore_reconciliation` job reads the IAM Audit Log through `AUDIT_LOG_BASE_URL` ([internal/adapter/outbound/auditlog](../../internal/adapter/outbound/auditlog)) and stops at start without it. Every other workload leaves the variable optional.
- The chart is [deploy/helm/tender-service](../../deploy/helm/tender-service).

## Modules

The service is one deployable of six modules. One transaction per state change and one evidence chain per Tender bind them.

| Module | Package name | LLD domain | LLD tables | LLD endpoints | LLD logic |
| :--- | :--- | :--- | :--- | :--- | :--- |
| Lifecycle and Stages, with the evidence and integrity tables | `lifecycle` | §2.1 to §2.3, §2.5, §2.16, §2.17 | §3.3, §3.9 | §5.2.1 | §7.1 |
| Documents and Key Tender Information | `documents` | §2.7, §2.8 | §3.4 | §5.2.2 | §7.2 |
| Authoring and Review | `authoring` | §2.9 to §2.11, §2.15 | §3.5 | §5.2.3 | §7.3 |
| Sealing and Decisions | `sealing` | §2.12, §2.13 | §3.6 | §5.2.4 | §7.4 |
| Procurement and Registers | `procurement` | §2.6, §2.14 | §3.7 | §5.2.5 | §7.5 |
| Commercial Records, with Client Packaging | `commercial` | §2.4, §2.18, and §2.13.9 for Client Packaging | §3.8 | §5.2.6, and §5.2.4.6 for Client Packaging | §7.6, and §7.4.24 to §7.4.26 for Client Packaging |

The LLD describes Client Packaging in the Sealing and Decisions sections; its code is in `commercial`. Each module has its own package tree in each layer, its own tag group in `api/openapi.yaml` and an owner in `.github/CODEOWNERS`.

## Layers

```
internal/core/domain/<module>/                 entities, states, legal moves, domain errors
internal/core/port/<module>/                   repository, peer and publisher interfaces
internal/core/service/<module>/                use cases
internal/adapter/inbound/http/<module>/        handlers
internal/adapter/outbound/postgres/<module>/   repositories, with sqlc output in sqlcgen/
```

Dependencies point inward: an adapter depends on ports and the domain, a service on ports and the domain, and the domain on nothing in the project. `cmd/` wires the adapters into the services.

## Module boundaries

- A module reaches another module only through that module's `port` package.
- A module never writes another module's tables.
- A module's adapter imports only its own `sqlcgen` package.
- A read query may join another module's table. The Tender list and the dashboard batch read join `client_copy`, and the reporting export joins `chain_head`.

[.go-arch-lint.yml](../../.go-arch-lint.yml) enforces the layers and the boundaries (`make arch-lint`).

- Each module has one component per layer: `domain_<module>`, `port_<module>`, `service_<module>`, `http_<module>` and `pg_<module>`.
- A module's service may depend on another module's port and domain, never on its service or adapters.
- The shared kernel serves every module: `domain/{access,errcode,evidence,idempotency,identity}`, the interfaces directly in `internal/core/port`, and `service/write`. The evidence tables belong to Lifecycle, and the other modules append through the `EvidenceLog` port.
- A module's HTTP package exports `Routes(Services)`. `cmd/server/wire.go` builds each module's services and joins the route lists.

## Release phases

| Phase | Delivers |
| :--- | :--- |
| 1, pilot core | Tenders created by hand and their lifecycle, Stages and workflows, restriction and grants, documents and Key Tender Information, authoring and review, decisions, artifacts and sealing, Submission records, the evidence log and its integrity jobs, the dashboard batch read, the notification-context read |
| 2, general availability | Revised offers, packages and the post-bid register, securities and their deadline warnings, pricing hand-offs, the Tender outcome record and bid cost by category, joint-venture partners, tenant-level documents, library promotion, Client Packaging, copies of company records, the reporting export, privacy requests and tenant departure |
| 3, waiting on another team | Mail handovers with client matching |

- The migrations create all 49 tables (the initial migration, and `000004` for `bid_cost_item`), so the schema is the same in every phase. Migration `000005` (privacy job claims: a function grant, an expired-export claim function, the author column of a Clarification Register item and an index), `000006` (tenant export parts, the manifest hash, the closed-to-destroying move and an index), `000007` (the seal version and timestamp profile columns) and `000008` (the bid cost category key text column and `tenant_settings.bid_cost_categories`) add no table, and `000008` changes the type of one column.
- `config.DeployedPhase` is the phase a build serves. It decides which routes, reconciler jobs, inbound queues, peers and callers run.
- A route of a later phase is absent from the router of an earlier phase.
- The exact route list of each phase is LLD §1.3.

## Shared packages

| Package | Holds |
| :--- | :--- |
| `internal/config` | Every variable of LLD §17.7 except the sealing ones, which the platform-sealing library reads at start (`cmd/internal/storage`), loaded per workload; secrets read from mounted files |
| `internal/core/domain/errcode` | The error catalogue of LLD Appendix A |
| `internal/adapter/inbound/http` | The router, the identity checks, problem responses (RFC 9457), probes, route registration by phase, and the request helpers every module's handlers use |
| `internal/adapter/outbound/postgres` | The pools with their role check, the transaction runner and the migrations |
| `cmd/internal/boot`, `cmd/internal/lifecycle` | Start-up and the drain-then-stop shutdown |
