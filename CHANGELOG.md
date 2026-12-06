# Changelog

All notable changes are listed here, newest first. Versions follow `VERSIONING.md`.

## Unreleased

### Fixed

- The Tender ACL grant list is read as the caller its route admits. A person's grant list, the duplicate check of a grant, the revoke lookup and the stale-row repair of a grant or revoke send the acting person's identity (the repair the caller stored with the request), as the list route admits only a Tender Admin, Tenant Admin or Tenant Owner and refused the system caller. The recipients of a document event on a restricted Tender read the internal list route `GET /internal/tenants/{tenant}/tenders/{tender}/acl` as the system caller (LLD §16.3, §7.2.12 step 5). The port is split into `GrantAdmin` (person) and `SystemGrantList` (system); the WireMock stubs, the end-to-end fake and the Hurl suite check each caller.
- A revoked member's open tasks are read from the Workflow Engine's internal task list (`GET /api/v1/internal/tasks` with `tenant_id`, `assignee_user_id` and `include_vacated=true`) as the system caller. The public task list refuses the system caller with `401`, and the engine vacates the member's assignments on the same `MembershipRevoked` event, so before no `TenderGrantRequired` with reason `membership_revoked` was ever published (LLD §6.2.1.32). The port gains `RevokedUserSteps`; the WireMock stubs and the end-to-end fake answer the internal list, and the fake refuses the system caller on the public one.
- The last page of the decision, counterparty response, Risk Profile version, Submission and artifact lists answers `next_cursor` null instead of an empty string, so a client that pages while `next_cursor` is not null stops instead of asking for page one again (LLD §5.1). The postgres-tier route tests and the Hurl suite assert null on each last page.
- A gap resolution, a clarification response record and a clarification acceptance without an `Idempotency-Key` are applied instead of answering `400 IDEMPOTENCY_KEY_REQUIRED`, as the LLD makes the key optional on them (LLD §5.2.3.5.2, §5.2.3.6.7, §5.2.3.6.8). `api/openapi.yaml` lists `VALIDATION_FAILED` instead of `IDEMPOTENCY_KEY_REQUIRED` for the three operations, and their Schemathesis baseline entries are gone. The Deliverable profile-version move still requires the key, as its leased idempotency row comes before the engine call (LLD §5.2.3.1.6, §7.3.14 step 7); `api/openapi.yaml` now marks the key required on it. An `Idempotency-Key` is 1 to 255 characters in the spec, as the code checks (LLD §10.3), and the three key-length Schemathesis baseline entries are gone. The Schemathesis hook gives each key in that range at least 64 digest characters, as a short replacement key repeated across calls and answered `422 IDEMPOTENCY_KEY_REUSED`.
- `api/openapi.yaml` marks the restriction body, its `retained_grants` and a grant's `reason` and `expires_at` nullable, as the handlers read null as absent (LLD §5.2.1.9.2). An outcome that is not legal for the decision kind answering `422 DECISION_OUTCOME_INVALID` is recorded in the Schemathesis baseline with its reason.
- The end-to-end suite starts the server, worker, reconciler and migrate binaries each in its own process group under a watchdog that kills the group when the test binary exits, so a panic or a `go test -timeout` no longer leaves them running. A stop signals the whole group.
- Hurl and Schemathesis set the sign-in time (`x-auth-time`) per request instead of once per run, so a run longer than the 900 second fresh-authentication limit (`FRESH_AUTH_MAX_AGE_SECONDS`) no longer goes stale. Schemathesis fails a `401 FRESH_AUTHENTICATION_REQUIRED` with its `fresh_sign_in` check instead of accepting it, and the Hurl event messages take their `time` from `event_time`.
- The Hurl suite checks that a Tender ACL grant holds on its own Tender only: a WireMock mapping keyed by one Tender id grants a fresh user view, and that user gets `404 TENDER_NOT_FOUND` on a second restricted Tender. A named Risk Profile version read now asserts the version asked for, against a second version a second extraction leads to.
- Every Schemathesis baseline entry gives its own reason, naming the field, rule or status involved, instead of one of three shared reasons; `test/schemathesis/annotate.py` holds the reasons and fails on an entry without one or a reason given twice. Spec defects are fixed in `api/openapi.yaml` and leave the baseline: the decision fields the database keeps nullable are marked nullable, `record_version` is required on the clarification and Section draft removals, and 67 operations list the 400, 404, 415 or 422 answers the code gives (LLD §5.1, §12.10). The baseline drops from about 210 entries to 86.
- `docker-compose.yml`, which the blackbox CI job runs, pins PostgreSQL, PgBouncer (`edoburu/pgbouncer:v1.26.1-p0`), MinIO and its client (`pgsty/minio` and `pgsty/mc` at their `RELEASE` tags) by exact tag and digest instead of `latest` or a major tag, and `.docker-digests` lists them.
- The worker's consumers strip the schema-registry frame that the Workflow Engine puts on every event. Before, each engine event failed to parse and went to the dead-letter queue, so a Stage never learned its instance had finished. Plain JSON events pass through unchanged.
- `AUDIT_LOG_BASE_URL` is optional: no phase 1 call reads the Audit Log, so the API and the worker no longer refuse to start without it.
- The compose file, `.env-example` and README point at the tender-local-stack repository for the full stack, instead of a workflow-local-stack profile that does not exist. Architecture lint skips local Claude worktrees under `.claude/`.
- A Deliverable approval no longer answers `500`: the server wiring gives the artifact service its idempotency store.
- A stage binding removal whose workflow id is not a UUID checks the Tenant Admin role first, so a caller without it gets `403 ROLE_INSUFFICIENT` instead of `204` (LLD §5.2.1.7.3).
- The waiting decision list refuses a `limit` above 50 with `400 VALIDATION_FAILED`, and its last page answers `next_cursor` null instead of an empty string (LLD §5.1, §5.2.4.1.6).
- The document list refuses an `addendum_pending` filter that is not `true` or `false` with `400 VALIDATION_FAILED` instead of reading it as false.
- The quarantine retry, the extraction request and the Risk Profile recompute take no body, so a request without a media type and without a body is accepted instead of answering `415` (LLD §5.2.2.1.12, §5.2.2.2.6, §5.2.4.5.3).
- `api/openapi.yaml` marks `held_from_state` of the Tender and every page's `next_cursor` nullable, as their descriptions say.
- Tests no longer read the host clock against a time another clock set: the timestamp authority and PAdES sealer tests use a fixed token time and an injected sealer clock, the stage retry test bounds each call's own timeout with a 10x margin, the artifact approval test derives the lock end from the seal time, the document delete test brackets the service clock, and the object store retention test asserts the lock decision with a scripted store instead of waiting for a 3 second lock to expire.
- The database tests survive five repeats with `-race`: the PostgreSQL container allows 500 connections instead of 100, and the automation runs test reads who started its own tenant's run instead of the last run the cross-tenant job touched.
- The grant, restore listing and identity header fakes of the database tests return their items in a fixed order instead of map order.
- A force-back with no completed step to return to, or a force target the workflow cannot run, answers `409 WORKFLOW_STEP_CONFLICT` instead of an unmapped `500` that pages; the engine's `FORCE_BACK_NO_SAVED_BRANCH` and `TARGET_NODE_NOT_FOUND` are mapped, and the two codes the engine never sends are no longer listed (LLD §16.2.1).
- The restore reconciliation reads every live instance of each tenant from the Workflow Engine and lists, in the tenant's report, the instances whose business key matches no Stage of the tenant and the Deliverables in an earlier state than the step their instance holds (for a Tender Admin's force-back). It changes nothing in the engine or in the Deliverables, and the engine row is no longer in the report's not-covered list. A list the engine cannot answer (an outage, or more than 100,000 live instances) is reported as `EngineUnreadable` with its reason and does not stop `RestoreApplied` or the copy resync for the tenant (LLD §20.6, Workflow Engine row).
- The restore reconciliation visits every tenant that has a chain head, once, and appends `RestoreApplied` to its tenant chain, instead of only the tenants whose chains changed after the restore point; a repeated run still appends nothing for a tenant whose entry for the point exists. `claim_restore_tenants` takes the keyset and the limit only, and `RESTORE_POINT` still names the point (LLD §20.6, Evidence chains row).
- The service emits `peer_unmapped_errors_total`, `decrypt_failures_total` and `cache_requests_total`, and the worker's inbound consumers sample `platform_queue_depth` and `platform_dlq_depth`, so `TenderPeerIdentityRefused`, `TenderErasureKeyMissing`, `TenderDomainProfileDegraded`, `TenderInboundBacklog` and `TenderDeadLetters` have their series (LLD §11.1 rule 8, §13.4, §16.1.5). `TenderDeadLetterAging` and its `dlq_oldest_age_seconds` gauge are removed: platform-events reads no queue age, so `TenderDeadLetters` on the dead-letter depth is the dead-letter alert.
- A peer refusal that no mapping covers answers `500 INTERNAL_ERROR` and is counted with the peer's `dependency` value and its code, else its status; a 401 counts whichever mapping follows it. The Workflow Engine adapter no longer turns an unmapped 4xx into `503 WORKFLOW_ENGINE_UNAVAILABLE`, and the tender ACL, token, ingestion, user profile, entitlements, domain profile, Org and Membership, Catalog and Definition adapters no longer answer an unmapped refusal as an outage or as a missing record. The LLM generation adapter answers a 401 with `500 INTERNAL_ERROR` and counts a code §16.10 does not name; the extraction calls answer it `500`, and the Assistance and Automation calls keep `503 LLM_UNAVAILABLE` (LLD §16.1.5 rules 4 and 5, §16.10).
- A failed decrypt or data key unwrap still answers `503 ENCRYPTION_UNAVAILABLE` and counts `engine_unavailable`, `key_missing` or `context_mismatch`, classified from the transit engine's error text; a context that is not base64 counts as `context_mismatch` (LLD §16.16 rule 5).
- The runtime image is distroless `static-debian13`, which ships current `tzdata` and `ca-certificates`, so the Trivy gate passes; the stage that copied a newer CA bundle into the Debian 12 image is gone.
- `make image`, `make image-scan` and `make image-smoke` build, scan and smoke-test the image as CI does, and `make ci-local` runs every CI check that needs no AWS access before a push. The smoke script runs under the macOS bash.

- The worker loops wait their interval plus up to 3 seconds of jitter between passes, so replicas do not claim in step, and the Stage retry, document encryption and extraction passes tick the loop after every item (LLD §15.4 rules 4 and 5).
- The HTTP servers close a connection that has not delivered a whole request within 30 seconds (`ReadTimeout`) and a keep-alive connection idle for 60 seconds; response writes have no deadline, so the document, artifact and Submission record downloads stream to the end.
- The cross-tenant purge and pruning reads use their indexes: `document_purge_due_idx` and `generation_citation_expires_idx` no longer lead with `tenant_id` (as LLD §3.5 and §3.8 state), `integrity_check_prune_idx` serves the verification pruning, and `evidence_log_entry_type_idx` serves the lookups of sealing and move entries by type in a chain.
- The `TenderUpdated` entry of a Tender edit and of a bid cost change carries `new_values_sha256`, the SHA-256 of the changed fields' new values as one JSON object with sorted keys (LLD §7.1.2 step 5).
- The whole-Tender purge deletes the `integrity_check` verification rows of the Tender's chain, a `broken` one included (LLD §19.1, §19.2 step 5).
- An inbound event whose payload cannot be processed is dead-lettered with `DLQReason` `schema_violation`, the name the LLD gives, instead of `unreadable_payload` (LLD §6.3.2 step 2).
- The Tender list and the terminal-failure list read at most three rounds when restricted rows the caller cannot see leave a short page, and a page cut short names the last row examined as its next cursor (LLD §7.1.3 steps 3 and 4).
- A restriction republish locks and announces the restricted Tenders in batches of 200, each batch in its own transaction, so no transaction holds more than 200 Tender locks (LLD §5.2.1.12.5).
- The application and loop database roles can no longer update `last_seq` or `last_hash` of `chain_head`; only the chain trigger and the purge role advance a head (LLD §3.9, §3.2).
- A failed archive expansion pass counts the attempt in `archive_attempts` and moves the claim out by the Stage retry backoff, and at the bound it records a terminal failure with operation `archive_expansion` and quarantines the archive with reason `archive_expansion_failed`; a replay or a quarantine retry resets the count and the claim (LLD §7.2.3 step 8).
- Each batch of files the archive expansion job records runs the required-document check in the batch's transaction as the system actor `archive_expansion`, so an expanded file closes a `required_document` gap and a missing role raises one (LLD §7.2.20 step 2).
- A role proposal that moves a version from Received to Classified checks the move against the `document_ingest` move table and appends `DocumentIngestMoved`, also when the proposal keeps the role (LLD §7.2.10 step 5, §7.2.12 step 6).
- `TenderDocumentIndexed` and `TenderDocumentQuarantined` on an ordinary Tender also name the departments that hold a share, once each beside the working departments (LLD §6.2.2.7, §6.2.2.8).
- The name search page cursor carries the last name as stored and the query lower-cases it, so a page boundary no longer skips or repeats a name whose characters Go and the database lower-case differently (LLD §4.2.1).
- `AddendumFlagged` entries that an extraction completion writes carry no trace id, instead of the consumer's name.
- An immediate purge of a tender-less version that a job already deleted purges it and keeps its deletion and entry, instead of an unmapped error after the stored object was deleted (LLD §7.2.8).
- Recording an upload id that already made a version of another Tender answers `404 UPLOAD_NOT_FOUND` instead of returning that version's metadata (LLD §7.2.2).
- Purging the last unpurged unencrypted duplicate of a version deletes the staging object it shares with its original, which an earlier purge of the original had left behind (LLD §7.2.9 step 4).
- Updating, withdrawing or restoring a compliance item matches the Tender id as well as the item id and record version (LLD §10.2 rule 1).
- The PAdES sealer returns a malformed-signature error from its timestamp check as `TIMESTAMP_UNAVAILABLE` instead of panicking.
- A profile approval entry whose `department_id` is not a UUID answers `503 PROFILE_UNRESOLVABLE` when a decision is taken, instead of being skipped so that the decision sealed with fewer approvers (LLD §7.4.2 step 14).
- A decision's step completion that the engine refused (`INVALID_TASK_STATE`, `TASK_NOT_FOUND`) and whose confirming task read fails with a 503 or a timeout stays for the next attempt; only a read that shows the task gone or not completed by the decider writes the `decision_step_completion` terminal failure (LLD §7.4.9 steps 6 and 7).
- The service emits `chain_append_refusals_total`, `security_events_total` (`tenancy_violation`, `caller_not_admitted`, `fresh_auth_refused`), `approval_stage_duration_seconds` (`step_read`, `checks`, `data_key`, `object_put`, `completion`, `total`), `automation_runs_quiet` (pushed by `authoring_runs`), and, from the worker pods, `failed_operations` and `terminal_failure_oldest_age_seconds`, so `TenderChainAppendRefused`, `TenderCrossTenantViolation`, `TenderGatewayMarkingMissing`, `TenderApprovalLatency`, `TenderGenerationSilent` and `TenderTerminalFailuresOpen` have their series (LLD §13.4).
- The metric registry has a Built column (`yes`, `phase 2`, `phase 3`, `not built`) that `make metrics-lint` checks against the collectors in the source, and the README and observability guide no longer say the metrics adapter is not built.
- Recording a contract execution moves the live `post_bid_award` Stage from Awarded or In progress to Contracted with `StageMoved` cause `contract_executed`, so the Stage completes when its instance finishes (LLD §7.1.12 step 7, §7.1.25 step 3).
- Replaying a `document_encryption` terminal failure resets the version's attempt count and next attempt time, and replaying an `archive_expansion` failure returns the archive to Received with its expansion pending, instead of answering `REPLAY_NOT_SUPPORTED` (LLD §7.1.30 step 4, §7.2.19 step 9).
- The pruning job deletes only `chain_verification` integrity checks older than 13 months; a `tenant_checkpoint` row stays for the life of the tenant (LLD §15.2, §19.1).
- The pruning job deletes `generation_citation` rows past `expires_at`, in batches under the purge role (LLD §15.2).
- Deleting or moving a document version reads the step holders of the citing Deliverables and their grants before the transaction opens, so the notice no longer makes peer calls per citing Section while the Tender lock is held.
- The work list, the addendum queue and the Section event recipients split their batch grant checks into batches of 50 pairs (one pair per Tender), so a restricted item no longer disappears once more than 50 pairs are checked.
- A tier 2 approve recounts the Sections waiting for review under the Deliverable lock and runs as the approve that completes the step when it finds none, so two concurrent approves of the last two Sections no longer leave the Deliverable In review.
- A return that names further Sections checks the `section_record_version` against the Section named in the route, not the lowest-position Section, and no longer reorders the caller's list.
- A retried approval of a native-file Deliverable keeps the embedded file an earlier failed attempt stored under object lock and seals the wrapper, instead of answering `ARTIFACT_SEAL_PENDING` on every retry.
- A decision's `taken_at`, approval `approved_at` and `auth_time`, and a Submission record's `sent_at`, are truncated to microseconds before they are sealed, so the stored decision rebuilds to the sealed bytes and `canonical_hash`.
- A document version whose role is set or changed (recording, role correction, ingestion proposal) runs the stage trigger check after its commit, and `TenderStageTriggerMet` is enqueued once per Tender, stage type and version for each stage type whose profile trigger is that role, unless the Tender holds a Stage of the type or is Received, On hold or closed. A Key Tender Information version that the extraction handler records runs the same check for each found field, and a decision that is sealed, at creation or by its last approval, runs it for its kind. A `key_field` trigger names the field in `value` and is met when the field is found; a condition `{"equals": <json value>}` also needs the interpreted value to equal it. A `decision` trigger names the decision kind in `value` (LLD §7.1.34).
- A role that an ingestion proposal changes runs the required-document check in the proposal's transaction, as the system actor `llm_document`, so a proposed role closes its open `required_document` gap (LLD §7.2.20 step 2).
- `TenderDocumentIndexed` and `TenderDocumentQuarantined` on a restricted Tender name only the users holding a live grant, read from the Tender ACL Service before the transaction, and no department; on an ordinary Tender they also name the business-development owner (LLD §6.2.2.7, §6.2.2.8, §7.2.12 step 5).
- A repeated `Idempotency-Key` of a document record, move, purge or quarantine retry replays its first answer before the closed, purged and quarantine checks run, so a replay after the Tender closes or the version changes answers the first result (LLD §10.3 rule 4).
- A quarantine retry whose version an ingestion event moved out of quarantine meanwhile answers `200` with the version, with no evidence entry, instead of an unmapped error that left the idempotency row unfinished (LLD §7.2.12 step 3).
- The upload-URL routes apply the upload-URL limiter per user and per tenant (`RATE_LIMIT_UPLOAD_URL_PER_USER` and `_PER_TENANT`) and answer `429 RATE_LIMITED` when it refuses (LLD §7.2.1 step 4, §14.5).
- A moved encrypted document version opens in the target Tender: the move unwraps the source's data key and wraps it for the copy's row id before the transaction, because transit binds a wrapped key to its row (LLD §7.2.7 step 3, §16.16).
- A client letter that names an addendum marks the addendum's `addendum_acknowledged` returnable supplied, each live addendum version adds one required returnable to the returnables list and the approval checks, and the key-field mark route accepts `addendum_acknowledged:{version_id}` (LLD §2.8.1, §7.4.15 step 20).
- A Section draft with a control character or invalid UTF-8 answers `400 VALIDATION_FAILED`; only an oversize text answers `413 PAYLOAD_TOO_LARGE`.
- A replayed review outcome answers the first answer's outcomes and step action.
- A replayed review outcome or submission for review answers the `artifact_id` the first request rendered; the idempotency key stores it in `result_artifact_id`.
- A request body that cannot be read answers `400 VALIDATION_FAILED`, not a bare 500.
- Discarding a clarification another row names answers `CLARIFICATION_NOT_DISCARDABLE` (the restrict violation, SQLSTATE 23001, is recognised).
- The service builds with Go 1.27.4, which carries the standard library security fixes govulncheck reports for 1.27.0.
- Every event message in `api/asyncapi.yaml` has its own open payload schema, and the generated event schemas are committed under `internal/adapter/outbound/eventbus/schemas` (`make extract-schemas`), so schema validation passes.
- Two first appends to a new evidence chain no longer fail when the winner commits before the loser's insert: the loser's insert is a serialization failure and its transaction runs again.

- The retention purge deletes each object in the replica buckets as well when `REPLICA_REGION`, `REPLICA_DOCUMENT_BUCKET` and `REPLICA_ARTIFACT_BUCKET` are set (all three or none), and logs once per run that no replica is configured when they are not (LLD §19.2 step 3).

- `RESTORE_HOLD` takes effect: every reconciler job but `restore_reconciliation` exits at start with success and pushes nothing, the worker loops claim nothing and the inbound consumers do not start, and the API answers `503 SERVICE_RESTORING` with `Retry-After` on every route but the probes (LLD §15.1 rule 10, §20.3).

- The worker pods export `restore_hold` (1 while `RESTORE_HOLD` is set), so `TenderRestoreHoldOn` has its series (LLD §13.1, §20.3).

- The worker pods export `purge_oldest_due_age_seconds`, the age of the oldest Tender due for purge, from one query every 30 seconds through the system-role pool, so `TenderPurgeBacklog` has its series (LLD §19.2 rule 9).

- The restore reconciliation recomputes every chain of each restored tenant after its repairs and reports the broken ones, and recreates the Submission records whose sealed object, written after the restore point, has no row. An artifact object, or a record that names a revised record or a Package, is listed as found and not recreated (LLD §20.6).

- The durability reconciler takes the re-hash day from an injected clock (UTC day of the year modulo 364) and passes it to the query, so its tests no longer depend on the time of day or skip across midnight UTC.

- The unused `InsertSubmissionRecord` query, which omitted NOT NULL columns, is removed; records are written by `InsertSubmissionSealed`.

- Recording a file whose bytes a live original of the Tender already holds answers `201` with a duplicate instead of `500`, also when the file is an archive and when a concurrent recording of the same bytes wins the unique index `document_tender_hash_uq`: the transaction runs again once and the second version becomes a duplicate of the first (LLD §7.2.2 step 6). An archive whose bytes a live archive holds is recorded with `archive_expansion` `done`, so the expansion job never expands it and the original's files stand. An archive whose bytes a plain document holds stays `pending` and is expanded, and the job unwraps the data key it shares with its original for the original's row.
- A Stage has a `started_by_service` column (default false, false for a person's start). The Stage retry job reads it, so a refused start of a Stage the service starts is retried with the backoff and ends at its 24th failed attempt, while a person's refused start ends at once (LLD §7.1.20 step 15, §7.1.22 step 9). No phase 1 path starts a Stage itself, so the column stays false until the phase 2 starts set it.
- The index `artifact_deliverable_sealed_idx` is dropped; no query reads the sealed artifacts of a Deliverable by seal time.

### Changed

- PostgreSQL 19 everywhere: `docker-compose.yml` runs `postgres:19.0` and the database, integration, end-to-end and server wiring tests run `postgres:19.0-alpine` through testcontainers; the migrations run unchanged on 19. Every image the repository runs is pinned by exact tag and digest and listed in `.docker-digests`, among them Valkey (`valkey/valkey:8.1.12-alpine`), Floci, OpenBao, the timestamp server, the Pushgateway and the MinIO image of the tests, which ran `latest`. `.github/scripts/check-image-pins.sh`, run by `make platform-guards` and the quality job, fails on an unpinned or unlisted image. A local compose volume an older major wrote is left aside: run `docker compose down -v` once.
- CI runs a smoke-test job for the four binaries in the image (startup gate and image size), and the release smoke-tests the pushed digest before signing it. The CI graph matches the IAM services.
- The design sync check is removed from CI and the Makefile.

### Added

- End-to-end suite `test/e2e` (`make test-e2e`, tag `e2e`): the built server, worker, reconciler and migrate binaries against PostgreSQL, Valkey, MinIO, OpenBao, Floci and the timestamp server in containers, with in-test fakes for every peer. One flow per module and one Tender from creation to Won, then document purge and restore reconciliation. `check-test-rules.sh` holds its file layout.
- Blackbox stack (`make blackbox`, `make blackbox-down`): the compose dependencies under their own project and ports, WireMock 3.13.2 answering for every peer from `test/stubs/<peer>/`, and the server and worker binaries at `BLACKBOX_URL`.
- Hurl suite `test/hurl` (`make hurl`, `make hurl-coverage`): every phase-1 route on its main path and its main refusals, with restricted-Tender, grant and role boundaries; JUnit in `build/hurl`.
- Schemathesis (`make schemathesis`, `schemathesis.toml`, `test/schemathesis`): the examples, coverage, fuzzing and stateful phases over the deployed operations, seeded, one worker, expected statuses per operation and a baseline of recorded findings; JUnit in `build/schemathesis`. `api/openapi.yaml` gains links from the create routes of Tenders, compliance items, clarifications, counterparty responses, decisions, Submission records and Stages to the routes that read them.
- The test workflow runs the end-to-end tier and a blackbox job with Hurl and Schemathesis; `make ci-local` runs `test-e2e`, `hurl` and `schemathesis`.
- `make test-stable` repeats the tests that differ from `origin/main` five times: only the changed Test functions, or the whole package when a helper or `TestMain` changed; `-race` on unit packages, the Docker tiers without it. It runs in `make ci-local` and in its own job of the test workflow, alongside the test job. `make test-stable-full` repeats every changed package whole with `-race` on every tier, before a release.
- Guard scripts for the test rules (`check-test-rules.sh`: no sleep, no `os.Setenv`, no fixed port, no host-clock assertion, test files named after their source), for `go.mod` (`check-go-mod.sh`: no `replace` directive) and for documentation headings (`check-doc-headings.sh`: noun phrases), run by `make platform-guards`, the quality workflow and the pre-push hook. golangci-lint enables `usetesting` and forbids `time.Sleep`, `os.Unsetenv` and `os.Clearenv` in tests.
- `GET /api/v1/tenders/{tender_id}/submissions/{submission_id}/content` decrypts and streams the sealed Submission record, and the single-record read names it in `sealed_download_url` (LLD §7.4.23 step 5).
- A test checks that every job of the reconciler has one `cronjobs` entry with a schedule in the Helm values, and no entry names a job outside the table.
- A database test builds the server's real wiring and replays a decision step failure through the router, so a missing step replay in the wiring fails it.
- Tests that meet the 95% per-package coverage gate: database-backed route tests through the real router, fault-injection sweeps over the services' real stores, and adapter failure tests.

- Service skeleton:
  - four binaries: server, worker, reconciler and migrate;
  - configuration per LLD §17.7, with secrets read from mounted files;
  - probes and RFC 9457 problem responses;
  - the error catalogue of LLD Appendix A;
  - route registration by phase, with parity tests against the OpenAPI file;
  - Makefile, CI workflows, Helm chart and local Docker Compose stack.
- Initial schema: one migration with all 47 tables, triggers, the legal-move table, roles, forced row-level security and the claim functions. The events library's outbox and inbox tables are created before it. Includes a database test suite on PostgreSQL.
- sqlc query packages for each of the six modules, generated from the 374 verified LLD queries.
- Authoring and Review:
  - workflow assignment (`POST /tenders/{id}/workflows`), which creates the Stage's Deliverables, Sections and participation questions from the Domain Profile;
  - abandonment of a Stage's open Deliverables when the Stage is cancelled, refused or finished;
  - the Deliverable, Section and content version reads and the work list, with a presigned link for file versions;
  - Section drafts and their submission as content versions, with the required-fact gaps and `TenderSectionSubmitted`;
  - file versions: a presigned upload URL and its confirm, with the receipt-and-file approval;
  - the review chain: review submission and review outcomes with step completion, deferral and read-back, the two-person rule, and the rendered PDF artifact and its void (sealing module's internal render);
  - a keyed request replays its first answer before its checks run;
  - Section comments: threads, resolve and reopen;
  - force-back, reopen, abandon and the profile version move, the alignment after an engine force-back, and the `authoring_alignment` CronJob;
  - the gap list and resolutions, with a supplied key information field recorded in the gap's transaction;
  - the Clarification Register: company questions, counterparty items, edit and assessment, discard, issue in a Submission record, response, acceptance and follow-up;
  - Assistance drafts relayed as a stream, submission from a generation with the unsupported-statement gap, Automation runs (start, outline release, cancel, reads), the generation event handlers, the `authoring_runs` CronJob and the `generation` rate limiter;
  - the Token Service client for the automation principal;
  - participation questions (list and answer, which creates the Deliverable on a yes) with the participation part of the `decision_step` CronJob, drafting preferences with their deletion on `MembershipRevoked`, and the addendum review queue;
  - the `authoring_projection`, `authoring_projection_full` and `projection_rebuild` CronJobs, which re-create or compare content versions and review outcomes from the log;
- Documents and Lifecycle parts that need Authoring:
  - the classification route (`PUT /tenders/{id}/classification`), which flags the latest version as a possible addendum after a change;
  - the addendum flag for all three reasons with `AddendumFlagged`, and the addendum decision (`POST .../materiality`), whose confirmation starts the generic Stage;
  - the required-document check on classification, recording, role correction, deletion, restore and move;
  - `TenderSectionSourceRemoved`, the citation notice of a deleted or moved document version (LLD 0.5);
  - key-information gaps raised and closed by an extraction, and the key-field term check of a Register response;
- Lifecycle Stage steps: the step list (`GET .../workflows/{stage_id}/steps`), the completion of a step no Deliverable or question owns, and the assignee override through the engine's node override;
- Sealing foundation (LLD 0.6):
  - transit signing with a pinned key version, the key's public key and latest version, and the sealing certificate chain read from the OpenBao KV path `SEALING_CHAIN_PATH_TEMPLATE`;
  - the RFC 3161 timestamp client, which checks the status, imprint, nonce and the authority's chain to the trust bundle;
  - RFC 8785 canonical JSON and the record sealer for decisions and Submission records;
  - the PAdES sealer of artifacts on `digitorus/pdfsign`, with the approver's signature image and facts, and the timestamp authority checked against the trust bundle;
  - the User Profile signature client, which fetches the image from the object-storage host only and never logs the link;
  - peer clients send raw bodies and never follow a redirect.
- Sealing and Decisions, decisions:
  - decision taking (`POST /tenders/{id}/decisions`) with the kind and state checks, the references, the step check, approval slots from the profile and the approval limits, the seal at creation and the effects of each kind;
  - the bid decision's concurrent-Tender limit in a serializable transaction, with the key released on a refusal;
  - the decision list, read and the author's cancellation, and the cancellation of awaiting decisions when a Tender closes;
  - the intake rejection route (`POST /tenders/{id}/rejection`), which seals a reject decision;
  - decision approvals by further approvers, whose last approval seals the decision, and the waiting-on-me list and count (LLD 0.7 lists every kind in `WaitingDecision`);
  - the decision step completion right after the seal, with a terminal failure record `decision_step_completion` when the engine refuses the task for good.
- Sealing and Decisions, artifacts and the Deliverable approval:
  - a sealed-object port on the artifact bucket: a conditional put under a compliance-mode object lock, and reads and heads with checksums;
  - the artifact list, read and render, and the content route (`GET .../artifacts/{artifact_id}/content`, LLD 0.8) that decrypts and streams the PDF;
  - the approval checks and the Deliverable approval: the PAdES seal with the approver's signature image, the hand-over to Authoring, the cited marks on the source document versions, and the unattached path (`409 STEP_ALREADY_COMPLETED`, replayed on a repeat).
- Go 1.27, for the patched BER parser of the CMS and timestamp libraries.
- Inbound handlers gain an after-commit step: a task reassigned on a restricted Tender and a revoked member's open tasks publish `TenderGrantRequired`, and `MembershipRevoked` removes the user from live Automation run recipients;
  - database triggers for the two-person rule and for the comment, Automation run and addendum assessment machines.
- Commercial Records, compliance items (phase 1):
  - the compliance item list, detail, creation, update, withdrawal and return, with the roles of LLD §2.18.8 (a Contracts approver helper joins the Tender gate), the references checked against the Tender, the wording stored as a protected object, and `ComplianceItemWithdrawn` and `ComplianceItemRestored` in the Tender's chain;
  - an update clears a field on an explicit null, and a withdrawal or return matches the record version;
  - a caller-side port for the Risk Profile recompute, asked after a deviation write and after a change of a risk-bearing key field (a field a factor of `compliance.risk_rules` names), served by the Sealing module's Risk Profile service.
- Commercial Records, tenant settings (phase 1):
  - the settings read and update (`/tenant-settings`), the approval limits (`/approval-limits`) and the contract positions (`/company-positions`), each with its read and its write on the row's record version;
  - the first read or write of a tenant creates its row with the defaults, and a list that equals the stored one changes nothing;
  - approval limits: a role code of 1 to 64 characters, exactly one approver, at least one minimum, at most 100 limits, and each department named is an active department read from Org and Membership;
  - contract positions: each names a field a factor of the profile's risk rules names, a fallback bound not stricter than the accepted bound, and at most 200 positions;
  - `TenantSettingChanged` in the tenant chain for each changed setting, with the setting, the row version and the SHA-256 of the new value.
- Sealing and Decisions, counterparty responses:
  - recording, correction, list and read of counterparty responses, whose award and qualification results move the Tender (Won or Lost) and its Stages through the lifecycle module;
  - the outside answer: the receive node that the Domain Profile's `intake_flow.response_nodes` maps to the response kind is completed through the engine's node-complete route, and the result is stored in `counterparty_response.workflow_completion`, the one column of a response that changes after the commit;
  - the terminal-failure record `response_receive_completion` for a refused or unavailable engine.
- Sealing and Decisions, Risk Profile:
  - the Risk Profile read, the version list and the recompute (`POST .../risk-profile/recompute`), and the computation of LLD §7.4.20 behind a `RiskScorer` port, with a placeholder that scores numeric bounds only;
  - the automatic computation (`RiskRecompute`) after an extraction's Key Tender Information version commits, and for the compliance writes of the Commercial module to call after their own commit;
  - the Domain Profile's `compliance.risk_rules` and `intake_flow.response_nodes`, and a Key Tender Information reader port (`KeyReader`) for the Sealing module.
- Sealing and Decisions, Submission records:
  - recording, correction, list and read of Submission records of the kinds main offer, expression of interest, prequalification, clarification and client letter; a revised offer and a vendor package are refused as phase 2;
  - the sealed record: canonical JSON of the artifact hashes, external inputs, open gaps, unresolved Register items, issuer and proof of delivery, signed and timestamped, encrypted under a transit data key and put once under a compliance-mode lock until `ARTIFACT_LOCK_YEARS` after the sent time; a repeat after a lost lease reuses the stored object;
  - a main offer moves the Active Tender to Submitted and the bid preparation Stage to submitted (the second envelope of a two-envelope pair moves them); an expression of interest and a prequalification move their Stage; a clarification issues the Drafted Register items it names;
  - a phase 1 main offer names no submission package, so the check that tied the package to the offer kinds now allows a package on an offer kind only.
- Evidence integrity, chain verification:
  - the `chain_verification` CronJob, which recomputes the chains changed over the last interval and an hour of overlap, and the `chain_verification_full` CronJob, which recomputes every chain; both read 10,000 entries a page, stop at a chain's first bad entry and write one `integrity_check` row per chain and run;
  - the chain head is read before the entries, so entries appended during the walk never read as a break;
  - the gauge `..._chain_verification_broken` with `run` `daily` or `full`, set when the run finished or found a break.
- Evidence integrity, tenant checkpoints:
  - the `tenant_checkpoint` CronJob, which hashes every chain head of each tenant that has a chain in `chain_key` order (one `chain_key:last_seq:last_hash` line per head), anchors the hash with an RFC 3161 token whose message imprint is the hash itself, and then writes an `integrity_check` row with the hash, the chain count, the token's serial and the token;
  - a failed anchor writes no row and fails the run after the other tenants, so the last-success time goes stale; `..._checkpoint_anchors_total{outcome}` counts each anchor;
  - the timestamp client's `Anchor`, which stamps a digest as it is.
- Evidence integrity, partition maintenance:
  - the `partition_maintenance` CronJob, which calls `create_evidence_partitions(3)` as the loop role and creates only absent partitions;
  - the schema function `evidence_default_partition_rows()`, a security-definer count of the default partition's rows that the loop role cannot read through the log's row-level security, and the gauge `..._evidence_default_partition_rows`, which the job sets on each run.
- Lifecycle background jobs (LLD 0.10):
  - the `deadline` CronJob publishes `TenderDeadlineApproaching` for the submission deadline, the clarification deadline and the offer validity end at the tenant's warning offsets, under an envelope id derived from the Tender, the kind, the offset and the date, and observes the warning lag; held handover expiry, Package closes and security expiry belong to release phase 2;
  - the `deadline_daily` CronJob proposes lapses and Won reviews, derived from the kind, the Tender and the repeat number, and sets `lapse_proposed_at` with a lapse proposal;
  - the `retention_purge` CronJob deletes the Tenders past their record retention with every object version in the document and artifact buckets (a version under an unexpired lock stays), their rows, children first, and their evidence chain, then appends `TenderPurged` to the tenant chain and publishes it;
  - the `restore_reconciliation` Job, started with `RESTORE_POINT`, appends `RestoreApplied`, requests a Company Records copy resynchronisation and re-reads each live engine instance for the tenants written after the restore point, and reports the reconciliations that need peer reads the service lacks.
- Sealing jobs, the decision step job:
  - the claim of sealed decisions older than 30 seconds with no completed step, the completion with the decider's identity, and the terminal failure `RETRY_WINDOW_ELAPSED` 24 hours after the seal;
  - a Tender Admin's replay of a `decision_step_completion` failure makes one attempt before it resolves the record, and a replay that leaves the step open writes a new `STEP_FAILED` record.
- Sealing jobs, the risk reconciler (`risk_reconciler`): claims up to 200 Assessing Tenders per run and computes each as the automatic computation does, so an unchanged input signature inserts nothing.
- Sealing jobs, the durability reconciler (`durability_reconciler`):
  - one tenant shard per run: each sealed or unattached artifact's object exists, is locked in compliance mode past today and carries a stored checksum equal to its `stored-hash` metadata, and its state has an entry; today's re-hash bucket is read again;
  - the orphan count lists the artifact bucket by prefix (a `ListSealed` call on the sealed-object adapter), leaving out objects of purged Tenders;
  - the gauges `durability_mismatches`, `approval_orphan_sealed_objects` and `shard_last_success_timestamp_seconds`, pushed under a group keyed by cronjob and shard;
  - the orphan query takes the Tender from the artifact's Deliverable or the Submission record (TS-G29) and counts a corrected record's `SubmissionCorrected` entry as its entry.
- Sealing jobs, the approval reconciler (`approval_reconciler`):
  - the stale-lease sweep: a claim of idempotency rows whose lease passed with no response, handed to the repair registered for each result type (`write.Sweep`, `port.StaleRepair`);
  - the repair of a Deliverable approval left between its sealed object and its effect transaction: the approval for a task the approver completed, the unattached attempt for a task another person completed or that was reassigned, nothing for a task still open, and the release of the row when no sealed object exists. The approver comes from the object's metadata, and the reconciler never completes a step;
  - a call-then-commit request names its row at its claim (`write.Remote.Pending`), and the sweep deletes the row of a stale quarantine retry so the Tender Admin's retry runs from the start;
  - a grant request stores its Tender, person, level and caller, encrypted, in the idempotency row's `pending_protected` with its result type at the claim (`write.Pending.Protected`); the sweep runs the second transaction of a grant the Tender ACL Service holds at that level and releases the row of one it does not;
  - a revoke request stores its request the same way; the sweep runs the second transaction of a revoke whose grant is gone (the entry, the holder's `TenderGrantRequired` events and `TenderAccessRevoked`) and releases the row of a grant still held;
  - a grant kept at a restriction stores its request at the restricting transaction's claim; the sweep runs the second transaction of one the Tender ACL Service holds, and deletes the row of one it does not, telling its holder with `TenderGrantRequired` (§7.1.27).
