-- Queries of the authoring module (LLD section 4).
-- Row-level security supplies the tenant; every tenant-scoped query still filters by tenant_id.

-- Tender and Stage lookups used by every authoring use case
------------------------------------------------------------------------------------------------

-- name: GetTenderForAuthoring :one
SELECT id, state, held_from_state, restricted, clarification_deadline, departments_version, terminal_at, regime, structure
FROM tender
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(tender_id);

-- name: GetStageForDeliverable :one
SELECT s.id, s.stage_type, s.state, s.workflow_id, s.workflow_instance_id, s.engine_wanted, s.engine_applied, s.ended_at
FROM stage s
WHERE s.tenant_id = sqlc.arg(tenant_id) AND s.id = sqlc.arg(stage_id);

-- name: GetStageWorkflow :one
SELECT workflow_id, workflow_version_id, workflow_instance_id FROM stage
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(stage_id);

-- name: GetTwoPersonRule :one
SELECT two_person_rule
FROM tenant_settings
WHERE tenant_id = sqlc.arg(tenant_id);

-- name: AuthoringGetLatestKtiVersion :one
SELECT id, version_no
FROM kti_version
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id)
ORDER BY version_no DESC
LIMIT 1;

------------------------------------------------------------------------------------------------
-- Deliverables
------------------------------------------------------------------------------------------------

-- name: ListDeliverablesByTender :many
SELECT * FROM deliverable
WHERE tenant_id = sqlc.arg(tenant_id)
  AND tender_id = sqlc.arg(tender_id)
  AND id > sqlc.arg(after_id)::uuid
  AND (sqlc.narg(state)::deliverable_state IS NULL OR state = sqlc.narg(state)::deliverable_state)
  AND (sqlc.narg(stage_id)::uuid IS NULL OR stage_id = sqlc.narg(stage_id)::uuid)
  AND (sqlc.narg(department_id)::uuid IS NULL OR owning_department_id = sqlc.narg(department_id)::uuid
       OR sqlc.narg(department_id)::uuid = ANY (contributing_department_ids))
  AND (sqlc.narg(package_id)::uuid IS NULL OR package_id = sqlc.narg(package_id)::uuid)
  AND (sqlc.narg(owner_user_id)::uuid IS NULL OR owner_user_id = sqlc.narg(owner_user_id)::uuid)
ORDER BY id
LIMIT sqlc.arg(page_size);

-- name: GetDeliverable :one
SELECT * FROM deliverable
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND id = sqlc.arg(deliverable_id);

-- name: LockDeliverable :one
SELECT * FROM deliverable
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND id = sqlc.arg(deliverable_id)
FOR UPDATE;

-- name: CountSectionsByDeliverableState :many
SELECT deliverable_id, state, count(*)::int AS section_count
FROM section
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id)
  AND deliverable_id = ANY (sqlc.arg(deliverable_ids)::text[]::uuid[])
GROUP BY deliverable_id, state;

-- name: AuthoringListWorkingDepartments :many
SELECT DISTINCT d.department_id
FROM (
  SELECT a.owning_department_id AS department_id
  FROM deliverable a
  WHERE a.tenant_id = sqlc.arg(tenant) AND a.tender_id = sqlc.arg(tender) AND a.state <> 'abandoned'
  UNION
  SELECT unnest(b.contributing_department_ids) AS department_id
  FROM deliverable b
  WHERE b.tenant_id = sqlc.arg(tenant) AND b.tender_id = sqlc.arg(tender) AND b.state <> 'abandoned'
) d;

-- name: ListDeliverablesAwaitingByInstance :many
-- The work list. The caller's engine tasks give instance ids and node keys; this resolves them to Deliverables.
SELECT sqlc.embed(d), s.workflow_instance_id, t.title AS tender_title, t.restricted
FROM deliverable d
JOIN stage s ON s.tenant_id = d.tenant_id AND s.id = d.stage_id
JOIN tender t ON t.tenant_id = d.tenant_id AND t.id = d.tender_id
WHERE d.tenant_id = sqlc.arg(tenant_id)
  AND s.workflow_instance_id = ANY (sqlc.arg(instance_ids)::text[]::uuid[])
  AND d.state IN ('in_preparation', 'in_review', 'awaiting_approval')
ORDER BY d.id;

-- name: ListDeliverablesAwaitingByDepartment :many
-- The work list fallback when the engine cannot be read: Deliverables of the caller's departments, visibility only.
SELECT sqlc.embed(d), t.title AS tender_title, t.restricted
FROM deliverable d
JOIN tender t ON t.tenant_id = d.tenant_id AND t.id = d.tender_id
WHERE d.tenant_id = sqlc.arg(tenant_id)
  AND d.owning_department_id = ANY (sqlc.arg(department_ids)::text[]::uuid[])
  AND d.state IN ('in_preparation', 'in_review', 'awaiting_approval')
  AND t.terminal_at IS NULL
ORDER BY d.id
LIMIT sqlc.arg(page_size);

-- name: InsertDeliverable :one
INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, package_id, deliverable_key, title, skeleton_key, profile_version, eligibility,
                         native_file, owning_department_id, contributing_department_ids, prepare_node_key, review_node_key, approve_node_key)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(tender_id), sqlc.arg(stage_id), sqlc.narg(package_id), sqlc.arg(deliverable_key), sqlc.arg(title),
        sqlc.narg(skeleton_key), sqlc.arg(profile_version), sqlc.arg(eligibility), sqlc.arg(native_file),
        sqlc.arg(owning_department_id), sqlc.arg(contributing_department_ids)::text[]::uuid[], sqlc.narg(prepare_node_key),
        sqlc.narg(review_node_key), sqlc.narg(approve_node_key))
RETURNING *;

-- name: MoveDeliverable :one
UPDATE deliverable
SET state = sqlc.arg(new_state)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(deliverable_id) AND record_version = sqlc.arg(record_version)
RETURNING *;

-- name: StartDeliverableRound :one
-- A revised offer starts a new round: an Approved Deliverable joins the new bid preparation Stage with the node keys of
-- the workflow that Stage runs and returns to In preparation. The due date belonged to the earlier round; the owner stays.
UPDATE deliverable
SET stage_id = sqlc.arg(stage_id), prepare_node_key = sqlc.narg(prepare_node_key), review_node_key = sqlc.narg(review_node_key),
    approve_node_key = sqlc.narg(approve_node_key), state = 'in_preparation', due_at = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND id = sqlc.arg(deliverable_id) AND state = 'approved'
RETURNING *;

-- name: LockOpenDeliverablesOfStage :many
-- The Deliverables an ended Stage abandons: neither Approved nor Abandoned, locked in id order.
SELECT * FROM deliverable
WHERE tenant_id = sqlc.arg(tenant_id) AND stage_id = sqlc.arg(stage_id) AND state NOT IN ('approved', 'abandoned')
ORDER BY id
FOR UPDATE;

-- name: ClaimAlignmentDeliverables :many
SELECT tenant_id::uuid AS tenant_id, deliverable_id::uuid AS deliverable_id
FROM claim_alignment_deliverables(sqlc.arg(batch)::int, make_interval(secs => sqlc.arg(lease_seconds)::int));

-- name: GetDeliverableByID :one
SELECT * FROM deliverable WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: ListDeliverablesOfStage :many
SELECT * FROM deliverable WHERE tenant_id = sqlc.arg(tenant_id) AND stage_id = sqlc.arg(stage_id) ORDER BY id;

-- name: LockApprovedDeliverablesOfStage :many
-- The Approved Deliverables an engine force-back may reopen, locked in id order after the open ones.
SELECT * FROM deliverable
WHERE tenant_id = sqlc.arg(tenant_id) AND stage_id = sqlc.arg(stage_id) AND state = 'approved'
ORDER BY id
FOR UPDATE;

-- name: SetDeliverableProfileVersion :one
UPDATE deliverable
SET profile_version = sqlc.arg(profile_version), eligibility = sqlc.arg(eligibility)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(deliverable_id) AND record_version = sqlc.arg(record_version)
RETURNING *;

-- name: AssignDeliverable :one
UPDATE deliverable
SET owner_user_id = sqlc.narg(owner_user_id), due_at = sqlc.narg(due_at)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(deliverable_id) AND record_version = sqlc.arg(record_version)
RETURNING *;

-- name: ListOpenTendersOwnedIn :many
-- The Tenders that are not closed and hold a Deliverable the person owns, in id order.
SELECT DISTINCT d.tender_id
FROM deliverable d
JOIN tender t ON t.tenant_id = d.tenant_id AND t.id = d.tender_id
WHERE d.tenant_id = sqlc.arg(tenant_id) AND d.owner_user_id = sqlc.arg(owner_user_id)::uuid AND t.terminal_at IS NULL
ORDER BY d.tender_id;

-- name: ClearDeliverableOwner :many
UPDATE deliverable
SET owner_user_id = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND owner_user_id = sqlc.arg(owner_user_id)::uuid
RETURNING *;

------------------------------------------------------------------------------------------------
-- Sections
------------------------------------------------------------------------------------------------

-- name: ListSectionsByDeliverable :many
SELECT * FROM section
WHERE tenant_id = sqlc.arg(tenant_id)
  AND deliverable_id = sqlc.arg(deliverable_id)
  AND position > sqlc.arg(after_position)::int
ORDER BY position
LIMIT sqlc.arg(page_size);

-- name: GetSection :one
SELECT * FROM section
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(section_id) AND tender_id = sqlc.arg(tender_id);

-- name: LockSection :one
SELECT * FROM section
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(section_id) AND tender_id = sqlc.arg(tender_id)
FOR UPDATE;

-- name: LockSectionsOfDeliverable :many
SELECT * FROM section
WHERE tenant_id = sqlc.arg(tenant_id) AND deliverable_id = sqlc.arg(deliverable_id)
ORDER BY position
FOR UPDATE;

-- name: GetSectionByEntryKey :one
SELECT id, state, tier_reached, current_content_version_id, record_version
FROM section
WHERE tenant_id = sqlc.arg(tenant_id) AND deliverable_id = sqlc.arg(deliverable_id) AND skeleton_entry_key = sqlc.arg(entry_key);

-- name: InsertSection :one
INSERT INTO section (id, tenant_id, deliverable_id, tender_id, position, title, skeleton_entry_key, section_type, mandatory, tiers, depends_on_section_ids)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(deliverable_id), sqlc.arg(tender_id), sqlc.arg(position), sqlc.arg(title),
        sqlc.narg(skeleton_entry_key), sqlc.narg(section_type), sqlc.arg(mandatory), sqlc.arg(tiers), sqlc.arg(depends_on_section_ids)::text[]::uuid[])
RETURNING *;

-- name: MoveSection :one
UPDATE section
SET state = sqlc.arg(new_state), tier_reached = sqlc.arg(new_tier_reached)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(section_id) AND record_version = sqlc.arg(record_version)
RETURNING *;

-- name: ReopenApprovedSectionsForRound :many
-- A new round of a Deliverable: its Approved Sections return to Drafting with tier reached 0 and keep their versions.
UPDATE section
SET state = 'drafting', tier_reached = 0
WHERE tenant_id = sqlc.arg(tenant_id) AND deliverable_id = sqlc.arg(deliverable_id) AND state = 'approved'
RETURNING id, state, record_version;

-- name: RecordSectionContent :one
UPDATE section
SET current_content_version_id = sqlc.arg(content_version_id), state = sqlc.arg(new_state), tier_reached = sqlc.arg(new_tier_reached)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(section_id) AND record_version = sqlc.arg(record_version)
RETURNING *;

-- name: UpdateSectionFromProfile :one
UPDATE section
SET title = sqlc.arg(title), section_type = sqlc.narg(section_type), mandatory = sqlc.arg(mandatory), tiers = sqlc.arg(tiers),
    state = sqlc.arg(new_state), tier_reached = sqlc.arg(new_tier_reached)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(section_id) AND record_version = sqlc.arg(record_version)
RETURNING *;

-- name: CountUnsubmittedMandatorySections :many
SELECT id, title
FROM section
WHERE tenant_id = sqlc.arg(tenant_id) AND deliverable_id = sqlc.arg(deliverable_id)
  AND mandatory AND state IN ('not_started', 'drafting')
ORDER BY position;

-- name: CountPendingReviewSections :one
-- Sections that declare tier 2 and have not reached it. Zero means the review step is complete. An optional Section
-- nobody submitted is left out (§2.9.3).
SELECT count(*)::int AS pending
FROM section
WHERE tenant_id = sqlc.arg(tenant_id) AND deliverable_id = sqlc.arg(deliverable_id)
  AND state <> 'abandoned' AND 2 = ANY (tiers) AND tier_reached < 2
  AND (mandatory OR state NOT IN ('not_started', 'drafting'))
  AND id <> sqlc.arg(except_section_id);

-- name: ListStaleSections :many
-- Sections whose current version was drafted against an older extraction than the Tender's latest.
SELECT s.id, s.deliverable_id, cv.version_no, cv.kti_version_id
FROM section s
JOIN content_version cv ON cv.tenant_id = s.tenant_id AND cv.id = s.current_content_version_id
WHERE s.tenant_id = sqlc.arg(tenant_id) AND s.tender_id = sqlc.arg(tender_id)
  AND s.state <> 'abandoned'
  AND cv.kti_version_id IS NOT NULL AND cv.kti_version_id <> sqlc.arg(latest_kti_version_id);

------------------------------------------------------------------------------------------------
-- Drafts
------------------------------------------------------------------------------------------------

-- name: GetSectionDraft :one
SELECT * FROM section_draft
WHERE tenant_id = sqlc.arg(tenant_id) AND section_id = sqlc.arg(section_id);

-- name: InsertSectionDraft :one
INSERT INTO section_draft (tenant_id, section_id, saved_by_subject_id, protected)
VALUES (sqlc.arg(tenant_id), sqlc.arg(section_id), sqlc.arg(saved_by_subject_id), sqlc.arg(protected))
ON CONFLICT (section_id) DO NOTHING
RETURNING *;

-- name: UpdateSectionDraft :one
UPDATE section_draft
SET saved_by_subject_id = sqlc.arg(saved_by_subject_id), protected = sqlc.arg(protected)
WHERE tenant_id = sqlc.arg(tenant_id) AND section_id = sqlc.arg(section_id) AND record_version = sqlc.arg(record_version)
RETURNING *;

-- name: DeleteSectionDraft :execrows
DELETE FROM section_draft
WHERE tenant_id = sqlc.arg(tenant_id) AND section_id = sqlc.arg(section_id)
  AND (sqlc.narg(record_version)::bigint IS NULL OR record_version = sqlc.narg(record_version)::bigint);

-- name: DeleteDraftsOfDeliverable :execrows
DELETE FROM section_draft d
WHERE d.tenant_id = sqlc.arg(tenant)
  AND d.section_id IN (SELECT s.id FROM section s WHERE s.tenant_id = sqlc.arg(tenant) AND s.deliverable_id = sqlc.arg(deliverable));

------------------------------------------------------------------------------------------------
-- Content versions
------------------------------------------------------------------------------------------------

-- name: ListContentVersions :many
SELECT * FROM content_version
WHERE tenant_id = sqlc.arg(tenant_id) AND section_id = sqlc.arg(section_id) AND version_no < sqlc.arg(before_version_no)::int
ORDER BY version_no DESC
LIMIT sqlc.arg(page_size);

-- name: GetContentVersion :one
SELECT * FROM content_version
WHERE tenant_id = sqlc.arg(tenant_id) AND section_id = sqlc.arg(section_id) AND id = sqlc.arg(content_version_id);

-- name: ListContentVersionsByIDs :many
-- The current versions of a page of Sections.
SELECT * FROM content_version
WHERE tenant_id = sqlc.arg(tenant_id) AND id = ANY (sqlc.arg(ids)::text[]::uuid[]);

-- name: ListRemovedDocumentVersions :many
-- Cited document versions that are deleted, moved or purged. A purge keeps deleted_at and deleted_reason.
SELECT id, deleted_reason, deleted_at FROM document_version
WHERE tenant_id = sqlc.arg(tenant_id) AND id = ANY (sqlc.arg(ids)::text[]::uuid[]) AND deleted_at IS NOT NULL
ORDER BY deleted_at, id;

-- name: ListSectionsWithDraft :many
SELECT section_id FROM section_draft
WHERE tenant_id = sqlc.arg(tenant_id) AND section_id = ANY (sqlc.arg(section_ids)::text[]::uuid[]);

-- name: SetUploadRecord :exec
-- The upload record of a file version lives in the idempotency row of the upload-URL request (§7.3.7 step 4).
UPDATE idempotency_key SET pending_protected = sqlc.arg(protected)
WHERE tenant_id = sqlc.arg(tenant_id) AND idempotency_key = sqlc.arg(idempotency_key);

-- name: GetUploadRecord :one
SELECT pending_protected FROM idempotency_key
WHERE tenant_id = sqlc.arg(tenant_id) AND result_type = 'file_upload' AND result_id = sqlc.arg(upload_id)
  AND pending_protected IS NOT NULL AND expires_at > now();

-- name: KtiVersionOfTender :one
SELECT EXISTS (SELECT 1 FROM kti_version WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND id = sqlc.arg(id)) AS found;

-- name: NextContentVersionNo :one
SELECT (COALESCE(max(version_no), 0) + 1)::int AS next_no
FROM content_version
WHERE tenant_id = sqlc.arg(tenant_id) AND section_id = sqlc.arg(section_id);

-- name: InsertContentVersion :one
INSERT INTO content_version (id, tenant_id, section_id, version_no, object_key, content_hash, author_subject_id,
                             generation_id, generation_section_version, kti_version_id, caused_by_comment_id, file_name, media_type,
                             cited_document_version_ids, created_at, size_bytes, scan_state, scan_engine, scan_cleared_at, scan_completed_at,
                             object_version_id, wrapped_data_key, data_key_version, encrypted_at, bound_version_id)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(section_id), sqlc.arg(version_no), sqlc.arg(object_key), sqlc.arg(content_hash),
        sqlc.arg(author_subject_id), sqlc.narg(generation_id), sqlc.narg(generation_section_version), sqlc.narg(kti_version_id),
        sqlc.narg(caused_by_comment_id), sqlc.narg(file_name), sqlc.narg(media_type), sqlc.arg(cited_document_version_ids)::text[]::uuid[],
        COALESCE(sqlc.narg(created_at)::timestamptz, now()), sqlc.narg(size_bytes)::bigint,
        CASE WHEN sqlc.narg(size_bytes)::bigint IS NOT NULL THEN COALESCE(sqlc.narg(scan_state)::text, 'pending')::document_scan_state END,
        sqlc.narg(scan_engine)::text, sqlc.narg(scan_cleared_at)::timestamptz, sqlc.narg(scan_completed_at)::timestamptz,
        sqlc.narg(object_version_id)::text, sqlc.narg(wrapped_data_key)::text, sqlc.narg(data_key_version)::int,
        sqlc.narg(encrypted_at)::timestamptz, sqlc.narg(bound_version_id)::uuid)
RETURNING *;

-- name: LockUploadVersion :one
-- The latest version of one upload, locked: a later confirmation takes its scan state, and a verdict waits (§7.3.7 step 6).
SELECT * FROM content_version
WHERE tenant_id = sqlc.arg(tenant_id) AND section_id = sqlc.arg(section_id) AND object_key = sqlc.arg(object_key)
ORDER BY version_no DESC LIMIT 1
FOR UPDATE;

-- name: ContentVersionExistsForGeneration :one
SELECT id, section_id
FROM content_version
WHERE tenant_id = sqlc.arg(tenant_id) AND generation_id = sqlc.arg(generation_id)
  AND generation_section_version = sqlc.arg(generation_section_version);

------------------------------------------------------------------------------------------------
-- Review outcomes
------------------------------------------------------------------------------------------------

-- name: InsertReviewOutcome :one
-- The waiver is the tenant's open one, read in the outcome's transaction after the Section row is locked (§7.3.24 step 2).
-- A row re-created from its entry brings its creation time and keeps the waiver the entry records (§7.3.26 item 1).
INSERT INTO review_outcome (id, tenant_id, section_id, content_version_id, tier, approved, actor_subject_id, return_target_node_key,
                            two_person_rule_waiver_id, created_at)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(section_id), sqlc.arg(content_version_id), sqlc.arg(tier), sqlc.arg(approved),
        sqlc.arg(actor_subject_id), sqlc.narg(return_target_node_key),
        CASE WHEN sqlc.narg(created_at)::timestamptz IS NULL
             THEN (SELECT ts.two_person_rule_waiver_id FROM tenant_settings ts WHERE ts.tenant_id = sqlc.arg(tenant_id))
             ELSE sqlc.narg(waiver_id)::uuid END,
        COALESCE(sqlc.narg(created_at)::timestamptz, now()))
RETURNING *;

-- name: ListTwoPersonRuleWaiversByIDs :many
-- The waivers a page of outcomes names, for one batch decryption of their reasons.
SELECT id, protected FROM two_person_rule_waiver
WHERE tenant_id = sqlc.arg(tenant_id) AND id = ANY (sqlc.arg(ids)::text[]::uuid[]);

-- name: ListReviewOutcomesBySection :many
SELECT * FROM review_outcome
WHERE tenant_id = sqlc.arg(tenant_id) AND section_id = sqlc.arg(section_id)
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(page_size);

-- name: ListEarlierActorsOfSection :many
-- Authors of content versions and actors of outcomes at lower tiers: the persons the two-person rule excludes.
SELECT cv.author_subject_id AS subject_id
FROM content_version cv
WHERE cv.tenant_id = sqlc.arg(tenant) AND cv.section_id = sqlc.arg(section)
UNION
SELECT ro.actor_subject_id AS subject_id
FROM review_outcome ro
WHERE ro.tenant_id = sqlc.arg(tenant) AND ro.section_id = sqlc.arg(section) AND ro.tier < sqlc.arg(tier)::smallint;

-- name: HasApproveOutcome :one
SELECT EXISTS (
  SELECT 1 FROM review_outcome
  WHERE tenant_id = sqlc.arg(tenant_id) AND content_version_id = sqlc.arg(content_version_id)
    AND tier = sqlc.arg(tier)::smallint AND approved
) AS has_approve;

------------------------------------------------------------------------------------------------
-- Comments
------------------------------------------------------------------------------------------------

-- name: InsertComment :one
INSERT INTO comment (id, tenant_id, section_id, content_version_id, parent_comment_id, review_outcome_id, author_subject_id, system_authored, protected)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(section_id), sqlc.arg(content_version_id), sqlc.narg(parent_comment_id),
        sqlc.narg(review_outcome_id), sqlc.arg(author_subject_id), sqlc.arg(system_authored), sqlc.arg(protected))
RETURNING *;

-- name: GetComment :one
SELECT * FROM comment
WHERE tenant_id = sqlc.arg(tenant_id) AND section_id = sqlc.arg(section_id) AND id = sqlc.arg(comment_id);

-- name: ListComments :many
SELECT * FROM comment
WHERE tenant_id = sqlc.arg(tenant_id) AND section_id = sqlc.arg(section_id)
  AND id > sqlc.arg(after_id)::uuid
  AND (sqlc.narg(content_version_id)::uuid IS NULL OR content_version_id = sqlc.narg(content_version_id)::uuid)
  AND (sqlc.narg(resolved)::boolean IS NULL OR (resolved_at IS NOT NULL) = sqlc.narg(resolved)::boolean)
ORDER BY id
LIMIT sqlc.arg(page_size);

-- name: ListCommentsForReviewContext :many
SELECT id, parent_comment_id, content_version_id, author_subject_id, system_authored, resolved_at, protected, review_outcome_id
FROM comment
WHERE tenant_id = sqlc.arg(tenant_id) AND section_id = sqlc.arg(section_id) AND content_version_id = sqlc.arg(content_version_id)
ORDER BY id;

-- name: ResolveComment :one
UPDATE comment
SET resolved_by_subject_id = sqlc.arg(resolved_by_subject_id), resolved_at = now()
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(comment_id) AND record_version = sqlc.arg(record_version) AND resolved_at IS NULL
RETURNING *;

-- name: ReopenComment :one
UPDATE comment
SET resolved_by_subject_id = NULL, resolved_at = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(comment_id) AND record_version = sqlc.arg(record_version) AND resolved_at IS NOT NULL
RETURNING *;

-- name: CountOpenCommentsBySection :many
SELECT section_id, count(*)::int AS open_comments
FROM comment
WHERE tenant_id = sqlc.arg(tenant_id) AND section_id = ANY (sqlc.arg(section_ids)::text[]::uuid[]) AND resolved_at IS NULL
GROUP BY section_id;

------------------------------------------------------------------------------------------------
-- Gaps
------------------------------------------------------------------------------------------------

-- name: ListGapsByTender :many
SELECT g.* FROM gap g
WHERE g.tenant_id = sqlc.arg(tenant_id) AND g.tender_id = sqlc.arg(tender_id)
  AND g.id > sqlc.arg(after_id)::uuid
  AND (sqlc.narg(state)::gap_state IS NULL OR g.state = sqlc.narg(state)::gap_state)
  AND (sqlc.narg(source)::gap_source IS NULL OR g.source = sqlc.narg(source)::gap_source)
  AND (sqlc.narg(section_id)::uuid IS NULL OR g.section_id = sqlc.narg(section_id)::uuid)
  AND (NOT sqlc.arg(open_only)::boolean OR g.state <> 'closed')
ORDER BY g.id
LIMIT sqlc.arg(page_size);

-- name: ListOpenGapsForSubmission :many
-- Open gaps of a Tender, leaving out gaps on Sections of an abandoned Deliverable.
SELECT g.id, g.source, g.subject_key, g.section_id, g.state
FROM gap g
LEFT JOIN section s ON s.tenant_id = g.tenant_id AND s.id = g.section_id
WHERE g.tenant_id = sqlc.arg(tenant_id) AND g.tender_id = sqlc.arg(tender_id) AND g.state <> 'closed'
  AND (s.id IS NULL OR s.state <> 'abandoned')
ORDER BY g.id;

-- name: GetGap :one
SELECT * FROM gap
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND id = sqlc.arg(gap_id);

-- name: FindOpenGapBySubject :one
SELECT * FROM gap
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND source = sqlc.arg(source)
  AND subject_key IS NOT DISTINCT FROM sqlc.narg(subject_key)::text
  AND section_id IS NOT DISTINCT FROM sqlc.narg(section_id)::uuid
  AND state <> 'closed'
LIMIT 1;

-- name: InsertGap :one
INSERT INTO gap (id, tenant_id, tender_id, source, subject_key, section_id, protected)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(tender_id), sqlc.arg(source), sqlc.narg(subject_key), sqlc.narg(section_id), sqlc.arg(protected))
RETURNING *;

-- name: MoveGapToAwaiting :one
UPDATE gap
SET state = 'awaiting_external_input', clarification_item_id = sqlc.narg(clarification_item_id)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(gap_id) AND record_version = sqlc.arg(record_version) AND state = 'open'
RETURNING *;

-- name: ReopenGap :one
UPDATE gap
SET state = 'open', clarification_item_id = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(gap_id) AND record_version = sqlc.arg(record_version) AND state = 'awaiting_external_input'
RETURNING *;

-- name: CloseGap :one
UPDATE gap
SET state = 'closed', resolution = sqlc.arg(resolution), closed_by_subject_id = sqlc.narg(closed_by_subject_id), closed_at = now(),
    protected = COALESCE(sqlc.narg(protected), protected)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(gap_id) AND record_version = sqlc.arg(record_version) AND state <> 'closed'
RETURNING *;

-- name: ListOpenGapsOfSection :many
SELECT * FROM gap
WHERE tenant_id = sqlc.arg(tenant_id) AND section_id = sqlc.arg(section_id) AND source = sqlc.arg(source) AND state <> 'closed'
ORDER BY id;

-- name: ListAwaitingGapsForReevaluation :many
SELECT id, source, subject_key, section_id, clarification_item_id, record_version
FROM gap
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND state = 'awaiting_external_input';

-- name: ListOpenGapsForReevaluation :many
SELECT id, source, subject_key, section_id, state, record_version
FROM gap
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND state <> 'closed'
  AND source IN ('required_document', 'key_information_field');

-- name: OpenInsufficientEvidenceGapOfSection :one
SELECT id, record_version
FROM gap
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND section_id = sqlc.arg(section_id)
  AND source = 'insufficient_evidence' AND state <> 'closed'
LIMIT 1;

-- name: CountOpenGapsBySection :many
SELECT section_id, count(*)::int AS open_gaps
FROM gap
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND state <> 'closed' AND section_id IS NOT NULL
GROUP BY section_id;

------------------------------------------------------------------------------------------------
-- Clarification Register
------------------------------------------------------------------------------------------------

-- name: ListClarificationItems :many
SELECT * FROM clarification_item
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id)
  AND id > sqlc.arg(after_id)::uuid
  AND (sqlc.narg(state)::clarification_state IS NULL OR state = sqlc.narg(state)::clarification_state)
  AND (sqlc.narg(round)::int IS NULL OR round = sqlc.narg(round)::int)
  AND (sqlc.narg(package_id)::uuid IS NULL OR package_id = sqlc.narg(package_id)::uuid)
  AND (sqlc.narg(vendor_id)::uuid IS NULL OR vendor_id = sqlc.narg(vendor_id)::uuid)
  AND (sqlc.narg(from_counterparty)::boolean IS NULL OR from_counterparty = sqlc.narg(from_counterparty)::boolean)
  AND (NOT sqlc.arg(hide_confidential)::boolean OR NOT confidential)
  AND (NOT sqlc.arg(open_only)::boolean OR state IN ('drafted', 'issued', 'responded'))
ORDER BY id
LIMIT sqlc.arg(page_size);

-- name: GetClarificationItem :one
SELECT * FROM clarification_item
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND id = sqlc.arg(item_id);

-- name: InsertClarificationItem :one
INSERT INTO clarification_item (id, tenant_id, tender_id, stage_id, package_id, vendor_id, from_counterparty, raised_by_department_id,
                                round, parent_item_id, state, reference, confidential, source_document_version_id, issued_at, protected,
                                authored_by_subject_id)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(tender_id), sqlc.narg(stage_id), sqlc.narg(package_id), sqlc.narg(vendor_id),
        sqlc.arg(from_counterparty), sqlc.narg(raised_by_department_id), sqlc.arg(round), sqlc.narg(parent_item_id),
        sqlc.arg(state), sqlc.narg(reference), sqlc.arg(confidential), sqlc.narg(source_document_version_id),
        sqlc.narg(issued_at), sqlc.arg(protected), sqlc.narg(authored_by_subject_id))
RETURNING *;

-- name: EditDraftedClarificationItem :one
UPDATE clarification_item
SET package_id = sqlc.narg(package_id), vendor_id = sqlc.narg(vendor_id), stage_id = sqlc.narg(stage_id),
    confidential = sqlc.arg(confidential), reference = sqlc.narg(reference), protected = sqlc.arg(protected)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(item_id) AND record_version = sqlc.arg(record_version) AND state = 'drafted'
RETURNING *;

-- name: AssessClarificationItem :one
UPDATE clarification_item
SET impact = sqlc.narg(impact), reference = sqlc.narg(reference), protected = sqlc.arg(protected)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(item_id) AND record_version = sqlc.arg(record_version)
  AND state IN ('issued', 'responded')
RETURNING *;

-- name: DeleteDraftedClarificationItem :execrows
DELETE FROM clarification_item
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(item_id) AND record_version = sqlc.arg(record_version)
  AND state = 'drafted' AND parent_item_id IS NULL;

-- name: IssueClarificationItem :one
UPDATE clarification_item
SET state = 'issued', issued_at = sqlc.arg(issued_at), issued_in_submission_id = sqlc.arg(issued_in_submission_id), late = sqlc.arg(late)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(item_id) AND record_version = sqlc.arg(record_version) AND state = 'drafted'
RETURNING *;

-- name: RecordClarificationResponse :one
UPDATE clarification_item
SET state = 'responded', responded_at = sqlc.arg(responded_at), impact = sqlc.narg(impact), protected = sqlc.arg(protected)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(item_id) AND record_version = sqlc.arg(record_version)
  AND state = 'issued' AND NOT from_counterparty
RETURNING *;

-- name: AcceptClarificationItem :one
UPDATE clarification_item
SET state = 'accepted', accepted_at = now(), protected = sqlc.arg(protected)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(item_id) AND record_version = sqlc.arg(record_version)
  AND ((state = 'responded' AND NOT from_counterparty) OR (state = 'issued' AND from_counterparty))
RETURNING *;

-- name: MarkClarificationFollowedUp :one
UPDATE clarification_item
SET state = 'followed_up'
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(item_id) AND record_version = sqlc.arg(record_version)
  AND state = 'responded' AND NOT from_counterparty
RETURNING *;

-- name: ClearGapLinkOfItem :many
UPDATE gap
SET state = 'open', clarification_item_id = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND clarification_item_id = sqlc.arg(item_id) AND state = 'awaiting_external_input'
RETURNING *;

-- name: UnlinkClosedGapsOfItem :execrows
-- A closed gap lets go of the item it waited on, so a discard of the item is not held by it (§7.3.20 step 13).
UPDATE gap
SET clarification_item_id = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND clarification_item_id = sqlc.arg(item_id) AND state = 'closed';

-- name: ListAwaitingGapsOfItem :many
SELECT * FROM gap
WHERE tenant_id = sqlc.arg(tenant_id) AND clarification_item_id = sqlc.arg(item_id) AND state = 'awaiting_external_input'
ORDER BY id;

-- name: ClarificationChain :many
-- The chain an item belongs to, from its first item through every follow-up.
WITH RECURSIVE up AS (
  SELECT c.id, c.parent_item_id FROM clarification_item c WHERE c.tenant_id = sqlc.arg(tenant_id) AND c.id = sqlc.arg(item_id)
  UNION ALL
  SELECT c.id, c.parent_item_id FROM clarification_item c JOIN up ON c.id = up.parent_item_id WHERE c.tenant_id = sqlc.arg(tenant_id)
), down AS (
  SELECT c.id, c.state, c.round, c.confidential FROM clarification_item c JOIN up ON c.id = up.id
  WHERE c.tenant_id = sqlc.arg(tenant_id) AND up.parent_item_id IS NULL
  UNION ALL
  SELECT c.id, c.state, c.round, c.confidential FROM clarification_item c JOIN down ON c.parent_item_id = down.id
  WHERE c.tenant_id = sqlc.arg(tenant_id)
)
SELECT down.id, down.state, down.round, down.confidential FROM down ORDER BY down.round, down.id;

-- name: GetSubmissionRecord :one
SELECT id, tender_id, kind, sent_at FROM submission_record
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(submission_id);

-- name: VendorCopyExists :one
SELECT EXISTS (SELECT 1 FROM vendor_copy WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(vendor_id))::boolean AS present;

-- name: PackageOfTender :one
SELECT EXISTS (SELECT 1 FROM package WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND id = sqlc.arg(package_id))::boolean AS present;

-- name: StageOfTender :one
SELECT EXISTS (SELECT 1 FROM stage WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND id = sqlc.arg(stage_id))::boolean AS present;

-- name: DocumentVersionOfTender :one
SELECT EXISTS (SELECT 1 FROM document_version WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND id = sqlc.arg(version_id))::boolean AS present;

-- name: ListUnresolvedClarificationItems :many
-- Obligations still open at submission, leaving out items of an abandoned procurement Package.
SELECT c.id, c.round, c.state, c.package_id, c.vendor_id, c.from_counterparty
FROM clarification_item c
LEFT JOIN package p ON p.tenant_id = c.tenant_id AND p.id = c.package_id
WHERE c.tenant_id = sqlc.arg(tenant_id) AND c.tender_id = sqlc.arg(tender_id)
  AND c.state IN ('drafted', 'issued', 'responded')
  AND (p.id IS NULL OR p.state <> 'abandoned')
ORDER BY c.id;

-- name: CountClarificationItemsOfTender :one
SELECT count(*)::int AS item_count
FROM clarification_item
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id);

-- name: MaxClarificationRound :one
SELECT COALESCE(max(round), 0)::int AS max_round
FROM clarification_item
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id)
  AND package_id IS NOT DISTINCT FROM sqlc.narg(package_id)::uuid;

------------------------------------------------------------------------------------------------
-- Automation runs
------------------------------------------------------------------------------------------------

-- name: InsertAutomationRun :one
INSERT INTO automation_run (id, tenant_id, deliverable_id, started_by_subject_id, starter_tenant_roles, starter_departments,
                            plan, feature_flags, residency_mode, principal_id, recipients, auto_release_outline)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(deliverable_id), sqlc.arg(started_by_subject_id),
        sqlc.arg(starter_tenant_roles)::text[], sqlc.arg(starter_departments)::jsonb, sqlc.arg(plan),
        sqlc.arg(feature_flags)::text[], sqlc.arg(residency_mode), sqlc.arg(principal_id), sqlc.arg(recipients)::jsonb,
        sqlc.arg(auto_release_outline))
RETURNING *;

-- name: GetAutomationRun :one
SELECT * FROM automation_run
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(run_id);

-- name: GetLiveRunOfDeliverable :one
SELECT * FROM automation_run
WHERE tenant_id = sqlc.arg(tenant_id) AND deliverable_id = sqlc.arg(deliverable_id) AND ended_at IS NULL;

-- name: GetLiveArtifactOfDeliverable :one
-- The newest artifact that is not voided: the rendered one awaiting approval, or the one sealed or left unattached.
SELECT id, state, rendered_hash, created_at FROM artifact
WHERE tenant_id = sqlc.arg(tenant_id) AND deliverable_id = sqlc.arg(deliverable_id) AND state <> 'voided'
ORDER BY id DESC
LIMIT 1;

-- name: GetAutomationRunByGeneration :one
SELECT * FROM automation_run
WHERE tenant_id = sqlc.arg(tenant_id) AND generation_id = sqlc.arg(generation_id);

-- name: StartingRunOfTender :one
-- A run of the Tender still in Starting, whose start answer has not committed (§6.2.3.10).
SELECT EXISTS (
  SELECT 1 FROM automation_run r JOIN deliverable d ON d.tenant_id = r.tenant_id AND d.id = r.deliverable_id
  WHERE r.tenant_id = sqlc.arg(tenant_id) AND d.tender_id = sqlc.arg(tender_id) AND r.generation_id IS NULL AND r.ended_at IS NULL
)::boolean AS starting;

-- name: ListAutomationRunsOfDeliverable :many
SELECT * FROM automation_run
WHERE tenant_id = sqlc.arg(tenant_id) AND deliverable_id = sqlc.arg(deliverable_id) AND id > sqlc.arg(after_id)::uuid
ORDER BY id
LIMIT sqlc.arg(page_size);

-- name: SetRunGeneration :one
UPDATE automation_run
SET generation_id = sqlc.arg(generation_id), artefact_id = sqlc.arg(artefact_id)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(run_id) AND generation_id IS NULL AND ended_at IS NULL
RETURNING *;

-- name: ReleaseRunOutline :one
UPDATE automation_run
SET outline_version = sqlc.arg(outline_version), outline_released_by_subject_id = sqlc.arg(released_by_subject_id),
    outline_released_at = now(), outline_released_automatically = sqlc.arg(released_automatically)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(run_id) AND generation_id IS NOT NULL
  AND outline_released_at IS NULL AND ended_at IS NULL
RETURNING *;

-- name: EndAutomationRun :one
UPDATE automation_run
SET ended_at = sqlc.arg(ended_at), end_reason = sqlc.arg(end_reason)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(run_id) AND ended_at IS NULL
RETURNING *;

-- name: EndStartingAutomationRun :one
-- A cancel of a run in Starting ends it only while no generation identity is stored, so it never ends a run whose start
-- answer has landed (§7.3.19 step 3).
UPDATE automation_run
SET ended_at = sqlc.arg(ended_at), end_reason = sqlc.arg(end_reason)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(run_id) AND ended_at IS NULL AND generation_id IS NULL
RETURNING *;

-- name: EndStartingRunsOfTender :many
-- A closed Tender ends its runs in Starting as cancelled in the lifecycle transaction (§6.2.3.14).
UPDATE automation_run r
SET ended_at = now(), end_reason = 'cancelled'
FROM deliverable d
WHERE r.tenant_id = sqlc.arg(tenant_id) AND d.tenant_id = r.tenant_id AND d.id = r.deliverable_id AND d.tender_id = sqlc.arg(tender_id)
  AND r.generation_id IS NULL AND r.ended_at IS NULL
RETURNING r.*;

-- name: RemoveRunRecipient :execrows
-- MembershipRevoked: the user leaves the stored recipients of every live run of the tenant (§6.2.1.32).
UPDATE automation_run
SET recipients = COALESCE((
  SELECT jsonb_agg(r) FROM jsonb_array_elements(recipients) r
  WHERE NOT (r ->> 'kind' = 'user' AND r ->> 'id' = sqlc.arg(user_id)::text)
), '[]'::jsonb)
WHERE tenant_id = sqlc.arg(tenant_id) AND ended_at IS NULL
  AND recipients @> jsonb_build_array(jsonb_build_object('kind', 'user', 'id', sqlc.arg(user_id)::text));

-- name: ClaimStartingRuns :many
SELECT tenant_id::uuid AS tenant_id, run_id::uuid AS run_id
FROM claim_starting_runs(make_interval(secs => sqlc.arg(older_seconds)::int), sqlc.arg(batch)::int, make_interval(secs => sqlc.arg(lease_seconds)::int));

-- name: ClaimStartedRuns :many
SELECT tenant_id::uuid AS tenant_id, run_id::uuid AS run_id
FROM claim_started_runs(make_interval(secs => sqlc.arg(older_seconds)::int), sqlc.arg(batch)::int, make_interval(secs => sqlc.arg(lease_seconds)::int));

-- name: ClaimRunsToCancel :many
SELECT tenant_id::uuid AS tenant_id, run_id::uuid AS run_id
FROM claim_runs_to_cancel(sqlc.arg(batch)::int, make_interval(secs => sqlc.arg(lease_seconds)::int));

-- name: ClaimUnappliedSteps :many
SELECT tenant_id::uuid AS tenant_id, terminal_failure_id::uuid AS terminal_failure_id
FROM claim_unapplied_steps(sqlc.arg(batch)::int, make_interval(secs => sqlc.arg(lease_seconds)::int));

------------------------------------------------------------------------------------------------
-- Drafting preferences
------------------------------------------------------------------------------------------------

-- name: ListDraftingPreferences :many
SELECT * FROM drafting_preference
WHERE tenant_id = sqlc.arg(tenant_id) AND user_id = sqlc.arg(user_id)
  AND (sqlc.narg(capability)::text IS NULL OR capability = sqlc.narg(capability)::text)
  AND id > sqlc.arg(after_id)::uuid
ORDER BY id
LIMIT sqlc.arg(page_size);

-- name: UpsertDraftingPreference :one
INSERT INTO drafting_preference (id, tenant_id, user_id, capability, automation)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(user_id), sqlc.arg(capability), sqlc.arg(automation))
ON CONFLICT (tenant_id, user_id, capability) DO UPDATE SET automation = EXCLUDED.automation
RETURNING *;

-- name: DeleteDraftingPreference :execrows
DELETE FROM drafting_preference
WHERE tenant_id = sqlc.arg(tenant_id) AND user_id = sqlc.arg(user_id) AND capability = sqlc.arg(capability);

-- name: DeleteDraftingPreferencesOfUser :execrows
DELETE FROM drafting_preference
WHERE tenant_id = sqlc.arg(tenant_id) AND user_id = sqlc.arg(user_id);

------------------------------------------------------------------------------------------------
-- Addendum queue (columns of document_version)
------------------------------------------------------------------------------------------------

-- name: ListAddendumReviewQueue :many
-- Flagged versions that await a decision, oldest first. received_at orders the queue because no flag time is stored.
SELECT dv.id, dv.tender_id, t.title AS tender_title, t.restricted, dv.document_id, dv.version_no, dv.name, dv.document_role,
       dv.received_at, dv.addendum_reasons
FROM document_version dv
JOIN tender t ON t.tenant_id = dv.tenant_id AND t.id = dv.tender_id
WHERE dv.tenant_id = sqlc.arg(tenant_id)
  AND dv.addendum_reasons IS NOT NULL AND dv.addendum_decided_at IS NULL AND dv.deleted_at IS NULL
  AND (sqlc.narg(tender_id)::uuid IS NULL OR dv.tender_id = sqlc.narg(tender_id)::uuid)
  AND (dv.received_at, dv.id) > (sqlc.arg(after_received_at)::timestamptz, sqlc.arg(after_id)::uuid)
ORDER BY dv.received_at, dv.id
LIMIT sqlc.arg(page_size);

-- name: GetAddendumVersionForDecision :one
SELECT id, tender_id, document_id, version_no, addendum_reasons, addendum_material, addendum_decided_at, deleted_at, record_version
FROM document_version
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND id = sqlc.arg(version_id);

-- name: AuthoringDecideAddendum :one
UPDATE document_version
SET addendum_material = sqlc.arg(material), addendum_decided_by_subject_id = sqlc.arg(decided_by_subject_id),
    addendum_decided_at = now(), addendum_stage_id = sqlc.narg(addendum_stage_id)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(version_id) AND record_version = sqlc.arg(record_version)
  AND addendum_reasons IS NOT NULL AND addendum_decided_at IS NULL AND deleted_at IS NULL
RETURNING id, addendum_material, addendum_decided_at, record_version;

------------------------------------------------------------------------------------------------
-- Reconciliation reads
------------------------------------------------------------------------------------------------

-- name: ListContentEntriesForReconcile :many
SELECT id, seq, entry_type, payload, occurred_at
FROM evidence_log
WHERE tenant_id = sqlc.arg(tenant_id) AND chain_key = sqlc.arg(chain_key) AND seq > sqlc.arg(after_seq)::bigint
  AND entry_type = ANY (sqlc.arg(entry_types)::text[])
ORDER BY seq
LIMIT sqlc.arg(page_size);

-- name: SectionsWrittenAgainstKTI :one
-- Key-field dependence: Sections of the Tender whose current version was written against the KTI version.
SELECT EXISTS (
  SELECT 1 FROM section s JOIN content_version cv ON cv.tenant_id = s.tenant_id AND cv.id = s.current_content_version_id
  WHERE s.tenant_id = sqlc.arg(tenant_id) AND s.tender_id = sqlc.arg(tender_id) AND s.state <> 'abandoned'
    AND cv.kti_version_id = sqlc.arg(kti_version_id)
)::boolean AS dependent;

-- name: LiveDocumentRoles :many
-- Required-document check: the roles of the Tender's live document versions.
SELECT DISTINCT document_role FROM document_version
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND deleted_at IS NULL;

-- name: ChainHeadSeq :one
SELECT last_seq FROM chain_head WHERE tenant_id = sqlc.arg(tenant_id) AND chain_key = sqlc.arg(chain_key);

-- name: ClaimProjectionChains :many
SELECT tenant_id::uuid AS tenant_id, chain_key::uuid AS chain_key
FROM claim_projection_chains(sqlc.narg(since)::timestamptz, sqlc.narg(after_tenant)::uuid, sqlc.narg(after_chain)::uuid, sqlc.arg(batch)::int);

-- name: ListChainsChangedSince :many
SELECT chain_key, last_seq
FROM chain_head
WHERE tenant_id = sqlc.arg(tenant_id) AND updated_at >= sqlc.arg(since)
ORDER BY chain_key
LIMIT sqlc.arg(page_size);

-- name: GetContentVersionRowForReconcile :one
SELECT * FROM content_version
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(content_version_id);

-- name: GetReviewOutcomeRowForReconcile :one
SELECT * FROM review_outcome
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(outcome_id);

-- ---------- Participation questions ----------

-- name: InsertParticipationQuestion :exec
-- Stage start, inside the lifecycle module's transaction. One row per entry that sets ask_participation.
INSERT INTO participation_question (id, tenant_id, tender_id, stage_id, package_id, deliverable_key, department_id,
                                    node_key, profile_version, plan)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(tender_id), sqlc.arg(stage_id), sqlc.narg(package_id),
        sqlc.arg(deliverable_key), sqlc.arg(department_id), sqlc.arg(node_key), sqlc.arg(profile_version),
        sqlc.arg(plan)::jsonb);

-- name: ListParticipationQuestions :many
-- Keyset by id within the Tender, optional Stage and state filters.
SELECT q.*, s.workflow_instance_id
FROM participation_question q JOIN stage s ON s.tenant_id = q.tenant_id AND s.id = q.stage_id
WHERE q.tenant_id = sqlc.arg(tenant_id) AND q.tender_id = sqlc.arg(tender_id)
  AND (sqlc.narg(stage_id)::uuid IS NULL OR q.stage_id = sqlc.narg(stage_id))
  AND (sqlc.narg(state)::participation_state IS NULL OR q.state = sqlc.narg(state))
  AND q.id > sqlc.arg(after_id)::uuid
ORDER BY q.id
LIMIT sqlc.arg(page_size);

-- name: LockParticipationQuestion :one
SELECT q.*, s.ended_at AS stage_ended_at, s.workflow_instance_id
FROM participation_question q JOIN stage s ON s.tenant_id = q.tenant_id AND s.id = q.stage_id
WHERE q.tenant_id = sqlc.arg(tenant_id) AND q.tender_id = sqlc.arg(tender_id) AND q.id = sqlc.arg(id)
FOR UPDATE OF q;

-- name: AnswerParticipationQuestion :one
-- The move trigger checks open to yes or declined. deliverable_id is set with yes only.
UPDATE participation_question
SET state = sqlc.arg(state), answered_by_subject_id = sqlc.arg(answered_by_subject_id), answered_at = now(),
    deliverable_id = sqlc.narg(deliverable_id)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND state = 'open' AND record_version = sqlc.arg(record_version)
RETURNING *;

-- name: GetParticipationQuestion :one
SELECT q.*, s.ended_at AS stage_ended_at, s.workflow_instance_id
FROM participation_question q JOIN stage s ON s.tenant_id = q.tenant_id AND s.id = q.stage_id
WHERE q.tenant_id = sqlc.arg(tenant_id) AND q.id = sqlc.arg(id);

-- name: ClaimParticipationSteps :many
SELECT tenant_id::uuid AS tenant_id, question_id::uuid AS question_id
FROM claim_participation_steps(sqlc.arg(batch)::int, make_interval(secs => sqlc.arg(lease_seconds)::int));

-- name: SetParticipationStepCompleted :exec
UPDATE participation_question SET step_completed_at = now()
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND step_completed_at IS NULL;

-- name: ExportSections :many
-- Reporting export, Sections: the fields of the Section review events with the last sequence of the Tender's chain.
SELECT s.id, s.tender_id, s.deliverable_id, s.state, s.updated_at AS occurred_at, h.last_seq AS chain_seq
FROM section s
JOIN chain_head h ON h.tenant_id = s.tenant_id AND h.chain_key = s.tender_id
WHERE s.tenant_id = sqlc.arg(tenant_id)
  AND (sqlc.narg(cursor_id)::uuid IS NULL OR s.id > sqlc.narg(cursor_id)::uuid)
ORDER BY s.id
LIMIT sqlc.arg(page_size);

-- name: ExportDeliverables :many
-- Reporting export, Deliverables: the fields of the TenderDeliverableChanged payload with the last sequence of the Tender's
-- chain.
SELECT d.id, d.tender_id, d.stage_id, d.package_id, d.deliverable_key, d.owning_department_id,
       d.contributing_department_ids, d.state, d.prepare_node_key, d.review_node_key, d.approve_node_key,
       d.owner_user_id, d.due_at, d.record_version, d.updated_at AS occurred_at, h.last_seq AS chain_seq
FROM deliverable d
JOIN chain_head h ON h.tenant_id = d.tenant_id AND h.chain_key = d.tender_id
WHERE d.tenant_id = sqlc.arg(tenant_id)
  AND (sqlc.narg(cursor_id)::uuid IS NULL OR d.id > sqlc.narg(cursor_id)::uuid)
ORDER BY d.id
LIMIT sqlc.arg(page_size);

-- name: UpsertGenerationCitation :exec
-- Assistance relay: keeps the artefact version and the cited document versions of a verdict frame for 24 hours
-- (TND-D151).
INSERT INTO generation_citation (tenant_id, generation_id, section_id, artefact_id, version_no, cited_document_version_ids, expires_at)
VALUES (sqlc.arg(tenant_id), sqlc.arg(generation_id), sqlc.arg(section_id), sqlc.arg(artefact_id), sqlc.arg(version_no),
        sqlc.arg(cited_document_version_ids)::text[]::uuid[], now() + interval '24 hours')
ON CONFLICT (generation_id) DO UPDATE
SET artefact_id = EXCLUDED.artefact_id, version_no = EXCLUDED.version_no,
    cited_document_version_ids = EXCLUDED.cited_document_version_ids, expires_at = EXCLUDED.expires_at;

-- name: GetGenerationCitation :one
-- Section submission from an Assistance draft: its artefact version and cited document versions.
SELECT * FROM generation_citation
WHERE tenant_id = sqlc.arg(tenant_id) AND generation_id = sqlc.arg(generation_id) AND expires_at > now();

-- name: ContentVersionOfGeneration :one
SELECT EXISTS (
  SELECT 1 FROM content_version WHERE tenant_id = sqlc.arg(tenant_id) AND section_id = sqlc.arg(section_id)
    AND generation_id = sqlc.arg(generation_id) AND generation_section_version IS NOT DISTINCT FROM sqlc.narg(generation_section_version)::text
)::boolean AS recorded;

-- name: GetCurrentContentCitations :one
-- Section submission from a draft: the cited document versions carried forward from the current version.
SELECT cv.cited_document_version_ids FROM section s
JOIN content_version cv ON cv.id = s.current_content_version_id
WHERE s.tenant_id = sqlc.arg(tenant_id) AND s.id = sqlc.arg(section_id);

-- name: ListSectionVersionsCitingDocument :many
-- Document deletion: the Section content versions whose cited set includes the deleted version (TND-D151).
SELECT cv.id, cv.section_id, s.deliverable_id
FROM content_version cv
JOIN section s ON s.id = cv.section_id
WHERE cv.tenant_id = sqlc.arg(tenant_id) AND cv.cited_document_version_ids @> ARRAY[sqlc.arg(document_version_id)::uuid];

-- name: DeleteExpiredGenerationCitations :execrows
-- Pruning job (§15.2), retention purge role across tenants: generation_citation rows past expires_at.
DELETE FROM generation_citation
WHERE generation_id IN (
  SELECT generation_id FROM generation_citation WHERE expires_at <= now() LIMIT sqlc.arg(batch_limit));

-- name: GetLibraryPromotionEntry :one
-- The entry that records a content version's promotion to the library, in the Tender's chain (LLD §7.6.9 step 8).
SELECT occurred_at, payload
FROM evidence_log
WHERE tenant_id = sqlc.arg(tenant_id) AND chain_key = sqlc.arg(chain_key) AND entry_type = 'LibraryPromotionRecorded'
  AND payload->>'content_version_id' = sqlc.arg(content_version_id)::text
ORDER BY seq
LIMIT 1;
