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

- **Status:** Open.
- **LLD:** the move function raises a plain exception, `illegal Tender move <from> to <to>`, with the default SQLSTATE P0001.
- **Effect on the build:** P0001 is shared by every plain `RAISE`. To tell an illegal move from any other plain error, the adapter has to match the message text.
- **Ask:** give the exception its own SQLSTATE, for example a class 23 code or a custom code. The adapter would then match on the code.
- **Until then:** the database test asserts P0001 together with the message.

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

## B. Build gaps

### TS-G1. Database credential rotation

- **What happens today:** a pool reads its connection-string file once, when it opens. A credential rotated per §17.8 rule 2 is picked up only when the process restarts.
- **Cause:** `platform-pgcommon` v2.1.0 offers no hook to read the credential again when it reconnects.
- **Plan:** either rebuild the pool when the file changes, or ask the platform team for a hook in pgcommon.

### TS-G2. Evidence-log and idempotency queries

- **What happens today:** the verified query set has 374 queries in `db/queries/<module>/`. It leaves out the shared primitives its header assigns to the evidence group: the evidence-log append, the lock on the head of a chain, and the idempotency-key claim.
- **Plan:** write these queries in the evidence-log work item (M4), with their database tests.
