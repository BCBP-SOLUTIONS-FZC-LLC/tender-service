---
name: Feature request
about: Propose a route, an event, a job or a behaviour of tender-service
title: '[FEAT] '
labels: enhancement
assignees: ''
---

## Problem

The problem, and who meets it: the frontend, a peer service, an operator.

## Proposed change

The route, event or behaviour, and the LLD section it belongs to (`docs/lld/tender_service.md` §...). A change the LLD does not describe starts in `tender-hld-docs`.

```yaml
# a path or a field of api/openapi.yaml, or a message of api/asyncapi.yaml
```

## Affected areas

- [ ] Module: Lifecycle, Documents, Authoring, Sealing, Procurement or Commercial
- [ ] Contract: `api/openapi.yaml` or `api/asyncapi.yaml`
- [ ] Database: a new migration
- [ ] Worker loop, consumer or CronJob
- [ ] Release phase (LLD §1.3)

## Design constraints

- Does a new table hold tenant data, and so need row-level security on `app.tenant_id`?
- Does the change write an evidence entry or an event, in the same transaction as the state change?
- Does a new command need `Idempotency-Key`?
- Does it call a peer, and so need its call outside the transaction?

## Alternatives considered

Other approaches, and why they were set aside.

## Acceptance criteria

- [ ]
- [ ]
- [ ]
