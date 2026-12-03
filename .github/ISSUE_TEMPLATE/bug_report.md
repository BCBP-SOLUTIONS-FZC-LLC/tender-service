---
name: Bug report
about: Report a defect in tender-service (an HTTP route, the worker, a CronJob, the database, the outbox, CI)
title: '[BUG] '
labels: bug
assignees: ''
---

## Description

The defect.

## Service version

`github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service`: tag or commit SHA.

## Environment

- [ ] Local (`make run` against `make docker-up`)
- [ ] Dev
- [ ] Staging
- [ ] Production

## Affected area

- [ ] User route under `/api/v1`
- [ ] Internal route under `/api/v1/internal`
- [ ] Worker (`cmd/worker`): a loop, a consumer, the outbox relay or a gauge
- [ ] CronJob (`cmd/reconciler --job <name>`)
- [ ] Migration (`cmd/migrate`) or row-level security
- [ ] Evidence log or sealing
- [ ] CI or the Helm chart

## Module

Lifecycle, Documents, Authoring, Sealing, Procurement or Commercial.

## Steps to reproduce

1.
2.
3.

## Expected behaviour

What should happen, with the LLD section that says so.

## Actual behaviour

What happened: the status, the problem body's `errorCode`, log lines and the `trace_id`.

```
log output or problem body
```

## Additional context

PostgreSQL or PgBouncer settings, the release phase the build serves (`config.DeployedPhase`), related issues.
