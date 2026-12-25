# Metric registry

This registry lists every metric the Tender Service emits or will emit. The service metrics come from LLD §13.4 and §13.5. The platform metrics come from the Platform Observability Registry of `platform-gincommon` v2.13.1, the version `go.mod` pins.

The metrics adapter `internal/adapter/outbound/metrics` is built and registers the service collectors that carry `yes` in the Built column of the Tier 3 tables below. Release phases 1 to 3 are deployed, and a row marked not built is a deployed behaviour whose collector is still to write. `make metrics-lint` fails when a scraped service metric, or one of its labels, is missing from the tables, and when a row's Built value disagrees with the collectors in the source (`.github/scripts/metrics-inventory.py --check`).

Two rows emit a subset of their values. `..._security_events_total` emits `tenancy_violation` for a path tenant that differs from the header, `caller_not_admitted` and `fresh_auth_refused`. `..._approval_stage_duration_seconds` emits the stages `step_read`, `checks`, `data_key`, `object_put`, `completion` and `total`.

## Identity labels

The HTTP library injects three labels on every series. No call site sets them.

| Label | Value |
| :--- | :--- |
| `domain` | `tender_management` |
| `service` | `tender-service` |
| `environment` | `local`, `dev`, `test`, `staging` or `prod` |

The tables list each metric's own labels only.

## Naming and label rules

- Service metrics start with `tender_management_tender_service_`, written `..._` in the tables.
- A `tender_management_*` name without the service part is used only for a concept the Tender Service and the Domain Profile Service share.
- A counter ends in `_total`. A duration is a `_seconds` histogram.
- A ratio is exported as two counters, and a recording rule divides them.
- No label ends in `_id`, and none is named `job`. A CronJob's series carry `cronjob`; a worker loop's series carry `workload`.
- A label holding a peer's value keeps at most 50 distinct values per process. Further values are reported as `__other__`.
- A gauge computed from database state is exported by the worker pods. Alert rules take `max` across replicas.

`.github/scripts/check-metric-naming.sh` checks these rules in the source. The HTTP library's constructors refuse a prohibited label or a name outside the service prefix at start.

## Tier 1: platform metrics

The platform libraries record these on the shared registry. The service does not construct them.

| Metric | Library | Type | Labels |
| :--- | :--- | :--- | :--- |
| `platform_build_info` | platform-gincommon | gauge | `version` |
| `platform_http_requests_total` | platform-gincommon | counter | `method`, `route`, `status_class`, `error_class` |
| `platform_http_request_duration_seconds` | platform-gincommon | histogram | `method`, `route`, `status_class`, `error_class` |
| `platform_http_request_size_bytes` | platform-gincommon | histogram | `method`, `route`, `status_class`, `error_class` |
| `platform_http_response_size_bytes` | platform-gincommon | histogram | `method`, `route`, `status_class`, `error_class` |
| `platform_http_active_requests` | platform-gincommon | gauge | `route` |
| `platform_http_panics_total` | platform-gincommon | counter | `method`, `route` |
| `platform_http_rate_limited_requests_total` | platform-gincommon | counter | `method`, `route` |
| `platform_http_request_timeouts_total` | platform-gincommon | counter | `method`, `route` |
| `platform_unclassified_errors_total` | platform-gincommon | counter | `transport` |
| `platform_messages_received_total` | platform-events | counter | `queue` |
| `platform_messages_processed_total` | platform-events | counter | `queue`, `event_type` |
| `platform_messages_failed_total` | platform-events | counter | `queue`, `event_type`, `reason` |
| `platform_retry_total` | platform-events | counter | `operation`, `event_type` |
| `platform_dlq_messages_total` | platform-events | counter | `operation`, `event_type`, `reason` |
| `platform_duplicate_messages_total` | platform-events | counter | `queue`, `event_type` |
| `platform_dependency_request_seconds` | platform-events | histogram | `dependency`, `operation`, `outcome` |
| `platform_event_propagation_seconds` | platform-events | histogram | `queue`, `event_type` |
| `platform_queue_depth` | platform-events | gauge | `queue` |
| `platform_dlq_depth` | platform-events | gauge | `queue` |
| `platform_messages_in_flight` | platform-events | gauge | `queue` |
| `platform_messages_published_total` | platform-events | counter | `topic`, `event_type`, `outcome` |
| `platform_message_processing_duration_seconds` | platform-events | histogram | `queue`, `event_type` |
| `platform_outbox_pending_events` | platform-events | gauge | none |
| `platform_outbox_leased_events` | platform-events | gauge | none |
| `platform_outbox_oldest_pending_age_seconds` | platform-events | gauge | none |
| `platform_outbox_ordering_blocked_events` | platform-events | gauge | none |
| `platform_message_timeouts_total` | platform-events | counter | `queue`, `event_type`, `operation` |
| `platform_outbox_publish_attempts_total` | platform-events | counter | `event_type`, `outcome` |
| `platform_outbox_errors_total` | platform-events | counter | `operation` |
| `platform_outbox_dead_letter_operations_total` | platform-events | counter | `operation` |
| `platform_telemetry_label_overflow_total` | platform-events | counter | `label` |
| `platform_library_info` | platform-events | gauge | `library`, `library_version` |
| `platform_db_queries_total` | platform-pgcommon | counter | `pool`, `operation`, `outcome` |
| `platform_db_query_duration_seconds` | platform-pgcommon | histogram | `pool`, `operation` |
| `platform_db_pool_acquires_total` | platform-pgcommon | counter | `pool`, `outcome` |
| `platform_db_pool_acquire_duration_seconds` | platform-pgcommon | histogram | `pool` |
| `platform_db_slow_queries_total` | platform-pgcommon | counter | `pool` |
| `platform_db_transaction_retries_total` | platform-pgcommon | counter | `pool`, `reason` |
| `platform_db_transaction_retries_exhausted_total` | platform-pgcommon | counter | `pool`, `reason` |
| `platform_db_pool_connections` | platform-pgcommon | gauge | `pool`, `state` |
| `platform_db_pool_max_connections` | platform-pgcommon | gauge | `pool` |
| `platform_db_pool_empty_acquires_total` | platform-pgcommon | counter | `pool` |
| `platform_sealing_operations_total` | platform-sealing | counter | `operation`, `outcome`, `reason` |
| `platform_sealing_duration_seconds` | platform-sealing | histogram | `operation` |
| `platform_sealing_chain_cache_entries` | platform-sealing | gauge | none |

The outbox age gauge read by `TenderOutboxStuck` is `platform_outbox_oldest_pending_age_seconds`.

### Dependency values

Each outbound client records `platform_dependency_request_seconds` with `outcome` in `success`, `failure` and `error`, and `dependency` from this closed list.

| `dependency` | Peer |
| :--- | :--- |
| `workflow-execution` | Workflow Engine, Execution |
| `workflow-definition` | Workflow Engine, Definition |
| `tender-acl` | Tender ACL Service |
| `org-membership` | Org & Membership |
| `audit-log` | IAM Audit Log, tenant entry read of the restore reconciliation |
| `catalog` | Catalog department list and role list |
| `user-profile` | User Profile, signature and availability reads |
| `signature-image` | Signature image fetch from object storage |
| `token-service` | Token Service |
| `entitlements` | Entitlements |
| `domain-profile` | Domain Profile Service |
| `company-records` | Company Records Service |
| `tender-reporting` | Tender Reporting Service, departure delete |
| `llm-generation` | Retrieval and Generation |
| `ingestion` | Ingestion re-index |
| `document-scan` | Document Scan Service, scan request and status read |
| `email-ingestion` | Email Intake Service, departure delete |
| `converter` | File converter of Client Packaging and renderer of the artifacts |
| `openbao` | Transit engine, erasure keys only (sealing keys are counted by platform-sealing) |
| `s3` | Object storage |
| `valkey` | Cache |

## Tier 2: domain metrics

The registry defines no `tender_management_*` shared metric yet.

## Tier 3: service metrics by module

Source: LLD §13.4.

### Lifecycle

| Metric | Type | Labels | Values | Why it matters | Built |
| :--- | :--- | :--- | :--- | :--- | :--- |
| `..._stage_engine_calls_total` | counter | `call`, `result` | `call`: `start`, `pause`, `resume`, `cancel`; `result`: `applied`, `retry`, `refused` | A rise of `retry` is an engine outage seen from the Stage retry job | yes |
| `..._tender_moves_total` | counter | `to_state` | `to_state`: the states of §2.1 | Lapse, withdrawal and rejection rates as a product health signal | yes |
| `..._handovers_total` | counter | `result` | `result`: `received`, `duplicate`, `held`, `matched`, `rejected`, `expired`, `refused` | The mail intake path works or stalls | yes |
| `..._failed_operations` | gauge | `operation` | `operation`: the vocabulary of §9.7 rule 3 | Open terminal-failure records (Tender HLD §16.3) | yes |
| `..._terminal_failure_oldest_age_seconds` | gauge | `operation` | - | Drives `TenderTerminalFailuresOpen` | yes |

### Documents

| Metric | Type | Labels | Values | Why it matters | Built |
| :--- | :--- | :--- | :--- | :--- | :--- |
| `..._document_recorded_seconds` | histogram, bucket at 120 | none | - | SLI of the document objective: from the version's receipt to the commit that enqueues `TenderDocumentVersionReceived`. Archive entries are excluded and counted on `..._archive_expansions_total` | yes |
| `..._archive_expansions_total` | counter | `result` | `result`: `done` and each quarantine reason of §12.12 | Archive bombs and malformed archives by reason | yes |
| `..._ingestion_retries_total` | counter | `outcome` | `outcome`: `success`, `failure`, `error` | A slow document against one retried into the ground (Tender HLD §9.3) | yes |
| `..._extraction_calls_total` | counter | `result` | `result`: `accepted`, `retry`, `terminal`, `skipped` | The coalesced extraction calls (§7.2.18) | yes |
| `..._extraction_outcomes_total` | counter | `result` | `result`: `found`, `not_applicable`, `no_supporting_evidence` | A shift in `no_supporting_evidence` is the earliest sign of a parsing regression. The platform registry fixes `outcome` to `success`, `failure` and `error`, so this metric uses `result` where LLD §13.4 says `outcome` (TS-Q33) | yes |
| `..._staging_hash_mismatches_total` | counter | none | - | A staging object that differs from its declaration (§7.2.19 step 8) | yes |
| `..._document_scan_oldest_pending_age_seconds` | gauge | none | - | Age of the oldest file that waits for its scan verdict; drives `TenderScanBacklog` | yes |
| `..._document_scan_verdicts_total` | counter | `verdict` | `verdict`: `clean`, `infected`, `unscannable`, `failed` | Verdicts applied; `infected` drives `TenderInfectedFileFound` | yes |
| `..._document_scan_requests_refused_total` | counter | `status` | `status`: the HTTP status of the refusal | The Document Scan Service refused a request; drives `TenderScanRefused` | yes |
| `..._move_copy_delete_failures_total` | counter | none | - | An object copied into the target Tender by a version move that did not commit, and not deleted afterwards, so it stays orphaned under the target key (§7.2.7 step 3). The service also logs an error line with the version id. No alert rule | yes |

### Authoring

| Metric | Type | Labels | Values | Why it matters | Built |
| :--- | :--- | :--- | :--- | :--- | :--- |
| `..._evidence_grade_total` | counter | `grade` | `grade`: the grades of §2.9 | A drift towards insufficient evidence is a retrieval regression no error rate shows | not built |
| `..._automation_runs_ended_total` | counter | `reason` | `reason`: the end reasons of §2.15 | Generation failures by cause | not built |
| `..._automation_runs_quiet` | gauge | none | - | Live runs with no event past the quiet bound; drives `TenderGenerationSilent` | yes |
| `..._citation_store_failures_total` | counter | none | - | An Assistance draft whose citation row was not stored. The client saw the draft, and accepting or regenerating it later answers `GENERATION_NOT_FOUND`. The service also logs an error line with the trace id and the generation id. No alert rule | yes |
| `..._authoring_reconcile_rows_total` | counter | `table`, `result` | `table`: `content_version`, `review_outcome`; `result`: `inserted`, `differs` | A row inserted from its entry breaches projection freshness. A differing row is a code defect | not built |
| `..._unresolved_gaps` | gauge | none | - | Fleet-wide count. Per-Tender counts come from the gap projection | not built |
| `..._gap_age_seconds` | histogram | none | - | Unresolved gaps at submission are a material fact about the offer (Tender HLD §6.5) | not built |
| `..._work_list_source_total` | counter | `source` | `source`: `cache`, `engine` | How often the work list reaches the Workflow Engine | not built |

### Sealing

| Metric | Type | Labels | Values | Why it matters | Built |
| :--- | :--- | :--- | :--- | :--- | :--- |
| `..._approval_stage_duration_seconds` | histogram, bucket at 10 | `stage` | `stage`: `idempotency_insert`, `step_read`, `grant_read`, `checks`, `signature_read`, `signature_fetch`, `bytes_load`, `data_key`, `sign`, `timestamp`, `object_put`, `completion`, `read_back`, `transaction`, `total` | The 10 s budget and its parts (§7.4.13, §14.2) | yes |
| `..._seals_total` | counter | `kind`, `outcome` | `kind`: `artifact`, `decision`, `rejection`, `submission`; `outcome`: `success`, `failure`, `error` | Sealing volume and failures | not built |
| `..._approvals_total` | counter | `result` | `result`: `attached`, `unattached`, `failed` | Unattached approvals show completion races (§7.4.13) | not built |
| `..._approval_orphan_sealed_objects` | gauge, pushed by `durability_reconciler` only | `shard` | `shard`: 0 to 23 | Sealed objects under the sealed prefixes of the run's tenant shard older than 24 hours with no evidence entry (§7.4.14 rule 7). The count never reads idempotency rows | yes |
| `..._durability_mismatches` | gauge, pushed by `durability_reconciler` only | `check`, `shard` | `check`: `missing_object`, `lock_expired`, `checksum`, `no_entry`; `shard`: 0 to 23 | Mismatches the run found in its shard. The durability objective of Tender HLD §3.4 | yes |
| `..._decision_step_completions_total` | counter | `result` | `result`: `completed`, `retry`, `terminal` | Decision steps waiting on the engine | not built |
| `..._evidence_integrity_failures_total` | counter | `kind`, `reason` | `kind`: `submission`, `artifact`; `reason`: `missing`, `mismatch` | A sealed copy that a download found missing from the bucket, or failing authentication or its recorded hash. Any increase raises `TenderEvidenceIntegrityFailed` | yes |
| `..._response_result_store_failures_total` | counter | none | - | An outside answer result, or its terminal-failure record, that was not stored after one retry. The response stands and no replay record exists for the Tender Admin. Any increase raises `TenderResponseResultLost` | yes |

### Procurement and commercial records

| Metric | Type | Labels | Values | Why it matters | Built |
| :--- | :--- | :--- | :--- | :--- | :--- |
| `..._deadline_warning_lag_seconds` | histogram, bucket at 900 | `kind` | `kind`: the `deadline_kind` values of §6.2 | The deadline-warning objective (Tender HLD §3.4) | yes |
| `..._packages_closed_total` | counter | `result` | `result`: `offers_received`, `under_evaluation` | Closing at the offer due date | yes |
| `..._securities_expired_total` | counter | none | - | Securities that lapsed unseen | yes |

### Evidence

| Metric | Type | Labels | Values | Why it matters | Built |
| :--- | :--- | :--- | :--- | :--- | :--- |
| `..._evidence_appends_total` | counter | `chain` | `chain`: `tender`, `tenant` | Write volume per chain kind | yes |
| `..._chain_append_refusals_total` | counter | none | - | A refused append is a fault (§10.5 rule 7) | yes |
| `..._chain_verification_broken` | gauge, pushed by `chain_verification` and `chain_verification_full` only | `run` | `run`: `daily`, `full` | Chains the run found broken. The verification activity of Tender HLD §11.3; drives `TenderEvidenceChainBroken` | yes |
| `..._checkpoint_anchors_total` | counter | `outcome` | `outcome`: `success`, `error` | A failed anchor writes no row (§3.9) | yes |
| `..._idempotency_outcomes_total` | counter | `result` | `result`: `new`, `replay`, `in_flight`, `reused`, `takeover` | Client retry behaviour and lease takeovers | yes |
| `..._evidence_default_partition_rows` | gauge | none | - | Rows in the default partition of `evidence_log`; drives `TenderEvidenceDefaultPartitionUsed` (§15.3 `partition_maintenance`) | yes |

### Security

| Metric | Type | Labels | Values | Why it matters | Built |
| :--- | :--- | :--- | :--- | :--- | :--- |
| `..._security_events_total` | counter | `event` | `event`: the names of §12.16 rule 9 | The cross-tenant and identity alerts | yes |
| `..._decrypt_failures_total` | counter | `reason` | `reason`: `engine_unavailable`, `key_missing`, `context_mismatch` | A missing key is a page. A context mismatch is a defect. Counted by `Decrypt` and `UnwrapDataKey` of the transit client, once per failed call, classified from the engine's error text | yes |
| `..._rate_limited_total` | counter | `limiter`, `scope` | `limiter`: `generation`, `extraction`, `upload_url`, `render`, `export_download`; `scope`: `tenant`, `user`, `export` | Limiter pressure per class (§14.5). Counted once per refused call, under the scope whose window was full: the user's window is read first. The `export_download` limiter and the `export` scope are not applied yet | yes |

### Peers

| Metric | Type | Labels | Values | Why it matters | Built |
| :--- | :--- | :--- | :--- | :--- | :--- |
| `..._peer_unmapped_errors_total` | counter | `dependency`, `code` | `code`: the peer's `errorCode`, else its HTTP status | A peer code no mapping covers (§16.1.5 rule 4). A 401 counts whichever mapping follows it (rule 5). `dependency` is a value of the closed list above | yes |

### Cache

| Metric | Type | Labels | Values | Why it matters | Built |
| :--- | :--- | :--- | :--- | :--- | :--- |
| `..._cache_requests_total` | counter | `family`, `result` | `family`: `dashboard`, `profile`, `entitlements`, `departments`, `system_departments`, `principal`, `ratelimit`; `result`: `hit`, `miss`, `stale`, `error` | Cache effect and failure (§11.1 rule 8). The dashboard counts each requested item. A read that goes to the source counts `miss`, a read of a held value past its fresh window counts `stale`, a failed cache read counts `error`. The rate limiter counts `miss` for the first count of a window, `hit` for the next and `error` for a failed count | yes |

### Profile

| Metric | Type | Labels | Values | Why it matters | Built |
| :--- | :--- | :--- | :--- | :--- | :--- |
| `..._profile_resolution_seconds` | histogram | `source` | `source`: `cache`, `origin` | Resolution sits on the generation path (Tender HLD §3.4). Timed at the Domain Profile client for each `Latest` and `Pinned` read, whatever its answer: `origin` when the Domain Profile Service was asked, a 304 and a refused or failed call included, else `cache` | yes |

### Consumers

| Metric | Type | Labels | Values | Why it matters | Built |
| :--- | :--- | :--- | :--- | :--- | :--- |
| `..._inbound_unmatched_total` | counter | `event_type` | `event_type`: the consumed types of §6.3.1 | An event that names no row (§10.6 rule 8) | yes |
| `..._inbound_unknown_type_total` | counter | `queue`, `type` | `queue`: the nine queues of §6.3.1; `type`: the envelope type, at most 50 values per process (§13.1 label rule 4) | A type no row of §6.3.1 handles, claimed and acknowledged (§6.3.5) | yes |
| `..._consumer_after_step_failures_total` | counter | `event_type` | `event_type`: the consumed types of §6.3.1 that have an after-commit step | An after-commit step of an inbound event failed and the message was acknowledged without a retry (§6.3.2 step 10) | yes |

### Privacy

| Metric | Type | Labels | Values | Why it matters | Built |
| :--- | :--- | :--- | :--- | :--- | :--- |
| `..._erasure_oldest_pending_age_seconds` | gauge | none | - | Age of the oldest pending erasure request, set at the end of each erasure run; drives `TenderErasureRequestStuck` | yes |
| `..._departure_step_age_seconds` | gauge | `step` | `step`: `export`, `destruction`, `cleanup` | Age of the oldest departing tenant with work in a step, set on every run of the `departure` job (a step with no work reads 0); drives `TenderDepartureStuck` | yes |
| `..._purge_oldest_due_age_seconds` | gauge | none | - | Age of the oldest Tender due for purge (§19.2 rule 9) | yes |
| `..._destroyed_keys_found_total` | counter | none | - | An erasure key the `destruction_reconciler` job found present after its destruction (§20.4 rule 6); drives `TenderErasureKeyFoundAfterDestruction` | yes |

### Recovery

| Metric | Type | Labels | Values | Why it matters | Built |
| :--- | :--- | :--- | :--- | :--- | :--- |
| `..._restore_hold` | gauge | none | - | 1 while `RESTORE_HOLD` is set | yes |

## Tier 3: workload metrics

Source: LLD §13.5. A CronJob pushes these at the end of each run with `cronjob` set to its job name (§15.5). A loop of the worker exports them with `workload` set to its name.

| Metric | Type | Labels | Values | Meaning | Built |
| :--- | :--- | :--- | :--- | :--- | :--- |
| `..._job_last_success_timestamp_seconds` | gauge | `cronjob`, `workload` | - | Unix time of the last run that finished every item it claimed. A loop that never succeeded exports 0 | yes |
| `..._job_stale_after_seconds` | gauge | `cronjob`, `workload` | - | The workload's staleness threshold from §15.2 | yes |
| `..._job_interval_seconds` | gauge, CronJobs only | `cronjob` | - | The CronJob's schedule interval, pushed by every run | yes |
| `..._job_last_run_outcome` | gauge | `cronjob`, `workload`, `outcome` | `outcome`: `success`, `failure`, `error` | 1 for the outcome of the latest run, 0 for the others | yes |
| `..._job_last_run_items` | gauge | `cronjob`, `workload`, `result` | `result`: `done`, `skipped`, `retry`, `terminal` | Items of the latest run by result | yes |
| `..._job_last_run_duration_seconds` | gauge | `cronjob`, `workload` | - | Length of the latest run, against the CronJob's deadline | yes |
| `..._loop_last_tick_timestamp_seconds` | gauge, per worker pod | `workload` | - | Unix time of the loop's last tick. A stalled loop fails the pod's liveness probe | yes |
| `..._shard_last_success_timestamp_seconds` | gauge, `durability_reconciler` only | `cronjob`, `shard` | `shard`: 0 to 23 | Unix time of the last run that finished every item of that shard. Drives `TenderShardStale` | yes |
| `..._loop_backlog` | gauge, per worker pod | `workload` | - | 1 when the latest pass ended on its budget or batch limit with due items left. Drives `TenderLoopLagging` | yes |
