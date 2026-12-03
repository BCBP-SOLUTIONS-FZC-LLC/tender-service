# Tender Service Deployment Notes

| Field | Value |
| :--- | :--- |
| Purpose | What must be done at and for each deployment of the Tender Service: provisioning, other teams' admissions, environment values, release and migration rollout, release gates, load and capacity, drills, runbook procedures and requests to other teams |
| Companion to | Tender Service LLD (`tender_service.md`). The LLD states the design the code implements. This document states the work around it |
| Status | Collected before the first deployment; nothing is deployed |

## Provisioning

Infrastructure code provisions everything below. The service never creates any of it.

**Object storage** (LLD §16.15, §20.1, §20.5)

1. A document bucket with versioning on and a lifecycle rule that removes an unconfirmed upload under the staging prefix after 7 days.
2. An artifact bucket with object lock on in compliance mode, and a lifecycle rule that removes a sealed object one day after its lock ends.
3. A lifecycle rule on the subject-access export prefix that removes an export after `SUBJECT_ACCESS_EXPORT_DAYS`.
4. An intake staging bucket, which the service reads with `s3:GetObject` only.
5. On each bucket: default encryption with the platform's cloud key, public access blocked, no website hosting, and cross-origin PUT and GET only from the front end's origins.
6. Replication of the document and artifact buckets to a replica bucket in a second region. A residency-bound tenant's replica region is in the same jurisdiction.

**Messaging** (LLD §6.3, §17.1.3)

1. The topic `tender.events` and its subscriber queues, among them `tender-audit-q`, `tender-notification-q`, `tender-llm-ingestion-q` and `tender-gateway-q`.
2. The eight consumed queues of LLD §6.3.1, their SNS subscriptions with filter policies on `EventType`, and a dead-letter queue `<queue>-dlq` for each, with a redrive count of five and a message retention of 4 days.
3. The `tender-events` schema registry. It must exist before the first pipeline run.

**Transit engine** (LLD §12.14, §16.16)

1. The transit mount named by `TRANSIT_MOUNT`.
2. At each tenant's onboarding, the Platform creates the tenant's erasure key (derivation on, deletion off) and sealing key with its signing certificate, named from `TRANSIT_ERASURE_KEY_TEMPLATE` and `TRANSIT_SEALING_KEY_TEMPLATE`. A key-store backup follows each creation and each rotation, before the new key or version encrypts anything.
3. The policies of LLD §12.14: the service role may encrypt, decrypt, batch decrypt, generate a data key and sign. The departure role may enable deletion on an erasure key and delete it. Nothing else.
4. Kubernetes auth roles for `tender-service`, `tender-worker` and `tender-departure`. The API and the worker share the service role's policy.

**Monitoring** (LLD §13.3, §15.5)

1. A Pushgateway at `PROMETHEUS_PUSHGATEWAY_URL` with persistence on: a persistence file on a persistent volume claim, so its series survive a restart.
2. The Pushgateway scrape with `honor_labels: true`, keeping only series whose `service` label is `tender-service`.
3. The rules of `tender_alerts.yaml` as a PrometheusRule.

**Gateway and stream gateway** (LLD §5.1.2, §16.2.3)

1. The gateway route configuration for Tender routes: read-only refusal, fresh authentication on the six routes of LLD §12.8, the restricted-Tender overlay, and `x-auth-time` injection.
2. The stream gateway routing entry: name `tender`, `source` `tender-service`, caller `workflow-app/workflow-events-consumer`, `tenant_admins: false`, and the relayed event types of LLD §6.2.

**Worker workload** (LLD §17.3, §17.6)

1. The Deployment `tender-worker` in namespace `tender-app`, ServiceAccount `tender-worker`, label `app.kubernetes.io/name: tender-worker`, running `work`.
2. Its credentials: the loop login `tender_loop`, the outbox relay role and the system role, and the cache password. It holds no application, purge or migration credential.
3. Its AWS role with SNS publish on `tender.events`, SQS receive on the eight inbound queues, and the object storage rights of the encryption loop.
4. Its NetworkPolicy and AuthorizationPolicy, which admit the metrics scraper only, and its egress of LLD §17.11.
5. Its autoscaling on the depth of the inbound queues and on `..._loop_backlog`, through the platform's external-metrics adapter.

**Database** (LLD §3.9)

1. The `btree_gin` extension, for `tender_shared_departments_idx`.

## Admission and other teams' charts

Admission is a step per environment: development, staging and production (Tender HLD §19.8). Each admission is verified in its environment by one call per route of LLD §16.1.6 before the Tender Service serves a user there.

| Peer | Owner | What its chart must admit |
| :--- | :--- | :--- |
| Workflow Execution, Definition | Workflow Engine | `tender-app/tender-service` and `tender-app/tender-worker` in the NetworkPolicy callers and the AuthorizationPolicy, for the API pods, the worker pods and the CronJobs that call the engine, including the internal action route |
| Workflow events consumer and stream gateway | Workflow Engine | Queue `tender-gateway-q`, its routes and the `tender` routing entry (LLD §16.2.3) |
| Tender ACL Service | IAM | The five routes of LLD §16.3 from `tender-app/tender-service` |
| Catalog | IAM | The department read |
| Org & Membership | IAM | The department list for the API, and the Tenant Owner contact read for the worker's membership consumer |
| User Profile | IAM | The signature read and the availability read |
| Audit Log | IAM | The tenant entry read, for the restore reconciliation (LLD §16.8) |
| Token Service | IAM | The automation principal read, from the API and the worker |
| Entitlements | Commercial | The entitlements read, from the API and the worker's extraction loop |
| Retrieval and Generation, Ingestion | LLM subsystem | The routes of LLD §16.10 from the API, the worker and the CronJobs that call them, and the re-index route from the API |
| Domain Profile Service | Tender team | The profile reads and the departure delete from `tender-app/tender-service`, `tender-app/tender-worker` and `tender-app/tender-departure` |
| Transit engine | Platform | A policy per role of LLD §12.14 on the tenant key templates |
| Timestamp service | Platform | Egress through the mesh egress gateway to the provider host |
| Object storage | Platform | The bucket policies of LLD §16.15 for the three AWS roles: `tender-service`, `tender-worker` and `tender-departure` |
| Company Records Service | Tender team | The library creation and client match routes from `tender-app/tender-service`, the records read from `tender-app/tender-worker`, and the departure delete from `tender-app/tender-departure` (LLD §16.19). In the other direction, the Tender Service admits `tender-app/company-records` on the tenant document-version read |
| Tender Reporting Service | Tender team | The departure delete from `tender-app/tender-departure` (LLD §16.20). In the other direction, the Tender Service admits `tender-app/tender-reporting` on the reporting export |
| SNS and SQS | Platform | Publish on `tender.events` and receive on the eight inbound queues, for the `tender-worker` AWS role only |

## Environment values

The chart interface is LLD §17.9. Fill these per environment:

1. `secrets.*`: the secret store path of each credential.
2. `serviceAccounts.*`: the AWS role ARNs of `tender-service`, `tender-worker` and `tender-departure`.
3. `mesh.callers.*`: the mesh principals of the gateway, Delegation, Notification, the mail intake, the operator tooling and the metrics scraper. The mail intake's principal changes with the intake's owner and needs no code change.
4. `mesh.peers[]`: the host, port and namespace of each peer.
5. `network.egressCidrs.*`: the database pooler, the cache and the VPC endpoints of S3, SNS, SQS and STS.
6. `env.*`: every required variable of LLD §17.7, including the peer base URLs, the buckets, `OPENBAO_ADDR`, `TSA_URL` and `TSA_TRUST_BUNDLE_FILE`.
7. Replicas: production runs the API Deployment at 2 to 6 replicas and the worker Deployment `tender-worker` at 2 replicas or more, each with a disruption budget of `minAvailable: 1`. Development and staging run one replica of each with no disruption budget. Set `worker.replicas.max` and the worker's queue-depth threshold per environment.

## Release and migration rollout

1. Schema changes are expand and contract across at least two releases, because a rollback runs the previous image against the newer schema.
2. A failed migration Job fails the release, and the running pods keep serving on the old image.
3. An image one release older than the schema starts and serves, because every migration is expand-only for one release. An image older than its supported window fails readiness: roll forward with a fix.
4. Under tenant hosting the supported window is stated in releases, and every contract with another subsystem accepts the oldest version inside it.
5. Images promote from development through staging to production. The same artifacts are delivered into tenant estates.
6. The first-release order is Tender HLD §19 and §19.8.
7. The events library's outbox migration 010 builds its index without `CONCURRENTLY`. Run it while the outbox is empty, before the first release.
8. A Tender event type reaches an environment only once the Audit Log version that registers it runs there (Tender HLD §19.8, step 4). The types of Audit Log v0.5.0 are registered, and so are `TenderTenantKeyDestroyed`, `TenderTenantExportDownloaded` and `TenderErasureApplied` at `compliance_7y`. `TenderErasureRequested`, `TenderTenantExportReady` and `TenderStageTriggerMet` need a later Audit Log release.
9. Delete a removed job's Pushgateway group in the release that removes the job from LLD §15.2.

## Release gates

1. Every runbook anchor of LLD §13.8 has its section in the service repository's runbook document before v1.0.
2. The verification obligations of LLD §18.1 pass in continuous integration.
3. The load test below passes before each release.
4. The tenant export of a test tenant verifies with the independent verifier on every release, in staging.

## Load test and capacity planning

**Volumes.** The HLD's operating point is 50 tenants and 5,000 users, with about 100 new Tenders a day, about 30 documents of about 8 MB per Tender and about 70 approvals a day, with peaks ten times the mean in working hours. The interactive design point is an assumption that the load test confirms or replaces. The capacity at the design point is LLD §14.3.

| Flow | Mean | Peak |
| :--- | :--- | :--- |
| New Tenders | 100 a day | 100 an hour |
| Documents recorded | 3,000 a day, 24 GB a day | 0.8 documents a second, 7 MB a second |
| Approvals | 70 a day | 70 an hour |
| Interactive reads | Design point: 1,000 concurrent users | 100 requests a second |
| Interactive commands | Design point | 10 requests a second |
| Draft autosave | One save per active editor every 10 s. Design point: 200 editors at once | 20 saves a second, each with one transit encrypt call of up to 4 MiB |
| Dashboard batch | One per user per minute | 17 requests a second, up to 50 items each |
| Inbound events | About 15,000 a day | 10 a second |
| Outbound events | About 20,000 a day | 15 a second |
| Generation starts and drafts | Bursty | Per-tenant limiter (LLD §14.5) |

**Database growth.** The per-Tender multipliers are assumptions taken from the HLD sizing and replaced by measurement. A row size includes its indexes. Retention is LLD §14.4.

| Table | Rows per Tender or per day | Rows a year | Size a year |
| :--- | :--- | ---: | ---: |
| `tender`, `chain_head` | 100 a day | 36,500 | 0.1 GB |
| `stage` | 5 per Tender | 180,000 | 0.2 GB |
| `document_version` | 30 per Tender, plus archive entries | 1.2 million | 1.5 GB |
| `kti_version`, `risk_profile` | 3 per Tender each | 220,000 | 0.5 GB |
| `deliverable`, `section` | 10 and 100 per bid Tender; half of Tenders bid | 1.9 million | 2 GB |
| `content_version`, `review_outcome` | 500 each per bid Tender | 18 million | 15 GB |
| `comment`, `gap`, `clarification_item` | 150 per bid Tender | 2.7 million | 3 GB |
| `artifact`, `decision_record`, `decision_approval`, `submission_record` | 20 per bid Tender | 370,000 | 0.5 GB |
| `evidence_log` | 1,000 per Tender | 36 million | 55 GB |
| `evidence_entry_text` | 10 percent of entries | 3.6 million | 5 GB |
| `idempotency_key` | About 50,000 a day | Steady at about 50,000 | Under 0.1 GB |
| `processed_events` | About 15,000 a day | Steady at about 120,000 | Under 0.1 GB |
| Outbox | About 20,000 a day | Steady at about 140,000 | 1.2 GB |
| `integrity_check` | One per changed chain per day | 730,000 | 0.5 GB |
| `terminal_failure`, `handover` | Small | Under 10,000 | Negligible |

1. The database grows by about 85 GB a year. At the default record retention of seven years after the terminal state it holds about 600 GB plus live Tenders.
2. Size the database for three years of growth at first provisioning, and review it yearly against `platform_db_*` and the database's storage metrics.

**Object storage growth.**

| Object prefix | Growth a year |
| :--- | ---: |
| Documents of record | 9 TB |
| Content versions and rendered artifacts | 0.5 TB |
| Sealed objects | 0.1 TB |
| Staging uploads | Transient |
| Subject-access and tenant exports | Transient |

Object storage holds about 70 TB at steady state, doubled by the replica bucket.

**Starting resources.** These values are the starting point of LLD §17.3, and the load test replaces them.

| Container | CPU request | CPU limit | Memory request | Memory limit |
| :--- | ---: | ---: | ---: | ---: |
| API, with the loops, consumers and relay | 250m | 1 | 512 Mi | 1 Gi |
| CronJob, ordinary | 100m | 500m | 128 Mi | 256 Mi |
| CronJob, `archive_expansion`, `subject_access`, `departure`, `retention_purge` | 250m | 1 | 512 Mi | 1 Gi |
| CronJob, large: `packaging` | 500m | 2 | 1 Gi | 2 Gi |

**Load test.** The load test runs in staging at the design point of the volumes above, with the Tender subsystem's real stores and the API Deployment's autoscaling on from its floor of two replicas. Peers outside the Tender subsystem are stubbed with latencies at their own 99th-percentile objectives. The design point is an assumption drawn from the sizing of Tender HLD §18, and the measured figures of this test replace it.

| Workload | Rate at the design point | Basis (volumes above) |
| :--- | ---: | :--- |
| Concurrent users | 1,000 | Interactive design point |
| Interactive reads | 100 requests a second | Tender, Section and list reads |
| Interactive commands other than approval | 10 requests a second | Interactive design point |
| Draft autosaves | 20 a second | 200 editors at once, one save every 10 s |
| Dashboard batch reads, 50 ids each | 17 requests a second | One per user a minute |
| New Tenders | 100 an hour | Peak of ten times the mean of 100 a day |
| Documents recorded | 0.8 a second, 8 MB each | Peak of 30 documents per Tender |
| Approvals with signing | 70 an hour | Peak of ten times the mean of 70 a day |
| Inbound events | 10 a second | Peak of about 15,000 a day |
| Tender-exists reads | 10 a second | Delegation's checks at peak |

1. The test runs one hour at the design point, then 15 minutes at twice the design point, then eight hours at the daily mean.
2. It passes when every objective of LLD §14.1 holds at the design point: reads under 300 ms at the 99th percentile, commands under 500 ms, the dashboard batch under 500 ms for 50 items, documents recorded and classified within 2 minutes, approval and signing under 10 seconds, event propagation within 5 seconds, and the Tender-exists read within 50 ms.
3. It also passes only when no `5xx` other than an injected peer failure is answered, the outbox age stays under 5 minutes, and the database pool never exhausts.
4. The run records, at both loads, the replica count, the CPU and memory of each replica, the database CPU, the database connection count and pool saturation, and the transit engine's call rate. These size the autoscaling bounds and resources of LLD §17.3.
5. The data set includes a Tender with 1,000 documents, 50 Deliverables and 5,000 evidence entries, so the per-Tender reads are measured at their tail.
6. The measured figures replace the assumed figures of the volumes above and the growth tables above.

## Drills

| Drill | Frequency | Pass condition |
| :--- | :--- | :--- |
| Point-in-time restore into a scratch database, every chain recomputed, every projection rebuilt and compared | Quarterly, with the platform's disaster-recovery drill | No chain break. Rebuilt projections equal the restored ones. Restore and rebuild times recorded |
| Key-store restore from a backup older than a departure of a test tenant | Quarterly | The destruction is re-applied before the store serves. The test tenant's restored rows do not decrypt (LLD §18.1 item 6) |
| Post-restore reconciliation against a staging Workflow Engine and LLM subsystem | Quarterly | The report lists every planted disagreement and the repairs append with the cause `restore` |
| Restore of a deleted object version and check of sealed-object locks | Quarterly | The version is restored. No sealed object can be deleted |
| Zone failover of the database | Twice a year | Service restored within 15 minutes with no lost write |
| Region recovery in staging | Yearly | Service restored within 4 hours with at most 5 minutes of lost writes |
| Tenant export built for a test tenant and verified by an independent verifier | Every release, in staging | Every seal, timestamp and chain verifies from the export alone |

Each drill records its measured times and result. A failed drill opens a defect against the runbook it exercised. The runbooks below cover each drill.

Under tenant hosting the tenant runs the restore, the reconciliation, the drills and the custody of the key store (Tender HLD §17.1).

**Recovery mechanisms** behind the targets of LLD §20.1:

| Class | Mechanism |
| :--- | :--- |
| Signed artifacts, sealed decisions, Submission records | Written before acknowledgement with a conditional put, versioned, object-locked, replicated to a second region |
| Documents of record | Written before confirmation, versioned, replicated to a second region |
| The database: evidence log, source tables, projections | Synchronous standby in a second zone. Point-in-time recovery from continuous backups copied to the second region |
| Key store | Platform's replicated key store and its backups (LLD §20.4) |
| Projections | Replay of the log (LLD §3.9) |
| Cache | Disposable. Flushed after a restore (LLD §20.5) |

## Runbook procedures

The runbooks live in the service repository's runbook document, one section per anchor of LLD §13.8. Each drill exercises the runbook it names.

| Anchor | Covers |
| :--- | :--- |
| `slo-availability` | 5xx burn: find the failing dependency or route, check readiness and the database |
| `slo-latency` | Latency burn per route class: database locks, pool exhaustion, slow peers |
| `approval-latency` | Approval stage histogram by stage, peer ceilings, the timestamp service |
| `document-recording` | Encryption loop backlog, transit engine and object storage health |
| `deadline-job` | Re-run a deadline pass, check lag per kind, confirm no duplicate warnings |
| `chain-break-triage` | Locate the first bad sequence, compare with backups, report without repairing |
| `artifact-durability` | Restore a sealed object from its version or replica, re-run the reconciler |
| `cross-tenant-violation` | Contain, identify the code path from the log line, security incident process |
| `key-store-restore-and-custody` | Transit engine outage, key-store restore with the destruction register re-applied |
| `signing-failure` | Sealing key, certificate and timestamp failures; orphan sealed objects |
| `pod-restarting` | Read the restarted container's last log and exit reason, the liveness failures of its loops and its memory against the limit |
| `job-stale` | Inspect the CronJob, its last pod, its Pushgateway group and the Kubernetes Job status; re-run by hand. A CronJob that never succeeded: read its run outcome and item counts in its group |
| `loop-lagging` | Read the loop's claim backlog and pass durations, the peer latency of its calls and the database pool; add replicas or raise the batch while the backlog lasts |
| `terminal-failure-replay` | Read the record, fix the cause, replay or dismiss through LLD §7.1.30 |
| `outbox-stuck` | Relay health, SNS permissions, ordering blocks |
| `dlq-drain` | Read the `DLQReason`, fix the cause, redrive once. Refuse to redrive a message whose envelope `time` is more than 7 days old, because its inbox claim may be pruned (LLD §6.3.3) |
| `peer-outage` | Confirm the peer's own status, expected degradation per LLD §16.1.5 |
| `peer-identity` | Mesh principals, system-caller headers, gateway route marking |
| `domain-profile-degraded` | Domain Profile Service health and cache hard expiry |
| `generation-silent` | Read the run from the generation subsystem, quota suspensions |
| `restore-and-reconciliation` | Restore, post-restore reconciliation report, clearing `RESTORE_HOLD` (LLD §20.3) |
| `projection-rebuild` | Rebuild `content_version` and `review_outcome` from the log and compare |
| `erasure-request` | Find the blocking row, re-run the erasure job |
| `tenant-departure` | Resume a departure at its failed step |
| `purge-backlog` | Find the blocked Tender, object deletes and row deletes |
| `restriction-overlay-off` | A restricted Tender reachable without a grant through the gateway: call the restriction republish route of LLD §5.2.1.12.5 for the tenant, then confirm the overlay with a call by a member who holds no grant |
| `evidence-default-partition` | The steps below |

**Default partition repair.** Check `partition_maintenance` and its call of `create_evidence_partitions(3)`. Then, under the migration role, in one transaction:

1. Detach `evidence_log_default`.
2. Create the missing monthly partition with `create_evidence_partitions`.
3. Insert the detached rows into `evidence_log` unchanged, so their hashes stay valid, with triggers off for this transaction only (`SET LOCAL session_replication_role = replica`), because the chain heads already count those rows.
4. Attach an empty `evidence_log_default`.

**Restore** (`restore-and-reconciliation`, LLD §20.3 to §20.6, the operator steps of LLD §23.17)

1. Restore a logical loss into a new database at a point T before the damage. Keep the running database until the restore is verified.
2. Restore the key store, and re-apply every destruction of the register before it serves any request.
3. Start the service against the restored database with `RESTORE_HOLD` set. Do not re-apply migrations: use the image of the restored schema version, under the rollback rule of LLD §17.4.
4. For a restore to a point T before a departure: restore the register rows from the `TenderTenantKeyDestroyed` entries the Audit Log holds after T, then re-run steps 5 to 8 of the destruction (LLD §19.6) for every tenant in the register.
5. Delete every cache key of every tenant, because an idempotency hint or a dashboard item may name a row the restore removed.
6. Review the reconciliation report of LLD §20.6, then clear `RESTORE_HOLD`.

## Requests to other teams

| Owner | Request | LLD section |
| :--- | :--- | :--- |
| Platform (looped from IAM) | The owner and loading of the gateway route configuration for Tender routes: fresh authentication, the `view`, `edit` and `approve` overlay levels, `x-auth-time` injection | §5.1.2, §12.8 |
| IAM | The Audit Log taxonomy entries for `TenderStageTriggerMet`, `TenderTenantExportReady` and `TenderErasureRequested`, and the Audit Log tenant entry read admitted for the Tender Service | §16.8, §20.6 |
| IAM | Admission of the Tender Service to the Tender ACL, Catalog, Org & Membership, User Profile, Token Service and Audit Log routes; the Tenant Owner contact read and the availability read on the routes IAM names; the queues | §16.3 to §16.8 |
| IAM / Notification | The Notification owner, queue and types, and the export link read | §16.13 |
| Workflow Engine | The engine requirements of LLD §16.2.1 and the `tender` stream gateway entry | §16.2.1, §16.2.3 |
| Commercial | Admission to the entitlements read, and the meaning of a `404` | §16.9 |
| LLM subsystem | Admission to the routes of LLD §16.10 and the re-index route | §16.10, §16.11 |
| Ingestion | The upload path, document encryption and data-key handover, scanning, the handover contract, the ingestion events and size limits | §16.11, §16.14 |
| Platform | The transit mount, the per-tenant keys at onboarding, policies and certificates; the buckets, lifecycle rules and replica; database and key-store backups, with the key store's recovery point no worse than the database's and its backups kept no longer than the database backups they serve; the Pushgateway with persistence; `btree_gin` | §12.14, §15.5, §16.15, §16.16, §20.4 |
| Platform (looped from IAM) | Naming the RFC 3161 timestamp service and the egress its provider requires | §16.17 |
| Platform and IAM | The shape and identity of the worker workload `tender-worker` that runs the cross-tenant background work, its admissions, and the external-metrics adapter that scales it on queue depth | §17.3, §17.6, §17.10 to §17.12 |
| LLM subsystem | The progress forwarder to the stream gateway, person-level erasure of stored instruction texts, and the read of a tenant's runs created or changed after a time | §16.10, §19.3, §20.6 |
