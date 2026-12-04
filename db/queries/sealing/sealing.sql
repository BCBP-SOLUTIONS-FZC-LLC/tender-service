-- Queries of the sealing module (LLD section 4). 56 queries.
-- Row-level security supplies the tenant; every tenant-scoped query still filters by tenant_id.

-- ---------- Decisions ----------

-- name: ListDecisionsByTender :many
-- Decisions tab of a Tender, newest first.
SELECT * FROM decision_record
WHERE tenant_id = sqlc.arg(tenant_id)
  AND tender_id = sqlc.arg(tender_id)
  AND (sqlc.narg(kind)::decision_kind IS NULL OR kind = sqlc.narg(kind)::decision_kind)
  AND (sqlc.narg(state)::decision_state IS NULL OR state = sqlc.narg(state)::decision_state)
  AND (sqlc.narg(cursor_taken_at)::timestamptz IS NULL
       OR (taken_at, id) < (sqlc.narg(cursor_taken_at)::timestamptz, sqlc.narg(cursor_id)::uuid))
ORDER BY taken_at DESC, id DESC
LIMIT sqlc.arg(page_size);

-- name: GetDecision :one
SELECT * FROM decision_record
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: GetDecisionForUpdate :one
-- Locks the decision row for an approval, a cancellation or a sealing.
SELECT * FROM decision_record
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id)
FOR UPDATE;

-- name: ListDecisionApprovals :many
SELECT id, decision_id, approver_role, department_id, role_level, approved_by_subject_id, approved_at, auth_time, warnings
FROM decision_approval
WHERE tenant_id = sqlc.arg(tenant_id) AND decision_id = sqlc.arg(decision_id)
ORDER BY id;

-- name: ListDecisionApprovalsForDecisions :many
-- One read for the slots of a page of decisions.
SELECT id, decision_id, approver_role, department_id, role_level, approved_by_subject_id, approved_at, auth_time, warnings
FROM decision_approval
WHERE tenant_id = sqlc.arg(tenant_id) AND decision_id = ANY(sqlc.arg(decision_ids)::text[]::uuid[])
ORDER BY decision_id, id;

-- name: ListDecisionsWaitingOnMe :many
-- The cross-Tender work list of one approver. A slot matches a role slot when the caller holds the role, and a department
-- slot when the caller holds the named level or a higher one in that department. The caller's departments arrive as a JSON
-- array of {department_id, level} taken from x-departments. Oldest decision first. Restricted Tenders are filtered per item afterwards.
SELECT d.id AS decision_id, d.tender_id, d.kind, d.outcome, d.taken_at, d.accountable_subject_id, d.deliverable_id,
       d.package_id, d.invitation_id, da.id AS slot_id, da.approver_role, da.department_id, da.role_level,
       t.title AS tender_title, t.restricted AS tender_restricted, t.estimated_value, t.estimated_value_currency
FROM decision_approval da
JOIN decision_record d ON d.tenant_id = da.tenant_id AND d.id = da.decision_id
JOIN tender t ON t.tenant_id = d.tenant_id AND t.id = d.tender_id
WHERE da.tenant_id = sqlc.arg(tenant_id)
  AND da.approved_at IS NULL
  AND d.state = 'awaiting_approval'
  AND (
        (da.approver_role IS NOT NULL AND da.approver_role = ANY(sqlc.arg(roles)::text[]))
        OR (da.department_id IS NOT NULL AND EXISTS (
              SELECT 1
              FROM jsonb_array_elements(sqlc.arg(caller_departments)::jsonb) AS m(e)
              WHERE (m.e ->> 'department_id')::uuid = da.department_id
                AND (CASE m.e ->> 'level' WHEN 'preparator' THEN 1 WHEN 'reviewer' THEN 2 WHEN 'approver' THEN 3 ELSE 0 END)
                    >= (CASE da.role_level WHEN 'preparator' THEN 1 WHEN 'reviewer' THEN 2 WHEN 'approver' THEN 3 ELSE 4 END)))
      )
  AND (sqlc.narg(cursor_taken_at)::timestamptz IS NULL
       OR (d.taken_at, da.id) > (sqlc.narg(cursor_taken_at)::timestamptz, sqlc.narg(cursor_slot_id)::uuid))
ORDER BY d.taken_at, da.id
LIMIT sqlc.arg(page_size);

-- name: CountDecisionsWaitingOnMe :one
-- The badge count of the work list. Slots on restricted Tenders appear in the list after the per-item grant check and are
-- not counted here.
SELECT count(*) AS waiting
FROM decision_approval da
JOIN decision_record d ON d.tenant_id = da.tenant_id AND d.id = da.decision_id
JOIN tender t ON t.tenant_id = d.tenant_id AND t.id = d.tender_id
WHERE da.tenant_id = sqlc.arg(tenant_id)
  AND NOT t.restricted
  AND da.approved_at IS NULL
  AND d.state = 'awaiting_approval'
  AND (
        (da.approver_role IS NOT NULL AND da.approver_role = ANY(sqlc.arg(roles)::text[]))
        OR (da.department_id IS NOT NULL AND EXISTS (
              SELECT 1
              FROM jsonb_array_elements(sqlc.arg(caller_departments)::jsonb) AS m(e)
              WHERE (m.e ->> 'department_id')::uuid = da.department_id
                AND (CASE m.e ->> 'level' WHEN 'preparator' THEN 1 WHEN 'reviewer' THEN 2 WHEN 'approver' THEN 3 ELSE 0 END)
                    >= (CASE da.role_level WHEN 'preparator' THEN 1 WHEN 'reviewer' THEN 2 WHEN 'approver' THEN 3 ELSE 4 END)))
      );

-- name: InsertDecisionRecord :one
-- A decision is born sealed or awaiting_approval. For a sealed decision the seal columns are set in the same statement.
INSERT INTO decision_record (
  id, tenant_id, tender_id, kind, outcome, state, stage_id, step_key, deliverable_id, offer_round, package_id,
  invitation_id, risk_profile_id, accountable_subject_id, taken_at, auth_time, inputs, rationale_hash,
  canonical_hash, seal, seal_key_version, timestamp_token, sealed_at, protected
) VALUES (
  sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(tender_id), sqlc.arg(kind), sqlc.arg(outcome), sqlc.arg(state),
  sqlc.narg(stage_id), sqlc.narg(step_key), sqlc.narg(deliverable_id), sqlc.narg(offer_round), sqlc.narg(package_id),
  sqlc.narg(invitation_id), sqlc.narg(risk_profile_id), sqlc.arg(accountable_subject_id), sqlc.arg(taken_at),
  sqlc.arg(auth_time), sqlc.arg(inputs)::jsonb, sqlc.arg(rationale_hash),
  sqlc.narg(canonical_hash), sqlc.narg(seal), sqlc.narg(seal_key_version), sqlc.narg(timestamp_token),
  sqlc.narg(sealed_at), sqlc.arg(protected)
) RETURNING id, record_version, created_at;

-- name: InsertDecisionApproval :exec
INSERT INTO decision_approval (id, tenant_id, decision_id, approver_role, department_id, role_level)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(decision_id), sqlc.narg(approver_role), sqlc.narg(department_id),
        sqlc.narg(role_level));

-- name: FillDecisionApproval :one
-- Fills one open slot. No row comes back when the slot is already filled.
UPDATE decision_approval
SET approved_by_subject_id = sqlc.arg(approver_subject_id), approved_at = sqlc.arg(approved_at), auth_time = sqlc.arg(auth_time),
    warnings = sqlc.arg(warnings)::text[]
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND decision_id = sqlc.arg(decision_id) AND approved_at IS NULL
RETURNING id, record_version;

-- name: CountOpenDecisionApprovals :one
SELECT count(*) AS open_slots
FROM decision_approval
WHERE tenant_id = sqlc.arg(tenant_id) AND decision_id = sqlc.arg(decision_id) AND approved_at IS NULL;

-- name: SealAwaitingDecision :one
-- The last approval seals the decision. The trigger freezes the row afterwards.
UPDATE decision_record
SET state = 'sealed', canonical_hash = sqlc.arg(canonical_hash), seal = sqlc.arg(seal),
    seal_key_version = sqlc.arg(seal_key_version), timestamp_token = sqlc.arg(timestamp_token), sealed_at = sqlc.arg(sealed_at)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND state = 'awaiting_approval'
RETURNING id, record_version;

-- name: CancelDecisionByAuthor :one
UPDATE decision_record
SET state = 'cancelled', cancelled_at = sqlc.arg(cancelled_at), cancelled_by_subject_id = sqlc.arg(cancelled_by_subject_id),
    cancel_reason = 'withdrawn_by_author'
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND state = 'awaiting_approval'
  AND accountable_subject_id = sqlc.arg(cancelled_by_subject_id)
RETURNING id, record_version;

-- name: CancelAwaitingDecisionsOnClose :many
-- Closing cascade: every awaiting decision of the Tender becomes cancelled with reason tender_closed.
UPDATE decision_record
SET state = 'cancelled', cancelled_at = sqlc.arg(cancelled_at), cancel_reason = 'tender_closed'
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND state = 'awaiting_approval'
RETURNING id, kind;

-- name: SetDecisionStepCompleted :one
UPDATE decision_record
SET step_completed_at = sqlc.arg(step_completed_at)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND state = 'sealed' AND step_completed_at IS NULL
RETURNING id;

-- name: SetDecisionStepTask :exec
-- The open task the decider completes is stored once, so a later attempt can read the task when it is no longer open.
UPDATE decision_record
SET step_task_id = sqlc.arg(step_task_id)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND state = 'sealed' AND step_completed_at IS NULL AND step_task_id IS NULL;

-- name: ClaimDecisionSteps :many
-- The decision step job's claim (§7.4.9 step 8): sealed decisions older than 30 seconds with no completion time and no terminal failure.
SELECT tenant_id::uuid AS tenant_id, decision_id::uuid AS decision_id
FROM claim_decision_steps(sqlc.arg(batch)::int, make_interval(secs => sqlc.arg(lease_seconds)::int));

-- name: ListDecisionsPendingStepCompletion :many
-- The claim of the decision step job, run inside the job claim function across tenants. A decision that already has a terminal-failure record is
-- skipped. A decision older than the retry window is reported as a terminal failure by the caller.
SELECT d.tenant_id, d.id, d.tender_id, d.kind, d.outcome, d.stage_id, d.step_key, d.accountable_subject_id, d.sealed_at
FROM decision_record d
WHERE d.state = 'sealed' AND d.step_completed_at IS NULL AND d.stage_id IS NOT NULL AND d.step_key IS NOT NULL
  AND d.sealed_at <= sqlc.arg(not_after)::timestamptz
  AND NOT EXISTS (SELECT 1 FROM terminal_failure f
                  WHERE f.tenant_id = d.tenant_id AND f.operation = 'decision_step_completion' AND f.subject_id = d.id)
  AND (sqlc.narg(cursor_sealed_at)::timestamptz IS NULL OR (d.sealed_at, d.id) > (sqlc.narg(cursor_sealed_at)::timestamptz, sqlc.narg(cursor_id)::uuid))
ORDER BY d.sealed_at, d.id
LIMIT sqlc.arg(page_size);

-- name: RedactDecisionRationale :exec
-- Retention purge role only. Replaces protected with the redaction marker on a person's erasure request.
UPDATE decision_record SET protected = sqlc.arg(redaction_marker)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: GetLatestSealedPriceDecision :one
-- For the price-decision rule at approval and for the staleness read. offer_round is the current round of the offer.
SELECT id, deliverable_id, offer_round, taken_at, sealed_at, inputs
FROM decision_record
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND kind = 'price' AND state = 'sealed'
  AND deliverable_id = sqlc.arg(deliverable_id) AND offer_round = sqlc.arg(offer_round)
ORDER BY sealed_at DESC, id DESC
LIMIT 1;

-- name: CountSealedRevisedOfferMakes :one
-- Offer round = 1 + the number of sealed revised-offer decisions with outcome make.
SELECT count(*) AS makes
FROM decision_record
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND kind = 'revised_offer'
  AND outcome = 'make' AND state = 'sealed';

-- name: GetBidOrNoBidDecision :one
-- The one live bid or no_bid decision of a Tender (the unique partial index ignores cancelled ones).
SELECT id, kind, state, taken_at FROM decision_record
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND kind IN ('bid', 'no_bid') AND state <> 'cancelled';

-- name: GetApprovalLimits :one
-- The tenant's approval limits, read with a decision (§2.18.9). A tenant with no settings row has none.
SELECT approval_limits FROM tenant_settings WHERE tenant_id = sqlc.arg(tenant_id);

-- name: GetRiskProfileRef :one
-- A named Risk Profile version of the Tender, for a bid or no-bid decision's inputs (§7.4.2 step 11).
SELECT id, version_no, score, rule_version FROM risk_profile
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND id = sqlc.arg(id);

-- ---------- Artifacts ----------

-- name: GetArtifact :one
SELECT * FROM artifact WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: GetArtifactForUpdate :one
SELECT * FROM artifact WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) FOR UPDATE;

-- name: ListArtifactsByDeliverable :many
-- History of the renders and seals of one Deliverable, newest first. The id is a UUIDv7, so it sorts by creation time.
SELECT id, deliverable_id, rendering_template, state, source_versions, rendered_hash, sealed_hash, embedded_file_hash,
       approver_subject_id, approver_department_id, signature_image_hash, auth_time, sealing_key_version, sealed_at, created_at,
       record_version
FROM artifact
WHERE tenant_id = sqlc.arg(tenant_id) AND deliverable_id = sqlc.arg(deliverable_id)
  AND (sqlc.narg(state)::artifact_state IS NULL OR state = sqlc.narg(state)::artifact_state)
  AND (sqlc.narg(cursor_id)::uuid IS NULL OR id < sqlc.narg(cursor_id)::uuid)
ORDER BY id DESC
LIMIT sqlc.arg(page_size);

-- name: GetRenderedArtifactForDeliverable :one
SELECT * FROM artifact
WHERE tenant_id = sqlc.arg(tenant_id) AND deliverable_id = sqlc.arg(deliverable_id) AND state = 'rendered';

-- name: GetSealedArtifactForDeliverable :one
-- The latest sealed artifact of a Deliverable.
SELECT * FROM artifact
WHERE tenant_id = sqlc.arg(tenant_id) AND deliverable_id = sqlc.arg(deliverable_id) AND state = 'sealed'
ORDER BY sealed_at DESC, id DESC
LIMIT 1;

-- name: VoidRenderedArtifact :one
-- Runs first in a new render, and in the transaction of a return, an abandon or a content change.
UPDATE artifact SET state = 'voided'
WHERE tenant_id = sqlc.arg(tenant_id) AND deliverable_id = sqlc.arg(deliverable_id) AND state = 'rendered'
RETURNING *;

-- name: InsertRenderedArtifact :one
INSERT INTO artifact (id, tenant_id, deliverable_id, rendering_template, state, source_versions, rendered_object_key, rendered_hash)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(deliverable_id), sqlc.arg(rendering_template), 'rendered',
        sqlc.arg(source_versions)::jsonb, sqlc.arg(rendered_object_key), sqlc.arg(rendered_hash))
RETURNING *;

-- name: SealArtifact :one
-- The approval transaction after the Workflow Engine completed the step.
UPDATE artifact
SET state = 'sealed', sealed_object_key = sqlc.arg(sealed_object_key), sealed_hash = sqlc.arg(sealed_hash),
    embedded_file_hash = sqlc.narg(embedded_file_hash), approver_subject_id = sqlc.arg(approver_subject_id),
    approver_department_id = sqlc.arg(approver_department_id), signature_image_hash = sqlc.arg(signature_image_hash),
    auth_time = sqlc.arg(auth_time), sealing_key_version = sqlc.arg(sealing_key_version), sealed_at = sqlc.arg(sealed_at),
    protected = sqlc.arg(protected)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND state = 'rendered'
RETURNING id, record_version;

-- name: MarkArtifactUnattached :one
-- The seal was made and the Workflow Engine answered that the step had already moved.
UPDATE artifact
SET state = 'unattached', sealed_object_key = sqlc.arg(sealed_object_key), sealed_hash = sqlc.arg(sealed_hash),
    embedded_file_hash = sqlc.narg(embedded_file_hash), approver_subject_id = sqlc.arg(approver_subject_id),
    approver_department_id = sqlc.arg(approver_department_id), signature_image_hash = sqlc.arg(signature_image_hash),
    auth_time = sqlc.arg(auth_time), sealing_key_version = sqlc.arg(sealing_key_version), sealed_at = sqlc.arg(sealed_at),
    protected = sqlc.arg(protected)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND state = 'rendered'
RETURNING id, record_version;

-- name: ListStaleApprovalAttempts :many
-- The claim of the approval reconciler's stale-lease sweep, run inside the job claim function across tenants. The job then
-- repairs each row under the loop role `tender_loop` with the row's tenant set. A call-then-commit request inserts its
-- idempotency row first with a lease, its result type and the id of the row it acts on as result_id. A row whose lease
-- passed with no response status is a request that may have reached its peer and died before the database write.
SELECT tenant_id, idempotency_key, result_type, result_id, lease_until
FROM idempotency_key
WHERE result_type IN ('artifact_approval', 'step_completion', 'step_deferral', 'access_grant', 'access_revoke', 'quarantine_retry')
  AND response_status IS NULL AND lease_until IS NOT NULL
  AND lease_until < sqlc.arg(lease_before)::timestamptz
  AND expires_at > now()
ORDER BY lease_until
LIMIT sqlc.arg(page_size);


-- name: ListSealedArtifactsForDurabilityCheck :many
-- The durability reconciler walks one tenant of its shard at a time, under the loop role `tender_loop` with that tenant set,
-- by keyset on artifact id within the run. No cursor is kept between runs.
SELECT tenant_id, id, sealed_object_key, sealed_hash, state, sealed_at
FROM artifact
WHERE tenant_id = sqlc.arg(tenant_id) AND state IN ('sealed', 'unattached') AND sealed_at < sqlc.arg(sealed_before)::timestamptz
  AND (sqlc.narg(cursor_id)::uuid IS NULL OR id > sqlc.narg(cursor_id)::uuid)
ORDER BY id
LIMIT sqlc.arg(page_size);

-- name: ListArtifactsDueForRehash :many
-- The re-hash sample of one tenant in its shard's daily durability run: sealed and unattached artifacts whose bucket,
-- the first four bytes of SHA-256(artifact id) as an unsigned integer modulo 364, equals the day of the year modulo 364.
-- Paged by keyset on id within the run.
SELECT id, sealed_object_key, sealed_hash
FROM artifact
WHERE tenant_id = sqlc.arg(tenant_id) AND state IN ('sealed', 'unattached')
  AND (('x' || substr(encode(sha256(id::text::bytea), 'hex'), 1, 8))::bit(32)::bigint % 364)
      = (extract(doy FROM now() AT TIME ZONE 'UTC')::int % 364)
  AND (sqlc.narg(after_id)::uuid IS NULL OR id > sqlc.narg(after_id)::uuid)
ORDER BY id
LIMIT sqlc.arg(page_size);

-- name: ClaimDurabilityShardTenants :many
-- The tenants of the run's shard that hold a sealed or unattached artifact (§7.4.14 step 9).
SELECT tenant_id::uuid AS tenant_id FROM claim_durability_shard_tenants(sqlc.arg(shard)::int);

-- name: ListArtifactsWithoutEntry :many
-- The artifacts of the page that the Tender's chain holds no entry for: ArtifactSealed for a sealed artifact and
-- ApprovalAttemptUnattached for an unattached one (§7.4.14 step 11).
SELECT a.id
FROM artifact a
JOIN deliverable d ON d.tenant_id = a.tenant_id AND d.id = a.deliverable_id
WHERE a.tenant_id = sqlc.arg(tenant_id) AND a.id = ANY(sqlc.arg(artifact_ids)::text[]::uuid[]) AND a.state IN ('sealed', 'unattached')
  AND NOT EXISTS (
    SELECT 1 FROM evidence_log e
    WHERE e.tenant_id = a.tenant_id AND e.chain_key = d.tender_id
      AND e.entry_type = CASE a.state WHEN 'sealed' THEN 'ArtifactSealed' ELSE 'ApprovalAttemptUnattached' END
      AND e.payload ->> 'artifact_id' = a.id::text);

-- name: ListObjectsWithoutEntry :many
-- The ids of listed sealed objects that no evidence entry records: the Tender's chain, found through the artifact's
-- Deliverable or the Submission record, holds no ArtifactSealed, ApprovalAttemptUnattached, SubmissionRecorded or
-- SubmissionCorrected entry for the id. An object no row names has no chain and is kept. Reads no idempotency row.
SELECT x.id::uuid AS id
FROM unnest(sqlc.arg(object_ids)::text[]::uuid[]) AS x(id)
LEFT JOIN artifact a ON a.tenant_id = sqlc.arg(tenant_id) AND a.id = x.id
LEFT JOIN deliverable d ON d.tenant_id = a.tenant_id AND d.id = a.deliverable_id
LEFT JOIN submission_record r ON r.tenant_id = sqlc.arg(tenant_id) AND r.id = x.id
WHERE NOT EXISTS (
  SELECT 1 FROM evidence_log e
  WHERE e.tenant_id = sqlc.arg(tenant_id) AND e.chain_key = COALESCE(d.tender_id, r.tender_id)
    AND e.entry_type IN ('ArtifactSealed', 'ApprovalAttemptUnattached', 'SubmissionRecorded', 'SubmissionCorrected')
    AND COALESCE(e.payload ->> 'artifact_id', e.payload ->> 'submission_id') = x.id::text);

-- name: ListPurgedTenders :many
-- Of the Tenders an object's metadata names, those with a TenderPurged entry in the tenant chain (§7.4.14 step 13).
SELECT DISTINCT (p.payload ->> 'tender_id')::uuid AS tender_id
FROM evidence_log p
WHERE p.tenant_id = sqlc.arg(tenant_id) AND p.chain_key = sqlc.arg(tenant_id) AND p.entry_type = 'TenderPurged'
  AND p.payload ->> 'tender_id' = ANY(sqlc.arg(tender_ids)::text[]);

-- ---------- Submissions ----------

-- name: ListSubmissionsByTender :many
-- The Tender's Submission records, newest sent first. Corrected records are hidden unless include_corrected is true.
SELECT s.id, s.kind, s.channel, s.sent_at, s.issued_by_subject_id, s.envelope, s.submission_group_id, s.revises_submission_id,
       s.corrects_submission_id, s.package_id, s.about_document_version_id, s.proof_document_version_id,
       s.included_artifact_ids, s.sealed_hash, s.created_at,
       EXISTS (SELECT 1 FROM submission_record c WHERE c.corrects_submission_id = s.id) AS corrected
FROM submission_record s
WHERE s.tenant_id = sqlc.arg(tenant_id) AND s.tender_id = sqlc.arg(tender_id)
  AND (sqlc.narg(kind)::submission_kind IS NULL OR s.kind = sqlc.narg(kind)::submission_kind)
  AND (sqlc.narg(package_id)::uuid IS NULL OR s.package_id = sqlc.narg(package_id)::uuid)
  AND (sqlc.arg(include_corrected)::boolean OR NOT EXISTS (SELECT 1 FROM submission_record c WHERE c.corrects_submission_id = s.id))
  AND (sqlc.narg(cursor_sent_at)::timestamptz IS NULL
       OR (s.sent_at, s.id) < (sqlc.narg(cursor_sent_at)::timestamptz, sqlc.narg(cursor_id)::uuid))
ORDER BY s.sent_at DESC, s.id DESC
LIMIT sqlc.arg(page_size);

-- name: GetSubmission :one
SELECT s.*, EXISTS (SELECT 1 FROM submission_record c WHERE c.corrects_submission_id = s.id) AS corrected
FROM submission_record s
WHERE s.tenant_id = sqlc.arg(tenant_id) AND s.id = sqlc.arg(id);

-- name: ResolveCurrentSubmission :one
-- Follows the correction line from any record to the current one: the record that no later record corrects.
WITH RECURSIVE line AS (
  SELECT s0.id, 0 AS depth FROM submission_record s0 WHERE s0.tenant_id = sqlc.arg(tenant_id) AND s0.id = sqlc.arg(id)
  UNION ALL
  SELECT c.id, line.depth + 1
  FROM line JOIN submission_record c ON c.tenant_id = sqlc.arg(tenant_id) AND c.corrects_submission_id = line.id
)
SELECT id FROM line ORDER BY depth DESC LIMIT 1;

-- name: InsertSubmissionRecord :one
INSERT INTO submission_record (
  id, tenant_id, tender_id, kind, channel, sent_at, issued_by_subject_id, envelope, submission_group_id,
  revises_submission_id, corrects_submission_id, package_id, about_document_version_id, proof_document_version_id,
  included_artifact_ids, submission_package_id, submission_package_hash, sealed_object_key, sealed_hash, source
) SELECT
  sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(tender_id), sqlc.arg(kind), sqlc.arg(channel), sqlc.arg(sent_at),
  sqlc.arg(issued_by_subject_id), sqlc.narg(envelope), sqlc.narg(submission_group_id), sqlc.narg(revises_submission_id),
  sqlc.narg(corrects_submission_id), sqlc.narg(package_id), sqlc.narg(about_document_version_id),
  sqlc.narg(proof_document_version_id), sqlc.arg(included_artifact_ids)::text[]::uuid[],
  sqlc.narg(submission_package_id), sqlc.narg(submission_package_hash), sqlc.arg(sealed_object_key), sqlc.arg(sealed_hash),
  sqlc.arg(source)
-- A main or revised offer inserts nothing when its package is no longer assembled.
WHERE sqlc.narg(submission_package_id)::uuid IS NULL OR EXISTS (
  SELECT 1 FROM submission_package p
  WHERE p.tenant_id = sqlc.arg(tenant_id) AND p.tender_id = sqlc.arg(tender_id)
    AND p.id = sqlc.narg(submission_package_id) AND p.state = 'assembled')
RETURNING id, created_at;

-- name: GetFirstMainOfferSentAt :one
-- The Tender's first submission time: the earliest sent time among current main-offer records.
SELECT min(s.sent_at)::timestamptz AS first_sent_at
FROM submission_record s
WHERE s.tenant_id = sqlc.arg(tenant_id) AND s.tender_id = sqlc.arg(tender_id) AND s.kind = 'main_offer'
  AND NOT EXISTS (SELECT 1 FROM submission_record c WHERE c.corrects_submission_id = s.id);

-- name: ListCurrentMainOfferRecords :many
-- Current main-offer records, used to decide whether both envelopes of a two-envelope submission are recorded.
SELECT s.id, s.envelope, s.submission_group_id, s.sent_at
FROM submission_record s
WHERE s.tenant_id = sqlc.arg(tenant_id) AND s.tender_id = sqlc.arg(tender_id) AND s.kind = 'main_offer'
  AND NOT EXISTS (SELECT 1 FROM submission_record c WHERE c.corrects_submission_id = s.id)
ORDER BY s.sent_at, s.id;

-- name: ListVendorIssuesForPackage :many
-- Every issue sent to the vendors of a package: the enquiry and each addendum passed on.
SELECT s.id, s.sent_at, s.channel, s.about_document_version_id, s.sealed_hash, s.issued_by_subject_id
FROM submission_record s
WHERE s.tenant_id = sqlc.arg(tenant_id) AND s.package_id = sqlc.arg(package_id) AND s.kind = 'vendor_package'
  AND NOT EXISTS (SELECT 1 FROM submission_record c WHERE c.corrects_submission_id = s.id)
ORDER BY s.sent_at, s.id;

-- name: ListProposedVendorIssuesForTender :many
-- Pairs of a client addendum or clarification document and an open package that no vendor-package record names yet.
-- addendum_roles are the document roles the Domain Profile marks as client addenda or clarifications.
SELECT dv.id AS document_version_id, dv.document_id, dv.version_no, dv.received_at, dv.name AS document_name,
       p.id AS package_id, p.name AS package_name, p.round, p.state AS package_state, p.offer_due_at
FROM document_version dv
JOIN package p ON p.tenant_id = dv.tenant_id AND p.tender_id = dv.tender_id
WHERE dv.tenant_id = sqlc.arg(tenant_id) AND dv.tender_id = sqlc.arg(tender_id)
  AND dv.deleted_at IS NULL AND dv.purged_at IS NULL
  AND dv.package_id IS NULL AND dv.vendor_id IS NULL AND dv.partner_id IS NULL
  AND dv.document_role = ANY(sqlc.arg(addendum_roles)::text[])
  AND p.state IN ('drafting', 'issued', 'offers_received', 'under_evaluation')
  AND NOT EXISTS (
        SELECT 1 FROM submission_record s
        WHERE s.tenant_id = dv.tenant_id AND s.kind = 'vendor_package' AND s.package_id = p.id
          AND s.about_document_version_id = dv.id)
ORDER BY dv.received_at, dv.id, p.id;

-- ---------- Counterparty responses ----------

-- name: ListResponsesByTender :many
-- Responses newest received first. Superseded responses are hidden unless include_superseded is true.
SELECT r.id, r.kind, r.submission_id, r.document_version_id, r.received_at, r.recorded_by_subject_id, r.favourable,
       r.award_kind, r.awarded_on, r.contract_value, r.currency, r.reason_category, r.competitors, r.requested_valid_until,
       r.supersedes_response_id, r.created_at,
       EXISTS (SELECT 1 FROM counterparty_response c WHERE c.supersedes_response_id = r.id) AS superseded
FROM counterparty_response r
WHERE r.tenant_id = sqlc.arg(tenant_id) AND r.tender_id = sqlc.arg(tender_id)
  AND (sqlc.narg(kind)::response_kind IS NULL OR r.kind = sqlc.narg(kind)::response_kind)
  AND (sqlc.arg(include_superseded)::boolean OR NOT EXISTS (SELECT 1 FROM counterparty_response c WHERE c.supersedes_response_id = r.id))
  AND (sqlc.narg(cursor_received_at)::timestamptz IS NULL
       OR (r.received_at, r.id) < (sqlc.narg(cursor_received_at)::timestamptz, sqlc.narg(cursor_id)::uuid))
ORDER BY r.received_at DESC, r.id DESC
LIMIT sqlc.arg(page_size);

-- name: GetResponse :one
SELECT r.*, EXISTS (SELECT 1 FROM counterparty_response c WHERE c.supersedes_response_id = r.id) AS superseded
FROM counterparty_response r
WHERE r.tenant_id = sqlc.arg(tenant_id) AND r.id = sqlc.arg(id);

-- name: InsertCounterpartyResponse :one
INSERT INTO counterparty_response (
  id, tenant_id, tender_id, kind, submission_id, document_version_id, received_at, recorded_by_subject_id, favourable,
  award_kind, awarded_on, contract_value, currency, reason_category, competitors, requested_valid_until,
  supersedes_response_id, protected
) VALUES (
  sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(tender_id), sqlc.arg(kind), sqlc.narg(submission_id),
  sqlc.narg(document_version_id), sqlc.arg(received_at), sqlc.arg(recorded_by_subject_id), sqlc.narg(favourable),
  sqlc.narg(award_kind), sqlc.narg(awarded_on), sqlc.narg(contract_value), sqlc.narg(currency), sqlc.narg(reason_category),
  sqlc.arg(competitors)::jsonb, sqlc.narg(requested_valid_until), sqlc.narg(supersedes_response_id), sqlc.narg(protected)
) RETURNING id, created_at;

-- name: GetCurrentAwardResponse :one
-- The current award of a Tender: the award response that no later response supersedes.
SELECT r.* FROM counterparty_response r
WHERE r.tenant_id = sqlc.arg(tenant_id) AND r.tender_id = sqlc.arg(tender_id) AND r.kind = 'award'
  AND NOT EXISTS (SELECT 1 FROM counterparty_response c WHERE c.supersedes_response_id = r.id)
ORDER BY r.received_at DESC, r.id DESC
LIMIT 1;

-- name: GetCurrentResponseOfKind :one
SELECT r.id, r.kind, r.favourable, r.requested_valid_until, r.received_at FROM counterparty_response r
WHERE r.tenant_id = sqlc.arg(tenant_id) AND r.tender_id = sqlc.arg(tender_id) AND r.kind = sqlc.arg(kind)
  AND NOT EXISTS (SELECT 1 FROM counterparty_response c WHERE c.supersedes_response_id = r.id)
ORDER BY r.received_at DESC, r.id DESC
LIMIT 1;

-- ---------- Risk Profile ----------

-- name: GetLatestRiskProfile :one
SELECT * FROM risk_profile
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id)
ORDER BY version_no DESC
LIMIT 1;

-- name: GetRiskProfileByVersion :one
SELECT * FROM risk_profile
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND version_no = sqlc.arg(version_no);

-- name: ListRiskProfileVersions :many
SELECT id, version_no, kti_version_id, rule_version, score, recommend_bid, created_at
FROM risk_profile
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id)
  AND (sqlc.narg(cursor_version_no)::int IS NULL OR version_no < sqlc.narg(cursor_version_no)::int)
ORDER BY version_no DESC
LIMIT sqlc.arg(page_size);

-- name: InsertRiskProfile :one
-- The caller holds the Tender row lock, so the next version number cannot collide.
INSERT INTO risk_profile (id, tenant_id, tender_id, version_no, kti_version_id, rule_version, score, factors, recommend_bid, inputs)
SELECT sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(tender_id),
       COALESCE((SELECT max(version_no) FROM risk_profile WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id)), 0) + 1,
       sqlc.arg(kti_version_id), sqlc.arg(rule_version), sqlc.arg(score), sqlc.arg(factors)::jsonb, sqlc.arg(recommend_bid),
       sqlc.arg(inputs)::jsonb
RETURNING id, version_no, created_at;

-- name: GetLatestKtiVersionId :one
SELECT id, version_no FROM kti_version
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id)
ORDER BY version_no DESC
LIMIT 1;

-- name: ListAssessingTendersForRiskCheck :many
-- The claim across tenants, run inside the job claim function. The risk reconciler: Assessing Tenders with their latest Key Tender Information version and
-- the inputs of their latest Risk Profile. The caller recomputes the input signature and inserts a version when it differs.
SELECT t.tenant_id, t.id AS tender_id, t.client_id, k.id AS latest_kti_version_id,
       rp.id AS latest_risk_profile_id, rp.kti_version_id AS risk_kti_version_id, rp.rule_version AS risk_rule_version,
       rp.inputs AS risk_inputs
FROM tender t
JOIN LATERAL (SELECT id FROM kti_version k WHERE k.tenant_id = t.tenant_id AND k.tender_id = t.id ORDER BY version_no DESC LIMIT 1) k ON true
LEFT JOIN LATERAL (SELECT id, kti_version_id, rule_version, inputs FROM risk_profile r
                   WHERE r.tenant_id = t.tenant_id AND r.tender_id = t.id ORDER BY version_no DESC LIMIT 1) rp ON true
WHERE t.state = 'assessing'
  AND (sqlc.narg(cursor_tenant_id)::uuid IS NULL OR (t.tenant_id, t.id) > (sqlc.narg(cursor_tenant_id)::uuid, sqlc.narg(cursor_tender_id)::uuid))
ORDER BY t.tenant_id, t.id
LIMIT sqlc.arg(page_size);

-- name: ListActiveDeviationsForRisk :many
-- Items that are not withdrawn and are contract-review deviations or matrix items stating a deviation: the deviation input of
-- the Risk Profile.
SELECT id, from_contract_review, statement, field_key, position_result, handling
FROM compliance_item
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND (from_contract_review OR statement = 'deviates')
  AND withdrawn_at IS NULL
ORDER BY id;

-- name: ListOutcomesForClient :many
-- Earlier outcomes with the same client: the history input of the Risk Profile. Outcomes of restricted Tenders are left out.
SELECT tender_id, final_state, closed_on, reason_category, estimated_value, awarded_value, currency
FROM tender_outcome
WHERE tenant_id = sqlc.arg(tenant_id) AND client_id = sqlc.arg(client_id) AND NOT restricted
ORDER BY closed_on DESC, id DESC
LIMIT sqlc.arg(page_size);
