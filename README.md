# tender-service

Tendering business service. It covers:

- the Tender lifecycle;
- document custody;
- Key Tender Information;
- Sections, with approval and signing;
- the workflow orchestration of each bid.

The design is the Tender Service LLD, version 0.3, in [docs/lld/tender_service.md](docs/lld/tender_service.md). Open questions about it are in [docs/questions.md](docs/questions.md). The code layout is described in [ARCHITECTURE.md](ARCHITECTURE.md).

## Getting started

Needs Go 1.26 or later, Docker, and `sqlc` 1.31.

```sh
make setup       # create .env from .env-example and install the git hooks
make docker-up   # PostgreSQL 18, PgBouncer, Valkey, the AWS emulator, MinIO, OpenBao
make dev-secrets # write the local secret files .env points at
make run         # apply the migrations, then start the server
```

## Checks

```sh
make check          # format, vet, lint, architecture lint, sqlc drift, unit tests
make test-postgres  # the database suite on PostgreSQL 18 (Docker)
make ci             # the full CI gate
make help           # every target
```
