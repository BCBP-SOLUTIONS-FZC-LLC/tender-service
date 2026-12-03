# Questions and build gaps

This file records what the Tender Service LLD (`docs/lld/tender_service.md`, version 0.3) leaves open or contradicts, and what this repository did about it. The LLD is never edited here. The LLD owner folds the answers into the design repository.

Each entry has a status:

- **Open:** needs an answer from the LLD owner. The build follows the working choice stated in the entry until then.
- **Decided:** settled with the service owner. Recorded so that the LLD can catch up.
- **Gap:** work this repository owes. It is not a question for anyone else.

## A. Questions for the LLD owner

### TS-Q1. Platform library versions

- **Status:** Open.
- **LLD:** §17.1 pins `platform-gincommon` v2.7.0 and `platform-pgcommon` v2.0.2.
- **Build:** uses gincommon v2.8.0, pgcommon v2.1.0 and `platform-events` v2.4.0. These are the versions the Workflow services run.
- **Ask:** update §17.1 to these versions, or name a reason to stay on the older ones.

### TS-Q2. Audit library

- **Status:** Open.
- **LLD:** §17.1 rule 2 says the service uses no platform audit library. The evidence log is its record.
- **Implementation prompt:** asked for the audit library.
- **Build:** follows the LLD. No audit library is imported.
- **Ask:** confirm, so that the prompt can be corrected.

### TS-Q3. Order of the migrations

- **Status:** Open.
- **LLD:** the two sections disagree.
  - §3.12 says the events library's outbox and inbox migrations run **before** the service's consolidated initial migration.
  - §17.4 rule 3 says they run **after** it.
- **Build:** follows §3.12. The order is outbox, then inbox, then the service. The library's tables then exist when the service migration grants access on them.
- **Ask:** correct §17.4 rule 3.

### TS-Q4. All tables in the first migration

- **Status:** Decided, with the service owner, on 2026-12-03.
- **LLD:** §1.3 says phase 2 adds 14 tables.
- **Build:** the one consolidated initial migration creates all 47 tables in phase 1. Phases gate only routes, jobs, consumers, queues, peers and callers (`api/phases.yaml`, `internal/config`). Phase 2 then needs no schema migration of its own.
- **Ask:** reword §1.3 so that phases are described by routes and workloads, not by tables.

### TS-Q5. Role names for the outbox relay and the migration job

- **Status:** Open.
- **LLD:** names `tender_app`, `tender_loop`, `tender_system` and `tender_purge`. It does not name the role of the outbox relay pool or of the migration job.
- **Build:**
  - At start-up, the relay pool checks only that its role bypasses row-level security. The local name is `tender_relay` (`scripts/init-db.sql` and the database tests).
  - The migration job runs with the credential in `MIGRATION_DATABASE_URL_FILE` and does not check its role.
- **Ask:** name both roles and their attributes in §17.4.

### TS-Q6. Names of the peer timeout variables

- **Status:** Open.
- **LLD:** §17.7 names a peer's timeout `<PEER>_TIMEOUT`. A peer with two call classes gets `<PEER>_<CLASS>_TIMEOUT`, with `READ` and `WRITE` as the only examples. §16.1.2 gives several peers more than two classes, and §17.7 does not list the class names.
- **Build:** derives the class names from the §16.1.2 rows, with the §16.1.2 values as defaults (`peerTimeouts` in `internal/config/config.go`):

  | Peer | Classes |
  | :--- | :--- |
  | Workflow Execution | `READ`, `WRITE`, `DASHBOARD_READ` (300 ms) |
  | Tender ACL | `CHECK`, `LIST`, `WRITE` |
  | LLM Generation | `START`, `READ`, `STREAM_FIRST_FRAME`, `STREAM_FRAME_GAP` |
  | Domain Profile | `READ`, `DELETE` |
  | Company Records | `WRITE`, `READ`, `DELETE` |

- **Ask:** list each peer's class names in §17.7, so that the Helm values and the runbooks use the same names.

### TS-Q7. Required configuration by phase

- **Status:** Open.
- **LLD:** §17.7 marks variables as required per workload. It does not say what a phase 1 deployment does with variables for phase 2 or phase 3 peers, queues and callers.
- **Build:** a variable that serves only a later phase is not required while `DeployedPhase` is lower. This covers:
  - the Company Records queue;
  - the Company Records and Tender Reporting peers;
  - the Company Records, Reporting and mail-intake callers.

  Such a variable is not read until its phase is deployed.
- **Ask:** confirm, or state the rule in §17.7.

### TS-Q8. Error code raised by the Tender move check

- **Status:** Decided on 2026-12-03.
- **LLD:** the verified move function raises a plain exception, `illegal Tender move <from> to <to>`, with the default SQLSTATE P0001. Every other machine's move check raises 23514.
- **Build:** every refusal in the Tender move function now raises 23514 (check violation), as the other machines do. A Tender insert is checked as a move from `(none)`, so a Tender can only start in Received.
- **Ask:** carry both changes into the LLD generator's `triggers.sql`.

### TS-Q9. Row-level security on the events library's tables

- **Status:** Open.
- **LLD:** §17.1.3 makes `outbox_events`, `outbox_dead_letters` and `processed_events` library-owned. `outbox_dead_letters` carries `tenant_id`, but the library applies no row-level security to it.
- **Build:** leaves these tables as the library creates them. The test that every tenant table forces row-level security skips them.
- **Ask:** confirm that only the relay role, which bypasses row-level security anyway, reads these tables. If another role reads them, they need a policy.

### TS-Q10. Phase of each route

- **Status:** Open.
- **LLD:** §1.3 lists sections by phase. The OpenAPI file carries no phase.
- **Build:** `api/phases.yaml` maps each of the 199 operations to its endpoint card and phase: 138 in phase 1, 55 in phase 2 and 6 in phase 3. The map was built from the §1.3 lists. A parity test keeps the registered routes equal to the operations built for the deployed phases.
- **Ask:** add an `x-phase` extension to each operation in `tender_openapi.yaml`. The map could then be generated from the spec instead of kept by hand.

### TS-Q11. Variables that carry a CronJob's interval and staleness threshold

- **Status:** Open.
- **LLD:** every reconciler run pushes `job_interval_seconds` and `job_stale_after_seconds` (§15.5 rules 4 and 11). The chart values `cronjobs.<name>.intervalSeconds` and `.staleAfterSeconds` hold them (§17.9). §17.7 names no variable that hands them to the process.
- **Build:** the chart sets `JOB_INTERVAL_SECONDS` and `JOB_STALE_AFTER_SECONDS` on each CronJob. The job name is passed only as the `--job` argument.
- **Ask:** name the two variables in §17.7.

### TS-Q12. Defects in the verified schema, fixed in this repository

- **Status:** Decided on 2026-12-03. The fixes are in `db/migrations/000001_initial.up.sql`, each with a database test.
- **Found by:** the migration review of the initial schema.
- **Fixed here:**
  - **Grants:** the verified SQL granted full DML on every table to the application, loop and purge roles, and default privileges on future tables. Grants now follow the §3.2 role table per table class. The application and loop roles get INSERT and SELECT on the 7 log and immutable tables, SELECT on `state_transition`, and no DELETE on `tenant_departure`. The application role gets no rights on `key_destruction`.
  - **Evidence partitions:** they inherited the grants but not the parent's row-level security, so any role could read every tenant's evidence through a partition. Partitions now carry no grant to a service role.
  - **`submission_package_live_uq`:** it lacked the `NULLS NOT DISTINCT` and `WHERE state IN ('assembling','assembled')` of §3.6.
  - **`create_evidence_partitions`:** month bounds depended on the session time zone. The function now runs in UTC.
  - **`decision_freeze`:** it named two columns that `decision_record` does not have.
  - **Index parser:** the generator dropped `INCLUDE (...)`, `NULLS NOT DISTINCT` and the predicate that followed them, for four indexes (`submission_package_live_uq`, `deliverable_tender_live_idx`, `section_tender_current_version_idx`, `clarification_item_tender_open_idx`). It also put `tenant_id` first on eight indexes that claims and gauges read across tenants, where §3 lists the due column first.
- **Generator:** the same fixes were made in the LLD generator on 2026-12-03 (`roles.sql`, `triggers.sql`, and the index parser and cross-tenant index list in `modular.py`). Its SQL loads into PostgreSQL 18 and passes its probes, and the LLD text is unchanged. The repository migration and the generator output now agree index for index.

### TS-Q13. Points from the schema review that need the LLD

- **Status:** Open.
- **`chain_head` updates:** §3.2 gives the application role DML on source tables, which includes `chain_head`. The application role can therefore rewrite `last_hash` directly, outside the chain trigger. Ask: should only the security-definer chain trigger update `chain_head`?
- **Malformed tenant setting:** §3.2 says a malformed `app.tenant_id` yields no rows. The policies cast it to `uuid`, which raises 22P02 instead. Both fail closed. Ask: reword §3.2, or guard the cast.
- **Duplicate indexes:** §3.5 lists both `deliverable_tender_id_idx` and `deliverable_tender_idx` on `(tenant_id, tender_id, id)`. §3.3 lists `terminal_failure_open_idx` and `terminal_failure_open_all_idx` with the same predicate, which differ now that the second leads with `created_at`. Ask: drop `deliverable_tender_idx`.

### TS-Q14. Value form of the evidence hash input

- **Status:** Open.
- **LLD:** §3.9 lists the hash input fields and RFC 8785. It does not give the JSON form of each field.
- **Build:**
  - The hash input is one JSON object with the members `tenant_id`, `chain_key`, `seq`, `occurred_at`, `entry_type`, `actor`, `payload`, `caused_by_entry_id` and `prev_hash`.
  - `actor` is `{"kind", "subject_id"}`, and `caused_by_entry_id` is `null` when absent.
  - Identifiers are lowercase hyphenated UUID strings.
  - `occurred_at` is UTC with microseconds, `2006-01-02T15:04:05.000000Z`, the precision PostgreSQL stores.
  - A payload holds strings, booleans, null, integers up to 2^53 and arrays and objects of these. A fraction is refused.
  - A scheduled job's entry has actor kind `system`, the nil UUID as subject, and the marker `tender-service/<job>` of §7.3.27 in `actor_sub_at_time`, which is outside the hash.
- **Ask:** state the form in §3.9, so that the export verifier of §18.9 and any second writer compute the same hash. Name the column that holds a job's marker.

### TS-Q15. Payload shapes of most entry types

- **Status:** Open.
- **LLD:** §3.9 requires a closed payload shape per entry type. §7.3.27 lists the fields of 17 authoring types. The other 70 types of the vocabulary have no field list.
- **Build:** each module registers the shapes of the entry types it writes, taken from the columns its §3 tables and §7 logic name. An entry type with no registered shape is refused before the append.
- **Ask:** list the payload fields of every entry type, as §7.3.27 does for authoring.

### TS-Q16. Grants on new evidence partitions

- **Status:** Open.
- **LLD:** §3.9 Partitions says the schema owner sets default privileges, so each new partition gets every role's rights.
- **Build:** no default privileges are set, and partitions carry no grant to a service role (TS-Q12). A partition read directly skips the parent's row-level security, and a read through `evidence_log` checks only the parent's grants.
- **Ask:** replace the sentence in §3.9 with the rule that partitions are reached only through `evidence_log`.

### TS-Q17. Caller identity header and the Idempotency-Key bound

- **Status:** Open.
- **LLD:** §12.9 rule 2 compares "the caller principal in the forwarded client certificate" with the route's allow list. It does not name the header or the principal's form. §10.3 sets no bound on the `Idempotency-Key` value.
- **Build:**
  - The caller is read from `x-forwarded-client-cert`, the header the mesh sidecar sets. The `URI` of its last element is the immediate caller.
  - Its SPIFFE id, without `spiffe://`, is compared with the `CALLER_*` values, for example `cluster.local/ns/<namespace>/sa/<account>`.
  - A key longer than 255 bytes or holding a control character answers `400 VALIDATION_FAILED`.
- **Ask:** name the header and the principal form in §12.9, and state the key's bound in §12.10.

## B. Build gaps

### TS-G1. Database credential rotation

- **What happens today:** a pool reads its connection-string file once, when it opens. A credential rotated per §17.8 rule 2 is picked up only when the process restarts.
- **Cause:** `platform-pgcommon` v2.1.0 offers no hook to read the credential again when it reconnects.
- **Plan:** either rebuild the pool when the file changes, or ask the platform team for a hook in pgcommon.

### TS-G2. Evidence-log and idempotency queries

- **What happens today:** the verified query set has 374 queries in `db/queries/<module>/`. It leaves out the shared primitives its header assigns to the evidence group: the evidence-log append, the lock on the head of a chain, and the idempotency-key claim.
- **Plan:** write these queries in the evidence-log work item (M4), with their database tests.

### TS-G3. Move checks without a trigger

- **What happens today:** `state_transition` holds rows for about a dozen machines that no trigger reads, among them `document_lifecycle`, `addendum_assessment`, `tender_restriction`, `terminal_failure`, and `document_version.role_source` (§3.3, §3.4). A row can change state outside its legal moves, for example a resolved terminal failure can be reopened.
- **Plan:** each module's work item adds the trigger for its machines, with a move-table test.

### TS-G4. Rollback of the initial migration

- **What happens today:** the up migration revokes EXECUTE from PUBLIC on every function in the schema, including those of `pgcrypto`, `btree_gin` and the events library. The down migration does not restore those grants and leaves both extensions installed.
- **Plan:** no change. A rollback past the initial migration only happens in tests, which recreate the database.
