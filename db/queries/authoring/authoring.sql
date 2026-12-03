-- Queries of the authoring module (LLD section 4). 111 queries.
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
SELECT id, tender_id, stage_id, package_id, deliverable_key, title, skeleton_key, profile_version, eligibility, native_file,
       owning_department_id, contributing_department_ids, prepare_node_key, review_node_key, approve_node_key,
       state, record_version, created_at, updated_at
FROM deliverable
WHERE tenant_id = sqlc.arg(tenant_id)
  AND tender_id = sqlc.arg(tender_id)
  AND id > sqlc.arg(after_id)::uuid
  AND (sqlc.narg(state)::deliverable_state IS NULL OR state = sqlc.narg(state)::deliverable_state)
  AND (sqlc.narg(stage_id)::uuid IS NULL OR stage_id = sqlc.narg(stage_id)::uuid)
  AND (sqlc.narg(department_id)::uuid IS NULL OR owning_department_id = sqlc.narg(department_id)::uuid
       OR sqlc.narg(department_id)::uuid = ANY (contributing_department_ids))
  AND (sqlc.narg(package_id)::uuid IS NULL OR package_id = sqlc.narg(package_id)::uuid)
ORDER BY id
LIMIT sqlc.arg(page_size);

-- name: GetDeliverable :one
SELECT id, tender_id, stage_id, package_id, deliverable_key, title, skeleton_key, profile_version, eligibility, native_file,
       owning_department_id, contributing_department_ids, prepare_node_key, review_node_key, approve_node_key,
       state, record_version, created_at, updated_at
FROM deliverable
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND id = sqlc.arg(deliverable_id);

-- name: LockDeliverable :one
SELECT id, state, record_version, stage_id, package_id, native_file, eligibility, profile_version, skeleton_key,
       owning_department_id, contributing_department_ids, prepare_node_key, review_node_key, approve_node_key
FROM deliverable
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
SELECT d.id, d.tender_id, d.title, d.state, d.owning_department_id, d.prepare_node_key, d.review_node_key, d.approve_node_key,
       s.workflow_instance_id
FROM deliverable d
JOIN stage s ON s.tenant_id = d.tenant_id AND s.id = d.stage_id
WHERE d.tenant_id = sqlc.arg(tenant_id)
  AND s.workflow_instance_id = ANY (sqlc.arg(instance_ids)::text[]::uuid[])
  AND d.state IN ('in_preparation', 'in_review', 'awaiting_approval')
  AND d.id > sqlc.arg(after_id)::uuid
ORDER BY d.id
LIMIT sqlc.arg(page_size);

-- name: ListDeliverablesAwaitingByDepartment :many
-- The work list fallback when the engine cannot be read: Deliverables of the caller's departments, visibility only.
SELECT id, tender_id, title, state, owning_department_id, prepare_node_key, review_node_key, approve_node_key, stage_id
FROM deliverable
WHERE tenant_id = sqlc.arg(tenant_id)
  AND owning_department_id = ANY (sqlc.arg(department_ids)::text[]::uuid[])
  AND state = ANY (sqlc.arg(states)::text[]::deliverable_state[])
  AND id > sqlc.arg(after_id)::uuid
ORDER BY id
LIMIT sqlc.arg(page_size);

-- name: InsertDeliverable :one
INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, package_id, deliverable_key, title, skeleton_key, profile_version, eligibility,
                         native_file, owning_department_id, contributing_department_ids, prepare_node_key, review_node_key, approve_node_key)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(tender_id), sqlc.arg(stage_id), sqlc.narg(package_id), sqlc.arg(deliverable_key), sqlc.arg(title),
        sqlc.narg(skeleton_key), sqlc.arg(profile_version), sqlc.arg(eligibility), sqlc.arg(native_file),
        sqlc.arg(owning_department_id), sqlc.arg(contributing_department_ids), sqlc.narg(prepare_node_key),
        sqlc.narg(review_node_key), sqlc.narg(approve_node_key))
RETURNING id, state, record_version;

-- name: MoveDeliverable :one
UPDATE deliverable
SET state = sqlc.arg(new_state)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(deliverable_id) AND record_version = sqlc.arg(record_version)
RETURNING id, state, record_version;

-- name: StartDeliverableRound :one
-- A revised offer starts a new round: an Approved Deliverable joins the new bid preparation Stage with the node keys of
-- the workflow that Stage runs and returns to In preparation.
UPDATE deliverable
SET stage_id = sqlc.arg(stage_id), prepare_node_key = sqlc.narg(prepare_node_key), review_node_key = sqlc.narg(review_node_key),
    approve_node_key = sqlc.narg(approve_node_key), state = 'in_preparation'
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND id = sqlc.arg(deliverable_id) AND state = 'approved'
RETURNING id, state, record_version;

-- name: LockOpenDeliverablesOfStage :many
-- The Deliverables an ended Stage abandons: neither Approved nor Abandoned, locked in id order.
SELECT id, state, owning_department_id, contributing_department_ids, record_version
FROM deliverable
WHERE tenant_id = sqlc.arg(tenant_id) AND stage_id = sqlc.arg(stage_id) AND state NOT IN ('approved', 'abandoned')
ORDER BY id
FOR UPDATE;

-- name: SetDeliverableProfileVersion :one
UPDATE deliverable
SET profile_version = sqlc.arg(profile_version), eligibility = sqlc.arg(eligibility)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(deliverable_id) AND record_version = sqlc.arg(record_version)
RETURNING id, state, profile_version, record_version;

------------------------------------------------------------------------------------------------
-- Sections
------------------------------------------------------------------------------------------------

-- name: ListSectionsByDeliverable :many
SELECT s.id, s.deliverable_id, s.position, s.title, s.skeleton_entry_key, s.section_type, s.mandatory, s.tiers, s.state,
       s.tier_reached, s.current_content_version_id, s.depends_on_section_ids, s.record_version,
       cv.version_no AS current_version_no, cv.author_subject_id AS current_author_subject_id,
       cv.generation_id AS current_generation_id, cv.kti_version_id AS current_kti_version_id, cv.created_at AS current_version_at
FROM section s
LEFT JOIN content_version cv ON cv.tenant_id = s.tenant_id AND cv.id = s.current_content_version_id
WHERE s.tenant_id = sqlc.arg(tenant_id)
  AND s.deliverable_id = sqlc.arg(deliverable_id)
  AND s.position > sqlc.arg(after_position)::int
ORDER BY s.position
LIMIT sqlc.arg(page_size);

-- name: GetSection :one
SELECT id, deliverable_id, tender_id, position, title, skeleton_entry_key, section_type, mandatory, tiers, state, tier_reached,
       current_content_version_id, depends_on_section_ids, record_version
FROM section
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(section_id) AND tender_id = sqlc.arg(tender_id);

-- name: LockSection :one
SELECT id, deliverable_id, tender_id, state, tier_reached, tiers, current_content_version_id, record_version, mandatory
FROM section
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(section_id) AND tender_id = sqlc.arg(tender_id)
FOR UPDATE;

-- name: LockSectionsOfDeliverable :many
SELECT id, state, tier_reached, tiers, current_content_version_id, record_version, mandatory, skeleton_entry_key, position
FROM section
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
        sqlc.narg(skeleton_entry_key), sqlc.narg(section_type), sqlc.arg(mandatory), sqlc.arg(tiers), sqlc.arg(depends_on_section_ids))
RETURNING id, state, record_version;

-- name: MoveSection :one
UPDATE section
SET state = sqlc.arg(new_state), tier_reached = sqlc.arg(new_tier_reached)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(section_id) AND record_version = sqlc.arg(record_version)
RETURNING id, state, tier_reached, record_version;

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
RETURNING id, state, tier_reached, current_content_version_id, record_version;

-- name: UpdateSectionFromProfile :one
UPDATE section
SET title = sqlc.arg(title), section_type = sqlc.narg(section_type), mandatory = sqlc.arg(mandatory), tiers = sqlc.arg(tiers),
    state = sqlc.arg(new_state), tier_reached = sqlc.arg(new_tier_reached)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(section_id) AND record_version = sqlc.arg(record_version)
RETURNING id, state, tier_reached, record_version;

-- name: CountUnsubmittedMandatorySections :many
SELECT id, title
FROM section
WHERE tenant_id = sqlc.arg(tenant_id) AND deliverable_id = sqlc.arg(deliverable_id)
  AND mandatory AND state IN ('not_started', 'drafting')
ORDER BY position;

-- name: CountPendingReviewSections :one
-- Sections that declare tier 2 and have not reached it. Zero means the review step is complete.
SELECT count(*)::int AS pending
FROM section
WHERE tenant_id = sqlc.arg(tenant_id) AND deliverable_id = sqlc.arg(deliverable_id)
  AND state <> 'abandoned' AND 2 = ANY (tiers) AND tier_reached < 2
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
SELECT section_id, saved_by_subject_id, protected, record_version, updated_at
FROM section_draft
WHERE tenant_id = sqlc.arg(tenant_id) AND section_id = sqlc.arg(section_id);

-- name: InsertSectionDraft :one
INSERT INTO section_draft (tenant_id, section_id, saved_by_subject_id, protected)
VALUES (sqlc.arg(tenant_id), sqlc.arg(section_id), sqlc.arg(saved_by_subject_id), sqlc.arg(protected))
RETURNING section_id, record_version, updated_at;

-- name: UpdateSectionDraft :one
UPDATE section_draft
SET saved_by_subject_id = sqlc.arg(saved_by_subject_id), protected = sqlc.arg(protected)
WHERE tenant_id = sqlc.arg(tenant_id) AND section_id = sqlc.arg(section_id) AND record_version = sqlc.arg(record_version)
RETURNING section_id, record_version, updated_at;

-- name: DeleteSectionDraft :execrows
DELETE FROM section_draft
WHERE tenant_id = sqlc.arg(tenant_id) AND section_id = sqlc.arg(section_id);

-- name: DeleteDraftsOfDeliverable :execrows
DELETE FROM section_draft d
WHERE d.tenant_id = sqlc.arg(tenant)
  AND d.section_id IN (SELECT s.id FROM section s WHERE s.tenant_id = sqlc.arg(tenant) AND s.deliverable_id = sqlc.arg(deliverable));

------------------------------------------------------------------------------------------------
-- Content versions
------------------------------------------------------------------------------------------------

-- name: ListContentVersions :many
SELECT id, section_id, version_no, content_hash, author_subject_id, generation_id, generation_section_version,
       kti_version_id, caused_by_comment_id, file_name, media_type, created_at
FROM content_version
WHERE tenant_id = sqlc.arg(tenant_id) AND section_id = sqlc.arg(section_id) AND version_no < sqlc.arg(before_version_no)::int
ORDER BY version_no DESC
LIMIT sqlc.arg(page_size);

-- name: GetContentVersion :one
SELECT id, section_id, version_no, object_key, content_hash, author_subject_id, generation_id, generation_section_version,
       kti_version_id, caused_by_comment_id, file_name, media_type, created_at
FROM content_version
WHERE tenant_id = sqlc.arg(tenant_id) AND section_id = sqlc.arg(section_id) AND id = sqlc.arg(content_version_id);

-- name: NextContentVersionNo :one
SELECT (COALESCE(max(version_no), 0) + 1)::int AS next_no
FROM content_version
WHERE tenant_id = sqlc.arg(tenant_id) AND section_id = sqlc.arg(section_id);

-- name: InsertContentVersion :one
INSERT INTO content_version (id, tenant_id, section_id, version_no, object_key, content_hash, author_subject_id,
                             generation_id, generation_section_version, kti_version_id, caused_by_comment_id, file_name, media_type)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(section_id), sqlc.arg(version_no), sqlc.arg(object_key), sqlc.arg(content_hash),
        sqlc.arg(author_subject_id), sqlc.narg(generation_id), sqlc.narg(generation_section_version), sqlc.narg(kti_version_id),
        sqlc.narg(caused_by_comment_id), sqlc.narg(file_name), sqlc.narg(media_type))
RETURNING id, version_no, created_at;

-- name: ContentVersionExistsForGeneration :one
SELECT id, section_id
FROM content_version
WHERE tenant_id = sqlc.arg(tenant_id) AND generation_id = sqlc.arg(generation_id)
  AND generation_section_version = sqlc.arg(generation_section_version);

------------------------------------------------------------------------------------------------
-- Review outcomes
------------------------------------------------------------------------------------------------

-- name: InsertReviewOutcome :one
INSERT INTO review_outcome (id, tenant_id, section_id, content_version_id, tier, approved, actor_subject_id, return_target_node_key)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(section_id), sqlc.arg(content_version_id), sqlc.arg(tier), sqlc.arg(approved),
        sqlc.arg(actor_subject_id), sqlc.narg(return_target_node_key))
RETURNING id, created_at;

-- name: ListReviewOutcomesBySection :many
SELECT id, section_id, content_version_id, tier, approved, actor_subject_id, return_target_node_key, created_at
FROM review_outcome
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
RETURNING id, record_version, created_at;

-- name: GetComment :one
SELECT id, section_id, content_version_id, parent_comment_id, review_outcome_id, author_subject_id, system_authored,
       resolved_by_subject_id, resolved_at, protected, record_version, created_at, updated_at
FROM comment
WHERE tenant_id = sqlc.arg(tenant_id) AND section_id = sqlc.arg(section_id) AND id = sqlc.arg(comment_id);

-- name: ListComments :many
SELECT id, section_id, content_version_id, parent_comment_id, review_outcome_id, author_subject_id, system_authored,
       resolved_by_subject_id, resolved_at, protected, record_version, created_at
FROM comment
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
RETURNING id, resolved_by_subject_id, resolved_at, record_version;

-- name: ReopenComment :one
UPDATE comment
SET resolved_by_subject_id = NULL, resolved_at = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(comment_id) AND record_version = sqlc.arg(record_version) AND resolved_at IS NOT NULL
RETURNING id, record_version;

-- name: CountOpenCommentsBySection :many
SELECT section_id, count(*)::int AS open_comments
FROM comment
WHERE tenant_id = sqlc.arg(tenant_id) AND section_id = ANY (sqlc.arg(section_ids)::text[]::uuid[]) AND resolved_at IS NULL
GROUP BY section_id;

------------------------------------------------------------------------------------------------
-- Gaps
------------------------------------------------------------------------------------------------

-- name: ListGapsByTender :many
SELECT g.id, g.tender_id, g.source, g.subject_key, g.section_id, g.state, g.resolution, g.clarification_item_id,
       g.closed_by_subject_id, g.closed_at, g.protected, g.record_version, g.created_at
FROM gap g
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
SELECT id, tender_id, source, subject_key, section_id, state, resolution, clarification_item_id, closed_by_subject_id,
       closed_at, protected, record_version, created_at
FROM gap
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND id = sqlc.arg(gap_id);

-- name: FindOpenGapBySubject :one
SELECT id, state, record_version
FROM gap
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND source = sqlc.arg(source)
  AND subject_key IS NOT DISTINCT FROM sqlc.narg(subject_key)::text
  AND section_id IS NOT DISTINCT FROM sqlc.narg(section_id)::uuid
  AND state <> 'closed'
LIMIT 1;

-- name: InsertGap :one
INSERT INTO gap (id, tenant_id, tender_id, source, subject_key, section_id, protected)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(tender_id), sqlc.arg(source), sqlc.narg(subject_key), sqlc.narg(section_id), sqlc.arg(protected))
RETURNING id, state, record_version;

-- name: MoveGapToAwaiting :one
UPDATE gap
SET state = 'awaiting_external_input', clarification_item_id = sqlc.narg(clarification_item_id)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(gap_id) AND record_version = sqlc.arg(record_version) AND state = 'open'
RETURNING id, state, record_version;

-- name: ReopenGap :one
UPDATE gap
SET state = 'open', clarification_item_id = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(gap_id) AND record_version = sqlc.arg(record_version) AND state = 'awaiting_external_input'
RETURNING id, state, record_version;

-- name: CloseGap :one
UPDATE gap
SET state = 'closed', resolution = sqlc.arg(resolution), closed_by_subject_id = sqlc.narg(closed_by_subject_id),
    closed_at = now(), protected = sqlc.arg(protected)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(gap_id) AND record_version = sqlc.arg(record_version) AND state <> 'closed'
RETURNING id, state, resolution, record_version;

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
SELECT id, tender_id, stage_id, package_id, vendor_id, from_counterparty, raised_by_department_id, round, parent_item_id,
       state, reference, impact, confidential, late, source_document_version_id, issued_in_submission_id,
       issued_at, responded_at, accepted_at, protected, record_version, created_at
FROM clarification_item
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
SELECT id, tender_id, stage_id, package_id, vendor_id, from_counterparty, raised_by_department_id, round, parent_item_id,
       state, reference, impact, confidential, late, source_document_version_id, issued_in_submission_id,
       issued_at, responded_at, accepted_at, protected, record_version, created_at
FROM clarification_item
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND id = sqlc.arg(item_id);

-- name: InsertClarificationItem :one
INSERT INTO clarification_item (id, tenant_id, tender_id, stage_id, package_id, vendor_id, from_counterparty, raised_by_department_id,
                                round, parent_item_id, state, reference, confidential, source_document_version_id, issued_at, protected)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(tender_id), sqlc.narg(stage_id), sqlc.narg(package_id), sqlc.narg(vendor_id),
        sqlc.arg(from_counterparty), sqlc.narg(raised_by_department_id), sqlc.arg(round), sqlc.narg(parent_item_id),
        sqlc.arg(state), sqlc.narg(reference), sqlc.arg(confidential), sqlc.narg(source_document_version_id),
        sqlc.narg(issued_at), sqlc.arg(protected))
RETURNING id, state, record_version;

-- name: EditDraftedClarificationItem :one
UPDATE clarification_item
SET package_id = sqlc.narg(package_id), vendor_id = sqlc.narg(vendor_id), stage_id = sqlc.narg(stage_id),
    confidential = sqlc.arg(confidential), reference = sqlc.narg(reference), protected = sqlc.arg(protected)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(item_id) AND record_version = sqlc.arg(record_version) AND state = 'drafted'
RETURNING id, record_version;

-- name: AssessClarificationItem :one
UPDATE clarification_item
SET impact = sqlc.narg(impact), reference = sqlc.narg(reference), protected = sqlc.arg(protected)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(item_id) AND record_version = sqlc.arg(record_version)
  AND state IN ('issued', 'responded')
RETURNING id, record_version;

-- name: DeleteDraftedClarificationItem :execrows
DELETE FROM clarification_item
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(item_id) AND record_version = sqlc.arg(record_version)
  AND state = 'drafted' AND parent_item_id IS NULL;

-- name: IssueClarificationItem :one
UPDATE clarification_item
SET state = 'issued', issued_at = sqlc.arg(issued_at), issued_in_submission_id = sqlc.arg(issued_in_submission_id), late = sqlc.arg(late)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(item_id) AND record_version = sqlc.arg(record_version) AND state = 'drafted'
RETURNING id, state, issued_at, record_version;

-- name: RecordClarificationResponse :one
UPDATE clarification_item
SET state = 'responded', responded_at = sqlc.arg(responded_at), impact = sqlc.narg(impact), protected = sqlc.arg(protected)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(item_id) AND record_version = sqlc.arg(record_version)
  AND state = 'issued' AND NOT from_counterparty
RETURNING id, state, responded_at, record_version;

-- name: AcceptClarificationItem :one
UPDATE clarification_item
SET state = 'accepted', accepted_at = now(), protected = sqlc.arg(protected)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(item_id) AND record_version = sqlc.arg(record_version)
  AND ((state = 'responded' AND NOT from_counterparty) OR (state = 'issued' AND from_counterparty))
RETURNING id, state, accepted_at, record_version;

-- name: MarkClarificationFollowedUp :one
UPDATE clarification_item
SET state = 'followed_up'
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(item_id) AND record_version = sqlc.arg(record_version)
  AND state = 'responded' AND NOT from_counterparty
RETURNING id, state, round, record_version;

-- name: ClearGapLinkOfItem :one
UPDATE gap
SET state = 'open', clarification_item_id = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND clarification_item_id = sqlc.arg(item_id) AND state = 'awaiting_external_input'
RETURNING id, record_version;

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
RETURNING id, record_version, created_at;

-- name: GetAutomationRun :one
SELECT id, deliverable_id, generation_id, artefact_id, started_by_subject_id, principal_id, auto_release_outline,
       outline_version, outline_released_by_subject_id, outline_released_at, outline_released_automatically,
       ended_at, end_reason, record_version, created_at
FROM automation_run
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(run_id);

-- name: GetLiveRunOfDeliverable :one
SELECT id, deliverable_id, generation_id, artefact_id, started_by_subject_id, principal_id, auto_release_outline,
       outline_version, outline_released_at, record_version, created_at
FROM automation_run
WHERE tenant_id = sqlc.arg(tenant_id) AND deliverable_id = sqlc.arg(deliverable_id) AND ended_at IS NULL;

-- name: GetAutomationRunByGeneration :one
SELECT id, deliverable_id, generation_id, auto_release_outline, outline_version, outline_released_at, ended_at, end_reason,
       started_by_subject_id, principal_id, record_version
FROM automation_run
WHERE tenant_id = sqlc.arg(tenant_id) AND generation_id = sqlc.arg(generation_id);

-- name: ListAutomationRunsOfDeliverable :many
SELECT id, deliverable_id, generation_id, started_by_subject_id, principal_id, auto_release_outline, outline_version,
       outline_released_by_subject_id, outline_released_at, outline_released_automatically, ended_at, end_reason, record_version, created_at
FROM automation_run
WHERE tenant_id = sqlc.arg(tenant_id) AND deliverable_id = sqlc.arg(deliverable_id) AND id > sqlc.arg(after_id)::uuid
ORDER BY id
LIMIT sqlc.arg(page_size);

-- name: SetRunGeneration :one
UPDATE automation_run
SET generation_id = sqlc.arg(generation_id), artefact_id = sqlc.arg(artefact_id)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(run_id) AND generation_id IS NULL AND ended_at IS NULL
RETURNING id, generation_id, record_version;

-- name: ReleaseRunOutline :one
UPDATE automation_run
SET outline_version = sqlc.arg(outline_version), outline_released_by_subject_id = sqlc.arg(released_by_subject_id),
    outline_released_at = now(), outline_released_automatically = sqlc.arg(released_automatically)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(run_id) AND generation_id IS NOT NULL
  AND outline_released_at IS NULL AND ended_at IS NULL
RETURNING id, outline_version, outline_released_at, record_version;

-- name: EndAutomationRun :one
UPDATE automation_run
SET ended_at = sqlc.arg(ended_at), end_reason = sqlc.arg(end_reason)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(run_id) AND ended_at IS NULL
RETURNING id, ended_at, end_reason, record_version;

-- name: ListStartingRunsForRetry :many
-- Reconciliation, one tenant at a time under the loop role `tender_loop`: runs whose start call never answered.
SELECT id, tenant_id, deliverable_id, started_by_subject_id, principal_id, auto_release_outline, created_at
FROM automation_run
WHERE tenant_id = sqlc.arg(tenant_id) AND ended_at IS NULL AND generation_id IS NULL AND created_at < sqlc.arg(older_than)
ORDER BY created_at
LIMIT sqlc.arg(page_size);

-- name: ListStartedRunsWithoutEnd :many
-- Reconciliation: started runs with no terminal event past the bound.
SELECT id, deliverable_id, generation_id, auto_release_outline, outline_released_at, created_at
FROM automation_run
WHERE tenant_id = sqlc.arg(tenant_id) AND ended_at IS NULL AND generation_id IS NOT NULL AND created_at < sqlc.arg(older_than)
ORDER BY created_at
LIMIT sqlc.arg(page_size);

-- name: ListRunsToCancelByClosure :many
-- Live runs whose Deliverable is abandoned or whose Tender reached a closed state.
SELECT r.id, r.deliverable_id, r.generation_id
FROM automation_run r
JOIN deliverable d ON d.tenant_id = r.tenant_id AND d.id = r.deliverable_id
JOIN tender t ON t.tenant_id = d.tenant_id AND t.id = d.tender_id
WHERE r.tenant_id = sqlc.arg(tenant_id) AND r.ended_at IS NULL
  AND (d.state = 'abandoned' OR t.terminal_at IS NOT NULL)
ORDER BY r.created_at
LIMIT sqlc.arg(page_size);

------------------------------------------------------------------------------------------------
-- Drafting preferences
------------------------------------------------------------------------------------------------

-- name: ListDraftingPreferences :many
SELECT id, user_id, capability, automation, record_version, updated_at
FROM drafting_preference
WHERE tenant_id = sqlc.arg(tenant_id) AND user_id = sqlc.arg(user_id)
  AND (sqlc.narg(capability)::text IS NULL OR capability = sqlc.narg(capability)::text)
  AND id > sqlc.arg(after_id)::uuid
ORDER BY id
LIMIT sqlc.arg(page_size);

-- name: UpsertDraftingPreference :one
INSERT INTO drafting_preference (id, tenant_id, user_id, capability, automation)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(user_id), sqlc.arg(capability), sqlc.arg(automation))
ON CONFLICT (tenant_id, user_id, capability) DO UPDATE SET automation = EXCLUDED.automation
RETURNING id, capability, automation, record_version, updated_at;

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
SELECT dv.id, dv.tender_id, dv.document_id, dv.version_no, dv.name, dv.document_role, dv.received_at, dv.addendum_reasons
FROM document_version dv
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

-- name: ListChainsChangedSince :many
SELECT chain_key, last_seq
FROM chain_head
WHERE tenant_id = sqlc.arg(tenant_id) AND updated_at >= sqlc.arg(since)
ORDER BY chain_key
LIMIT sqlc.arg(page_size);

-- name: GetContentVersionRowForReconcile :one
SELECT id, section_id, version_no, object_key, content_hash, author_subject_id, generation_id, generation_section_version,
       kti_version_id, caused_by_comment_id, file_name, media_type
FROM content_version
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(content_version_id);

-- name: GetReviewOutcomeRowForReconcile :one
SELECT id, section_id, content_version_id, tier, approved, actor_subject_id, return_target_node_key
FROM review_outcome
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
SELECT q.id, q.stage_id, q.package_id, q.deliverable_key, q.plan ->> 'title' AS title, q.department_id, q.node_key,
       q.state, q.answered_by_subject_id, q.answered_at, q.deliverable_id, q.record_version
FROM participation_question q
WHERE q.tenant_id = sqlc.arg(tenant_id) AND q.tender_id = sqlc.arg(tender_id)
  AND (sqlc.narg(stage_id)::uuid IS NULL OR q.stage_id = sqlc.narg(stage_id))
  AND (sqlc.narg(state)::participation_state IS NULL OR q.state = sqlc.narg(state))
  AND q.id > sqlc.arg(after_id)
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

-- name: SetParticipationStepCompleted :exec
UPDATE participation_question SET step_completed_at = now()
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND step_completed_at IS NULL;

-- name: ListParticipationStepsDue :many
-- Decision step job. The claim across tenants, run inside the job claim function. Answered questions whose step completion is not confirmed.
SELECT q.*, s.workflow_instance_id
FROM participation_question q JOIN stage s ON s.tenant_id = q.tenant_id AND s.id = q.stage_id
WHERE q.state <> 'open' AND q.step_completed_at IS NULL AND q.answered_at < now() - interval '30 seconds'
ORDER BY q.answered_at
LIMIT sqlc.arg(batch_limit)
FOR UPDATE OF q SKIP LOCKED;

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
       d.record_version, d.updated_at AS occurred_at, h.last_seq AS chain_seq
FROM deliverable d
JOIN chain_head h ON h.tenant_id = d.tenant_id AND h.chain_key = d.tender_id
WHERE d.tenant_id = sqlc.arg(tenant_id)
  AND (sqlc.narg(cursor_id)::uuid IS NULL OR d.id > sqlc.narg(cursor_id)::uuid)
ORDER BY d.id
LIMIT sqlc.arg(page_size);

-- name: UpsertGenerationCitation :exec
-- Assistance relay: keeps the cited document versions of a verdict frame for 24 hours (TND-D151).
INSERT INTO generation_citation (tenant_id, generation_id, section_id, cited_document_version_ids, expires_at)
VALUES (sqlc.arg(tenant_id), sqlc.arg(generation_id), sqlc.arg(section_id), sqlc.arg(cited_document_version_ids)::text[]::uuid[], now() + interval '24 hours')
ON CONFLICT (tenant_id, generation_id) DO UPDATE
SET cited_document_version_ids = EXCLUDED.cited_document_version_ids, expires_at = EXCLUDED.expires_at;

-- name: GetGenerationCitation :one
-- Section submission from an Assistance draft: the cited document versions of its generation.
SELECT cited_document_version_ids FROM generation_citation
WHERE tenant_id = sqlc.arg(tenant_id) AND generation_id = sqlc.arg(generation_id) AND expires_at > now();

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
-- Pruning job: generation_citation rows past expires_at.
DELETE FROM generation_citation WHERE expires_at <= now();
