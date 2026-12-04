# Changelog

All notable changes are listed here, newest first. Versions follow `VERSIONING.md`.

## Unreleased

### Added

- Service skeleton:
  - four binaries: server, worker, reconciler and migrate;
  - configuration per LLD §17.7, with secrets read from mounted files;
  - probes and RFC 9457 problem responses;
  - the error catalogue of LLD Appendix A;
  - route registration by phase, with parity tests against the OpenAPI file;
  - Makefile, CI workflows, Helm chart and local Docker Compose stack.
- Initial schema: one migration with all 47 tables, triggers, the legal-move table, roles, forced row-level security and the claim functions. The events library's outbox and inbox tables are created before it. Includes a database test suite on PostgreSQL 18.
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
  - decision approvals by further approvers, whose last approval seals the decision, and the waiting-on-me list and count (LLD 0.7 lists every kind in `WaitingDecision`).
- Go 1.27, for the patched BER parser of the CMS and timestamp libraries.
- Inbound handlers gain an after-commit step: a task reassigned on a restricted Tender and a revoked member's open tasks publish `TenderGrantRequired`, and `MembershipRevoked` removes the user from live Automation run recipients;
  - database triggers for the two-person rule and for the comment, Automation run and addendum assessment machines.
- Commercial Records, compliance items (phase 1):
  - the compliance item list, detail, creation, update, withdrawal and return, with the roles of LLD §2.18.8 (a Contracts approver helper joins the Tender gate), the references checked against the Tender, the wording stored as a protected object, and `ComplianceItemWithdrawn` and `ComplianceItemRestored` in the Tender's chain;
  - an update clears a field on an explicit null, and a withdrawal or return matches the record version;
  - a caller-side port for the Risk Profile recompute, asked after a deviation write and after a change of a risk-bearing key field (a field a factor of `compliance.risk_rules` names); it is not wired yet.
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