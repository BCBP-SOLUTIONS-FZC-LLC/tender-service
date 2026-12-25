# Runbooks

This index holds one section per runbook anchor of LLD §13.8. Every alert of `deploy/helm/tender-service/files/tender_alerts.yaml` carries a `runbook_url` that names one of these anchors. Severity `page` pages the on-call engineer, and `ticket` opens a ticket (LLD §13.3).

Each section below names what its procedure covers.

## Anchor index

| Anchor | Alerts |
| :--- | :--- |
| [`slo-availability`](#slo-availability) | `TenderAvailabilityFastBurn`, `TenderAvailabilitySlowBurn` |
| [`slo-latency`](#slo-latency) | `TenderReadLatencyFastBurn`, `TenderReadLatencySlowBurn`, `TenderCommandLatencyFastBurn`, `TenderCommandLatencySlowBurn`, `TenderDashboardLatencyFastBurn`, `TenderDashboardLatencySlowBurn`, `TenderExistsLatencyFastBurn`, `TenderExistsLatencySlowBurn`, `TenderRenderLatencyFastBurn`, `TenderRenderLatencySlowBurn` |
| [`approval-latency`](#approval-latency) | `TenderApprovalLatencyFastBurn`, `TenderApprovalLatencySlowBurn`, `TenderApprovalStagesOverBudget` |
| [`document-recording`](#document-recording) | `TenderDocumentRecordingFastBurn`, `TenderDocumentRecordingSlowBurn` |
| [`document-scan`](#document-scan) | `TenderScanBacklog`, `TenderInfectedFileFound`, `TenderScanRefused` |
| [`deadline-job`](#deadline-job) | `TenderDeadlineWarningLagFastBurn`, `TenderDeadlineWarningLagSlowBurn`, `TenderDeadlineJobStale` |
| [`chain-break-triage`](#chain-break-triage) | `TenderEvidenceChainBroken`, `TenderChainAppendRefused`, `TenderEvidenceVerificationStale` |
| [`artifact-durability`](#artifact-durability) | `TenderArtifactDurabilityMismatch`, `TenderEvidenceIntegrityFailed` |
| [`cross-tenant-violation`](#cross-tenant-violation) | `TenderCrossTenantViolation` |
| [`key-store-restore-and-custody`](#key-store-restore-and-custody) | `TenderKeyStoreUnavailable`, `TenderErasureKeyMissing`, `TenderErasureKeyFoundAfterDestruction` |
| [`signing-failure`](#signing-failure) | `TenderSealingUnavailable`, `TenderSealingRefused`, `TenderApprovalOrphanSealedObjects` |
| [`pod-restarting`](#pod-restarting) | `TenderPodRestarting` |
| [`job-stale`](#job-stale) | `TenderJobStale`, `TenderCronJobRunFailed`, `TenderLoopStalled`, `TenderJobNeverSucceeded`, `TenderShardStale` |
| [`loop-lagging`](#loop-lagging) | `TenderLoopLagging` |
| [`terminal-failure-replay`](#terminal-failure-replay) | `TenderTerminalFailuresOpen`, `TenderResponseResultLost` |
| [`outbox-stuck`](#outbox-stuck) | `TenderEventPropagationFastBurn`, `TenderEventPropagationSlowBurn`, `TenderOutboxStuck` |
| [`dlq-drain`](#dlq-drain) | `TenderDeadLetters`, `TenderInboundBacklog` |
| [`peer-outage`](#peer-outage) | `TenderPeerDegraded` |
| [`peer-identity`](#peer-identity) | `TenderPeerIdentityRefused`, `TenderGatewayMarkingMissing` |
| [`restriction-overlay-off`](#restriction-overlay-off) | Reported by a person or a security review; no alert |
| [`domain-profile-degraded`](#domain-profile-degraded) | `TenderDomainProfileDegraded` |
| [`generation-silent`](#generation-silent) | `TenderGenerationSilent` |
| [`restore-and-reconciliation`](#restore-and-reconciliation) | `TenderRestoreHoldOn` |
| [`projection-rebuild`](#projection-rebuild) | Projection rebuild exercise differences |
| [`erasure-request`](#erasure-request) | `TenderErasureRequestStuck` |
| [`tenant-departure`](#tenant-departure) | `TenderDepartureStuck` |
| [`purge-backlog`](#purge-backlog) | `TenderPurgeBacklog` |
| [`evidence-default-partition`](#evidence-default-partition) | `TenderEvidenceDefaultPartitionUsed` |

## Availability objective

<a id="slo-availability"></a>

Anchor `slo-availability`.

| Alert | Severity |
| :--- | :--- |
| `TenderAvailabilityFastBurn` | page |
| `TenderAvailabilitySlowBurn` | ticket |

Procedure covers: 5xx burn: find the failing dependency or route, check readiness and the database.

## Latency objectives

<a id="slo-latency"></a>

Anchor `slo-latency`.

| Alert | Severity |
| :--- | :--- |
| `TenderReadLatencyFastBurn` | page |
| `TenderReadLatencySlowBurn` | ticket |
| `TenderCommandLatencyFastBurn` | page |
| `TenderCommandLatencySlowBurn` | ticket |
| `TenderDashboardLatencyFastBurn` | page |
| `TenderDashboardLatencySlowBurn` | ticket |
| `TenderExistsLatencyFastBurn` | page |
| `TenderExistsLatencySlowBurn` | ticket |
| `TenderRenderLatencyFastBurn` | page |
| `TenderRenderLatencySlowBurn` | ticket |

Procedure covers: Latency burn per route class: database locks, pool exhaustion, slow peers.

## Approval latency

<a id="approval-latency"></a>

Anchor `approval-latency`.

| Alert | Severity |
| :--- | :--- |
| `TenderApprovalLatencyFastBurn` | page |
| `TenderApprovalLatencySlowBurn` | ticket |
| `TenderApprovalStagesOverBudget` | ticket |

Procedure covers: Approval stage histogram by stage, peer ceilings, the timestamp service.

## Document recording

<a id="document-recording"></a>

Anchor `document-recording`.

| Alert | Severity |
| :--- | :--- |
| `TenderDocumentRecordingFastBurn` | page |
| `TenderDocumentRecordingSlowBurn` | ticket |

Procedure covers: Encryption loop backlog, transit engine and object storage health.

## Document scan

<a id="document-scan"></a>

Anchor `document-scan`.

| Alert | Severity |
| :--- | :--- |
| `TenderScanBacklog` | ticket |
| `TenderInfectedFileFound` | ticket |
| `TenderScanRefused` | ticket |

Procedure covers: a file is closed until the Document Scan Service answers `clean` for it. For a backlog, check the health of the Document Scan Service, its event queue and the `document_scan` loop of the worker; a file with no staging object is blocked as `object_missing`, and while the bucket does not answer the job retries and blocks nothing. For a refusal, check that the service is admitted by the Document Scan Service. For an infected file, its records name the versions that were blocked; nothing needs to be removed by hand.

## Deadline jobs

<a id="deadline-job"></a>

Anchor `deadline-job`.

| Alert | Severity |
| :--- | :--- |
| `TenderDeadlineWarningLagFastBurn` | page |
| `TenderDeadlineWarningLagSlowBurn` | ticket |
| `TenderDeadlineJobStale` | page |

Procedure covers: Re-run a deadline pass, check lag per kind, confirm no duplicate warnings.

## Evidence chain triage

<a id="chain-break-triage"></a>

Anchor `chain-break-triage`.

| Alert | Severity |
| :--- | :--- |
| `TenderEvidenceChainBroken` | page |
| `TenderChainAppendRefused` | ticket |
| `TenderEvidenceVerificationStale` | page |

Procedure covers: Locate the first bad sequence, compare with backups, report without repairing.

## Artifact durability

<a id="artifact-durability"></a>

Anchor `artifact-durability`.

| Alert | Severity |
| :--- | :--- |
| `TenderArtifactDurabilityMismatch` | page |
| `TenderEvidenceIntegrityFailed` | page |

Procedure covers: Restore a sealed object from its version or replica, re-run the reconciler. A download that answers `502 EVIDENCE_INTEGRITY_FAILED` names the record in the error log line; `kind` and `reason` on the series say whether the object is missing or fails authentication or its recorded hash.

## Cross-tenant violation

<a id="cross-tenant-violation"></a>

Anchor `cross-tenant-violation`.

| Alert | Severity |
| :--- | :--- |
| `TenderCrossTenantViolation` | page |

Procedure covers: Contain, identify the code path from the log line, security incident process.

## Key store restore and custody

<a id="key-store-restore-and-custody"></a>

Anchor `key-store-restore-and-custody`.

| Alert | Severity |
| :--- | :--- |
| `TenderKeyStoreUnavailable` | page |
| `TenderErasureKeyMissing` | page |
| `TenderErasureKeyFoundAfterDestruction` | page |

Procedure covers: Transit engine outage, key-store restore with the destruction register re-applied.

## Signing failure

<a id="signing-failure"></a>

Anchor `signing-failure`.

| Alert | Severity |
| :--- | :--- |
| `TenderSealingUnavailable` | page |
| `TenderSealingRefused` | ticket |
| `TenderApprovalOrphanSealedObjects` | ticket |

Procedure covers: Sealing key, certificate and timestamp failures; orphan sealed objects. `TenderSealingUnavailable` fires when more than half of the platform-sealing calls fail with an outage reason (key service, missing chain, augmenter, revocation evidence, timestamp, timeout): check OpenBao, the timestamp authority and the augmenter. `TenderSealingRefused` fires on a refusal that is a defect or a trust problem (invalid input, expired, untrusted or revoked certificate, untrusted timestamp or token, bad signature); its `reason` label names the case, and the trust bundles and the tenant's sealing certificate chain are the first things to check.

## Pod restarts

<a id="pod-restarting"></a>

Anchor `pod-restarting`.

| Alert | Severity |
| :--- | :--- |
| `TenderPodRestarting` | ticket |

Procedure covers: Read the restarted container's last log and exit reason, the liveness failures of its loops and its memory against the limit. A worker that stops at start naming an event type: register that schema version in the `tender-events` registry (`make schema-verify` checks), or give its role `glue:GetSchemaByDefinition`.

## Stale jobs and loops

<a id="job-stale"></a>

Anchor `job-stale`.

| Alert | Severity |
| :--- | :--- |
| `TenderJobStale` | ticket |
| `TenderCronJobRunFailed` | ticket |
| `TenderLoopStalled` | ticket |
| `TenderJobNeverSucceeded` | ticket |
| `TenderShardStale` | ticket |

Procedure covers: Inspect the CronJob, its last pod, its Pushgateway group and the Kubernetes Job status; re-run by hand. A CronJob that never succeeded: read its run outcome and item counts in its group. An outcome of `failure` with no error in the log means items were left for a later run, counted under `retry`.

## Lagging loops

<a id="loop-lagging"></a>

Anchor `loop-lagging`.

| Alert | Severity |
| :--- | :--- |
| `TenderLoopLagging` | ticket |

Procedure covers: Read the loop's claim backlog and pass durations, the peer latency of its calls and the database pool; add replicas or raise the batch while the backlog lasts.

## Terminal failure replay

<a id="terminal-failure-replay"></a>

Anchor `terminal-failure-replay`.

| Alert | Severity |
| :--- | :--- |
| `TenderTerminalFailuresOpen` | ticket |
| `TenderResponseResultLost` | ticket |

Procedure covers: Read the record, fix the cause, replay or dismiss through LLD §7.1.30. `TenderResponseResultLost` marks a counterparty response whose outside answer result could not be stored: the error log line names the response, its `workflow_completion` stays unset and no terminal-failure record exists, so find the Stage task by hand and answer it.

## Stuck outbox

<a id="outbox-stuck"></a>

Anchor `outbox-stuck`.

| Alert | Severity |
| :--- | :--- |
| `TenderEventPropagationFastBurn` | page |
| `TenderEventPropagationSlowBurn` | ticket |
| `TenderOutboxStuck` | ticket |

Procedure covers: Relay health, SNS and KMS permissions, ordering blocks. A record that SNS refuses for access or KMS reasons stays pending until the permission is fixed. A worker that does not start for a missing schema version publishes nothing (`pod-restarting`).

## Dead-letter drain

<a id="dlq-drain"></a>

Anchor `dlq-drain`.

| Alert | Severity |
| :--- | :--- |
| `TenderDeadLetters` | ticket |
| `TenderInboundBacklog` | ticket |

Procedure covers: Read the `DLQReason`, fix the cause, redrive once. Refuse to redrive a message whose envelope `time` is more than 7 days old, because its inbox claim may be pruned (LLD §6.3.3).

## Peer outage

<a id="peer-outage"></a>

Anchor `peer-outage`.

| Alert | Severity |
| :--- | :--- |
| `TenderPeerDegraded` | ticket |

Procedure covers: Confirm the peer's own status, expected degradation per LLD §16.1.5.

## Peer identity

<a id="peer-identity"></a>

Anchor `peer-identity`.

| Alert | Severity |
| :--- | :--- |
| `TenderPeerIdentityRefused` | page |
| `TenderGatewayMarkingMissing` | ticket |

Procedure covers: Mesh principals, system-caller headers, gateway route marking.

## Restriction overlay off

<a id="restriction-overlay-off"></a>

Anchor `restriction-overlay-off`.

No alert points here. A person or a security review reports the fault.

Procedure covers: A restricted Tender reachable without a grant through the gateway: call the restriction republish route of LLD §5.2.1.12.5 for the tenant, then confirm the overlay with a call by a member who holds no grant.

## Degraded Domain Profile Service

<a id="domain-profile-degraded"></a>

Anchor `domain-profile-degraded`.

| Alert | Severity |
| :--- | :--- |
| `TenderDomainProfileDegraded` | ticket |

Procedure covers: Domain Profile Service health and cache hard expiry.

## Silent generation runs

<a id="generation-silent"></a>

Anchor `generation-silent`.

| Alert | Severity |
| :--- | :--- |
| `TenderGenerationSilent` | ticket |

Procedure covers: Read the run from the generation subsystem, quota suspensions.

## Restore and reconciliation

<a id="restore-and-reconciliation"></a>

Anchor `restore-and-reconciliation`.

| Alert | Severity |
| :--- | :--- |
| `TenderRestoreHoldOn` | ticket |

Procedure covers: Restore, post-restore reconciliation report, clearing `RESTORE_HOLD` (LLD §20.3). The `restore_reconciliation` Job needs `AUDIT_LOG_BASE_URL` and runs under the ServiceAccount `tender-worker`. Before the hold clears, the operator runs again the key destructions and the unresolved erasures its report lists (LLD §20.4, §20.6). A Submission object the Job lists because the Audit Log holds no issue of it was refused after sealing, or was issued just before the loss. Run the Job again after the Audit Log has caught up; what is still listed was refused or is a correction, and a correction is recorded again by a person.

## Projection rebuild

<a id="projection-rebuild"></a>

Anchor `projection-rebuild`.

No alert points here. The projection rebuild exercise reports differences.

Procedure covers: Rebuild `content_version` and `review_outcome` from the log and compare.

## Erasure requests

<a id="erasure-request"></a>

Anchor `erasure-request`.

| Alert | Severity |
| :--- | :--- |
| `TenderErasureRequestStuck` | ticket |

Procedure covers: Find the blocking row, re-run the erasure job.

## Tenant departure

<a id="tenant-departure"></a>

Anchor `tenant-departure`.

| Alert | Severity |
| :--- | :--- |
| `TenderDepartureStuck` | ticket |

Procedure covers: Resume a departure at its failed step.

## Purge backlog

<a id="purge-backlog"></a>

Anchor `purge-backlog`.

| Alert | Severity |
| :--- | :--- |
| `TenderPurgeBacklog` | ticket |

Procedure covers: Find the blocked Tender, object deletes and row deletes.

## Evidence default partition

<a id="evidence-default-partition"></a>

Anchor `evidence-default-partition`.

| Alert | Severity |
| :--- | :--- |
| `TenderEvidenceDefaultPartitionUsed` | page |

Procedure covers: Detaching the default partition of `evidence_log`, creating the missing monthly partition and moving the rows back unchanged.

