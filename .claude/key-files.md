# Key Files

The files that carry the critical logic of `tender-service`. [ARCHITECTURE.md](../ARCHITECTURE.md) has the layer model and the module boundaries.

- **`cmd/server/main.go`**: the API composition root. The router on `HTTP_PORT`, metrics on `METRICS_PORT`, the drain-then-stop shutdown.
- **`cmd/worker/main.go`**: the worker. Its four pools (loop, inbox, system, relay), each checked against its expected role, and health with the loop heartbeats.
- **`cmd/reconciler/main.go`**: the job table of LLD §15.2 with each job's phase; one run per invocation.
- **`cmd/migrate/main.go`**: the migration Job. It applies the service migrations and the events library's outbox and inbox migrations.
- **`cmd/internal/boot/boot.go`**: configuration load, the logger and the HTTP library's configuration. **`cmd/internal/lifecycle/`**: start and graceful stop.
- **`internal/config/`**: every variable of LLD §17.7 per workload (`config.go`), secret files (`secret.go`), and `DeployedPhase`.
- **`internal/adapter/inbound/http/router.go`**: the observability and protected chains, probes, and route registration by phase. **`routes.go`**: the route type and the check that each route is an OpenAPI operation. **`<module>/routes.go`**: each module's `Routes`, joined in `cmd/server/wire.go`.
- **`internal/adapter/inbound/http/identity.go`**: the user and system-caller identity checks, fresh authentication and the tenant setting bound to the request context. **`request.go`**: body decoding, field validation, the `Idempotency-Key`, paging limits and cursors. **`problem.go`**: problem responses.
- **`internal/core/domain/errcode/`**: the error catalogue of LLD Appendix A (`codes_gen.go`) and its check against the LLD.
- **`internal/core/domain/evidence/`**, **`idempotency/`**, **`identity/`**: the evidence entry and its canonical form, the idempotency record, the verified caller.
- **`internal/core/port/`**: the shared interfaces. `store.go` holds `Transactor`, `EvidenceLog` and `IdempotencyStore`; `events.go` holds `Outbox`, the enqueue in the caller's transaction. `mocks/` is `make mocks` output.
- **`internal/adapter/outbound/postgres/pool.go`**: every pool, built with `pgcommon.NewPool` and checked for its role. **`tx.go`**: the transaction runner with the retry settings of LLD §17.1.2 rule 6. **`migrate.go`**: the migration runner.
- **`internal/adapter/outbound/postgres/evidence/`**: the chain-head lock and evidence append. **`idempotency/`**: the `Idempotency-Key` store. Each module adapter has its `sqlcgen/` from `make sqlc`.
- **`db/migrations/000001_initial.up.sql`**: all 47 tables, triggers, roles, forced row-level security and the claim functions. **`db/queries/<module>/`**: the sqlc queries.
- **`api/openapi.yaml`**, **`api/asyncapi.yaml`**, **`api/embed.go`**: the contracts and their embedding for the parity tests.
- **`deploy/helm/tender-service/`**: the chart; `files/tender_alerts.yaml` and `files/tender_alerts_test.yaml` are the alert rules.
- **`.github/scripts/check-*.sh`**: the guard scans CI runs: platform libraries, test rules, `go.mod` and doc headings. **`.claude/hooks/guard-invariants.sh`** blocks the same violations at edit time, apart from the test-file layout and host-clock rules.
- **`internal/core/service/authoring/`**: the Authoring and Review use cases. `authoring.go` holds the dependencies and the step-holder cache; `submission.go`, `review.go` and `outcomes.go` the version and review chain; `force.go`, `abandon.go` and `profilemove.go` the force routes; `gaps.go`, `clarifications.go` and `documents.go` the gaps, the Register and the Documents hooks; `automation.go`, `assistance.go`, `generation_events.go` and `runs_job.go` generation and Automation runs; `participation.go` participation, preferences and the addendum queue; `projection.go` the projection jobs.
- **`internal/core/service/write/write.go`**: the keyed write runner (`Local`, `Remote`, `Replay`). **`ratelimit/`**: the generation limiter.
- **`internal/adapter/inbound/consumer/dispatcher.go`**: the inbound dispatcher with its after-commit step; `authoring.go` and `workflow.go` the module handler maps.
- **`internal/adapter/outbound/generation/`**: the LLM Retrieval and Generation client, including the draft stream; **`token/`**: the automation principal; **`peer/client.go`**: the shared peer client and its `Stream`.
- **`test/postgres/`**: schema, row-level security, trigger and repository tests on PostgreSQL 18.
- **`test/e2e/`**: the end-to-end harness (`main_e2e_test.go` builds the binaries and starts the containers, `harness_e2e_test.go` runs the processes and sends requests and events, `fakes_e2e_test.go` stands in for the peers) and one flow per module. **`scripts/blackbox.sh`** runs the blackbox stack that `test/hurl` and `test/schemathesis` call; **`test/stubs/`** holds its WireMock mappings.
- **`internal/core/service/commercial/`**: the Commercial Records use cases. `compliance.go` holds the compliance items, with the role by item kind, the references check and the Risk Profile recompute asked after a deviation write (`port/risk.go`, optional). `settings.go` holds the tenant's settings row, approval limits and contract positions, one locked write for all three with the `TenantSettingChanged` entries.
- **`internal/core/service/evidence/`**: the evidence integrity jobs. `verification.go` holds the daily and full chain verification, `checkpoint.go` the tenant checkpoint with its RFC 3161 anchor, `partitions.go` the partition maintenance. **`internal/core/domain/evidence/verify.go`** recomputes a chain and **`heads.go`** is the heads hash; the adapter is `postgres/evidence/integrity.go`, and `cmd/reconciler/evidence.go` wires the four jobs.
