# Contributing

1. **Start from the design.** Find the LLD section the change implements (`docs/lld/tender_service.md`). If the LLD is silent or contradicts itself, log the question in `docs/questions.md` with the choice you made. Do not edit the LLD here; it is a copy of the design repository.
2. **Write the test first.** Unit tests sit beside the code. Database behaviour goes in `test/postgres` (build tag `integration`).
3. **Keep the contracts in step.** A new route needs its OpenAPI operation and its row in `api/phases.yaml`, marked `built: true`. A new error code needs its Appendix A entry. The parity tests fail otherwise.
4. **Schema and queries.** Add a numbered migration pair to `db/migrations/`, put queries in `db/queries/<module>/`, and run `make sqlc`. Never edit the generated `sqlcgen` packages.
5. **Run `make check`** before every commit, and `make test-postgres` when the database is involved.
6. **Commit with Conventional Commits**, for example `feat(lifecycle): move a Tender to Assessing` or `fix(db): …`. One work item per branch.
