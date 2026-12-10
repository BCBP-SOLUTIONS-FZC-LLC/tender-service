## Description

The change, and the LLD section it implements (`docs/lld/tender_service.md` §...).

---

## Type of change

- [ ] Bug fix
- [ ] New feature (a route, an event, a job or a loop)
- [ ] Refactor
- [ ] Documentation
- [ ] Test
- [ ] Breaking contract change (`api/openapi.yaml` or `api/asyncapi.yaml`)
- [ ] New migration
- [ ] Copy of a design document (the LLD, a contract or the alert rules)

---

## Testing

- [ ] Unit tests added or updated beside the code (`make test-unit`)
- [ ] Database tests added or updated for a query, a trigger or a row-level security policy (`make test-postgres`)
- [ ] `make test-ci` passes (the race detector on unit packages), and `make cover-check-pkg` holds every package at 95%

---

## Checklist

### Code quality

- [ ] `make check` passes: format, vet, lint, architecture lint, sqlc drift and unit tests
- [ ] The platform guards pass: `.github/scripts/check-database-access.sh`, `check-events-platform.sh`, `check-forbidden-events-bypass.sh`, `check-outbox-access.sh`, `check-metric-naming.sh`, `check-test-rules.sh`, `check-go-mod.sh` and `check-doc-headings.sh` (`make platform-guards`)
- [ ] A module reaches another module only through its `port` package (`make arch-lint`)
- [ ] No debug logging, commented-out code, secret or connection string

### Code generation

- [ ] `make sqlc` re-run after a change to `db/queries/` or `db/migrations/`, and the `sqlcgen` output committed
- [ ] `make mocks` re-run after a change to `internal/core/port/`, and the mocks committed

### Database and migrations

- [ ] No migration in this change
- OR:
- [ ] A new numbered `NNNNNN_<name>.up.sql` and `.down.sql` pair in `db/migrations/`; no migration already on `main` edited
- [ ] A new tenant-scoped table enables and forces row-level security on `app.tenant_id`, with a test in `test/postgres`

### Transactions, events and idempotency

- [ ] Each state change writes its evidence entry and enqueues its event in the same transaction
- [ ] No peer call, cache call or object-store call inside a transaction
- [ ] A command route honours `Idempotency-Key`
- [ ] Every event is enqueued through the outbox; no AWS SNS or SQS client

### Contracts and documents

- [ ] A route change matches `api/openapi.yaml`, and an event change matches `api/asyncapi.yaml`; the parity tests pass
- [ ] An event change is followed by `make extract-schemas`, and `make schema-validate` passes
- [ ] A new metric is listed in `docs/observability/metric-registry.md`, and a new alert in `docs/observability/runbooks.md`
- [ ] `CHANGELOG.md` has an entry under `Unreleased`
- [ ] README, CONTRIBUTING and `.claude/` updated when the change affects what they describe

---

## Related issue

Closes #<issue-id>

---

## Deployment notes

New environment variables, migrations, Helm values, release phase changes, and which workloads the change affects (API, worker, a CronJob, the migration Job).
