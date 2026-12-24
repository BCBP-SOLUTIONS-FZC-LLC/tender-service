-- Queries of the procurement module (LLD section 4). 24 queries.
-- Row-level security supplies the tenant; every tenant-scoped query still filters by tenant_id.

-- ---------- Packages ----------

-- name: ListPackagesByTender :many
-- The package list of a Tender with the counts of its current round. Invited counts every invitation of the round.
-- Responded counts declined, offer_received and late. Outstanding counts invited and acknowledged.
SELECT p.id, p.ordinal, p.name, p.owning_department_id, p.state, p.round, p.offer_due_at, p.section_id, p.abandon_reason,
       p.record_version, p.updated_at,
       COALESCE(c.invited, 0)::int AS invited_count,
       COALESCE(c.responded, 0)::int AS responded_count,
       COALESCE(c.outstanding, 0)::int AS outstanding_count
FROM package p
LEFT JOIN LATERAL (
  SELECT count(*) AS invited,
         count(*) FILTER (WHERE i.status IN ('declined', 'offer_received', 'late')) AS responded,
         count(*) FILTER (WHERE i.status IN ('invited', 'acknowledged')) AS outstanding
  FROM invitation i
  WHERE i.tenant_id = p.tenant_id AND i.package_id = p.id AND i.round = p.round
) c ON true
WHERE p.tenant_id = sqlc.arg(tenant_id) AND p.tender_id = sqlc.arg(tender_id)
  AND (sqlc.narg(state)::package_state IS NULL OR p.state = sqlc.narg(state)::package_state)
  AND (sqlc.narg(cursor_ordinal)::int IS NULL OR p.ordinal > sqlc.narg(cursor_ordinal)::int)
ORDER BY p.ordinal
LIMIT sqlc.arg(page_size);

-- name: GetPackage :one
SELECT * FROM package WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: GetPackageView :one
-- One Package of a Tender with the counts of its current round, as ListPackagesByTender counts them.
SELECT p.id, p.ordinal, p.name, p.owning_department_id, p.state, p.round, p.offer_due_at, p.section_id, p.abandon_reason,
       p.record_version, p.updated_at,
       COALESCE(c.invited, 0)::int AS invited_count,
       COALESCE(c.responded, 0)::int AS responded_count,
       COALESCE(c.outstanding, 0)::int AS outstanding_count
FROM package p
LEFT JOIN LATERAL (
  SELECT count(*) AS invited,
         count(*) FILTER (WHERE i.status IN ('declined', 'offer_received', 'late')) AS responded,
         count(*) FILTER (WHERE i.status IN ('invited', 'acknowledged')) AS outstanding
  FROM invitation i
  WHERE i.tenant_id = p.tenant_id AND i.package_id = p.id AND i.round = p.round
) c ON true
WHERE p.tenant_id = sqlc.arg(tenant_id) AND p.tender_id = sqlc.arg(tender_id) AND p.id = sqlc.arg(id);

-- name: SectionOfTender :one
SELECT EXISTS (
  SELECT 1 FROM section WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND id = sqlc.arg(id)
)::boolean AS present;

-- name: ApprovedPackageListCandidates :many
-- The approved Deliverables of the Tender's Stage-level subcontractor_procurement Stages. The package list is the one
-- whose key the pinned profile version names under the role package_list (§7.4.13 step 32).
SELECT d.deliverable_key, d.profile_version
FROM deliverable d
JOIN stage s ON s.tenant_id = d.tenant_id AND s.id = d.stage_id
WHERE d.tenant_id = sqlc.arg(tenant_id) AND d.tender_id = sqlc.arg(tender_id) AND d.state = 'approved'
  AND d.package_id IS NULL AND s.package_id IS NULL AND s.stage_type = 'subcontractor_procurement'
ORDER BY d.deliverable_key, d.profile_version;

-- name: GetPackageForUpdate :one
SELECT * FROM package WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) FOR UPDATE;

-- name: InsertPackage :one
-- The ordinal is the next free position. A concurrent insert of the same ordinal fails on the unique key and the caller retries.
INSERT INTO package (id, tenant_id, tender_id, ordinal, name, owning_department_id, offer_due_at, section_id)
SELECT sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(tender_id),
       COALESCE((SELECT max(ordinal) FROM package WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id)), 0) + 1,
       sqlc.arg(name), sqlc.arg(owning_department_id), sqlc.narg(offer_due_at), sqlc.narg(section_id)
RETURNING id, ordinal, state, round, record_version, created_at;

-- name: UpdatePackage :one
UPDATE package
SET name = COALESCE(sqlc.narg(name), name),
    offer_due_at = COALESCE(sqlc.narg(offer_due_at), offer_due_at),
    section_id = COALESCE(sqlc.narg(section_id), section_id),
    owning_department_id = COALESCE(sqlc.narg(owning_department_id), owning_department_id)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND record_version = sqlc.arg(record_version)
  AND state NOT IN ('selected', 'abandoned')
RETURNING id, record_version, updated_at;

-- name: MovePackageToIssued :one
UPDATE package SET state = 'issued'
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND state = 'drafting' AND offer_due_at IS NOT NULL
RETURNING id, round, record_version;

-- name: MovePackageToEvaluation :one
UPDATE package SET state = 'under_evaluation'
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND state = 'offers_received'
RETURNING id, round, record_version;

-- name: PackageHasLiveStage :one
SELECT EXISTS (
  SELECT 1 FROM stage
  WHERE tenant_id = sqlc.arg(tenant_id) AND package_id = sqlc.arg(package_id) AND stage_type = sqlc.arg(stage_type)::stage_type
    AND ended_at IS NULL
);

-- name: MovePackageToSelected :one
UPDATE package SET state = 'selected'
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND state = 'under_evaluation'
RETURNING id, round, record_version;

-- name: RetenderPackage :one
-- Back to drafting with the round raised by exactly one. A new offer due date is required when the old one has passed.
UPDATE package
SET state = 'drafting', round = round + 1, offer_due_at = COALESCE(sqlc.narg(offer_due_at), offer_due_at)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND state IN ('offers_received', 'under_evaluation', 'selected')
RETURNING id, round, record_version;

-- name: AbandonPackage :one
UPDATE package SET state = 'abandoned', abandon_reason = 'by_user'
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND state IN ('drafting', 'issued', 'offers_received', 'under_evaluation')
RETURNING id, record_version;

-- name: AbandonOpenPackagesOnClose :many
-- Closing cascade. A selected package stays as it is. The state before the move is returned for PackageAbandoned.
WITH open AS (
  SELECT c.id, c.state FROM package c
  WHERE c.tenant_id = sqlc.arg(tenant_id)::uuid AND c.tender_id = sqlc.arg(tender_id)::uuid
    AND c.state IN ('drafting', 'issued', 'offers_received', 'under_evaluation')
  ORDER BY c.ordinal
  FOR UPDATE
)
UPDATE package p SET state = 'abandoned', abandon_reason = 'tender_closed'
FROM open o
WHERE p.tenant_id = sqlc.arg(tenant_id)::uuid AND p.id = o.id
RETURNING p.id, p.ordinal, p.round, o.state AS from_state;

-- name: ListPackagesDueToClose :many
-- The claim across tenants, run inside the job claim function. The deadline job: issued packages whose offer due date has passed. One package per transaction.
SELECT tenant_id, id, tender_id, round, offer_due_at
FROM package
WHERE state = 'issued' AND offer_due_at <= sqlc.arg(now)::timestamptz
ORDER BY offer_due_at, id
LIMIT sqlc.arg(page_size)
FOR UPDATE SKIP LOCKED;

-- name: ClaimPackageCloses :many
SELECT tenant_id::uuid AS tenant_id, package_id::uuid AS package_id
FROM claim_package_closes(sqlc.arg(batch)::int, make_interval(secs => sqlc.arg(lease_seconds)::int));

-- name: ClaimPackageReminders :many
SELECT tenant_id::uuid AS tenant_id, package_id::uuid AS package_id
FROM claim_package_reminders(sqlc.arg(since)::timestamptz, sqlc.arg(until)::timestamptz, sqlc.arg(batch)::int,
                             make_interval(secs => sqlc.arg(lease_seconds)::int));

-- name: ClosePackage :one
UPDATE package SET state = 'offers_received', job_lease_until = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND state = 'issued' AND offer_due_at <= now()
RETURNING id;

-- name: ListPackagesClosingSoon :many
-- The claim across tenants, run inside the job claim function. The day-before reminder: issued packages that close inside the window and still have
-- outstanding invitations. The reminder event id is derived from the package, the round and the due date.
SELECT p.tenant_id, p.id AS package_id, p.tender_id, p.round, p.offer_due_at,
       (SELECT count(*) FROM invitation i WHERE i.tenant_id = p.tenant_id AND i.package_id = p.id AND i.round = p.round
          AND i.status IN ('invited', 'acknowledged'))::int AS outstanding_count
FROM package p
WHERE p.state = 'issued' AND p.offer_due_at > sqlc.arg(window_start)::timestamptz AND p.offer_due_at <= sqlc.arg(window_end)::timestamptz
  AND EXISTS (SELECT 1 FROM invitation i WHERE i.tenant_id = p.tenant_id AND i.package_id = p.id AND i.round = p.round
              AND i.status IN ('invited', 'acknowledged'))
ORDER BY p.offer_due_at, p.id;

-- name: ListProcurementClosingPackages :many
-- Procurement's work list: issued packages that close inside the horizon with their outstanding invitations.
SELECT p.id AS package_id, p.tender_id, p.name AS package_name, p.round, p.offer_due_at, t.title AS tender_title,
       t.restricted AS tender_restricted, p.owning_department_id,
       (SELECT count(*) FROM invitation i WHERE i.tenant_id = p.tenant_id AND i.package_id = p.id AND i.round = p.round
          AND i.status IN ('invited', 'acknowledged'))::int AS outstanding_count
FROM package p
JOIN tender t ON t.tenant_id = p.tenant_id AND t.id = p.tender_id
WHERE p.tenant_id = sqlc.arg(tenant_id) AND p.state = 'issued' AND p.offer_due_at <= sqlc.arg(horizon)::timestamptz
  AND t.state NOT IN ('rejected', 'declined', 'lost', 'lapsed', 'withdrawn', 'contracted')
  AND EXISTS (SELECT 1 FROM invitation i WHERE i.tenant_id = p.tenant_id AND i.package_id = p.id AND i.round = p.round
              AND i.status IN ('invited', 'acknowledged'))
  AND (sqlc.narg(cursor_due_at)::timestamptz IS NULL OR (p.offer_due_at, p.id) > (sqlc.narg(cursor_due_at)::timestamptz, sqlc.narg(cursor_id)::uuid))
ORDER BY p.offer_due_at, p.id
LIMIT sqlc.arg(page_size);

-- name: ListProposedVendorIssuesForTenant :many
-- Procurement's cross-Tender work list of proposed vendor issues, or those of the one Tender named. Restricted Tenders
-- are filtered per item afterwards.
SELECT dv.id AS document_version_id, dv.tender_id, dv.received_at, dv.name AS document_name,
       p.id AS package_id, p.name AS package_name, p.round, p.state AS package_state, p.offer_due_at,
       t.title AS tender_title, t.restricted AS tender_restricted
FROM document_version dv
JOIN package p ON p.tenant_id = dv.tenant_id AND p.tender_id = dv.tender_id
JOIN tender t ON t.tenant_id = dv.tenant_id AND t.id = dv.tender_id
WHERE dv.tenant_id = sqlc.arg(tenant_id)
  AND (sqlc.narg(tender_id)::uuid IS NULL OR dv.tender_id = sqlc.narg(tender_id)::uuid)
  AND dv.deleted_at IS NULL AND dv.purged_at IS NULL
  AND dv.package_id IS NULL AND dv.vendor_id IS NULL AND dv.partner_id IS NULL
  AND dv.document_role = ANY(sqlc.arg(addendum_roles)::text[])
  AND p.state IN ('drafting', 'issued', 'offers_received', 'under_evaluation')
  AND t.state NOT IN ('rejected', 'declined', 'lost', 'lapsed', 'withdrawn', 'contracted')
  AND NOT EXISTS (
        SELECT 1 FROM submission_record s
        WHERE s.tenant_id = dv.tenant_id AND s.kind = 'vendor_package' AND s.package_id = p.id
          AND s.about_document_version_id = dv.id)
  AND (sqlc.narg(cursor_received_at)::timestamptz IS NULL
       OR (dv.received_at, dv.id, p.id) > (sqlc.narg(cursor_received_at)::timestamptz, sqlc.narg(cursor_document_id)::uuid, sqlc.narg(cursor_package_id)::uuid))
ORDER BY dv.received_at, dv.id, p.id
LIMIT sqlc.arg(page_size);

-- ---------- Post-bid register ----------

-- name: ListPostBidItems :many
SELECT id, kind, parent_item_id, submission_id, occurred_on, recorded_by_subject_id, recorded_at, protected, record_version, updated_at
FROM post_bid_item
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id)
  AND (sqlc.narg(kind)::post_bid_kind IS NULL OR kind = sqlc.narg(kind)::post_bid_kind)
  AND (sqlc.narg(submission_id)::uuid IS NULL OR submission_id = sqlc.narg(submission_id)::uuid)
  AND (sqlc.narg(cursor_recorded_at)::timestamptz IS NULL
       OR (recorded_at, id) > (sqlc.narg(cursor_recorded_at)::timestamptz, sqlc.narg(cursor_id)::uuid))
ORDER BY recorded_at, id
LIMIT sqlc.arg(page_size);

-- name: PostBidHasCurrentMainOffer :one
-- A current record is one that no later record corrects (LLD §3.6).
SELECT EXISTS (SELECT 1 FROM submission_record s
               WHERE s.tenant_id = sqlc.arg(tenant_id) AND s.tender_id = sqlc.arg(tender_id) AND s.kind = 'main_offer'
                 AND NOT EXISTS (SELECT 1 FROM submission_record c WHERE c.corrects_submission_id = s.id)) AS present;

-- name: PostBidIsCurrentOffer :one
SELECT EXISTS (SELECT 1 FROM submission_record s
               WHERE s.tenant_id = sqlc.arg(tenant_id) AND s.tender_id = sqlc.arg(tender_id) AND s.id = sqlc.arg(id)
                 AND s.kind IN ('main_offer', 'revised_offer')
                 AND NOT EXISTS (SELECT 1 FROM submission_record c WHERE c.corrects_submission_id = s.id)) AS current;

-- name: PostBidIsSubmissionOfTender :one
SELECT EXISTS (SELECT 1 FROM submission_record
               WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND id = sqlc.arg(id)) AS present;

-- name: GetPostBidItem :one
SELECT * FROM post_bid_item WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: InsertPostBidItem :one
INSERT INTO post_bid_item (id, tenant_id, tender_id, kind, parent_item_id, submission_id, occurred_on, recorded_by_subject_id, recorded_at, protected)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(tender_id), sqlc.arg(kind), sqlc.narg(parent_item_id), sqlc.narg(submission_id),
        sqlc.narg(occurred_on), sqlc.arg(recorded_by_subject_id), sqlc.arg(recorded_at), sqlc.arg(protected))
RETURNING id, record_version, created_at;

-- name: UpdatePostBidItem :one
-- An item is edited in place. The kind and the Tender never change.
UPDATE post_bid_item
SET parent_item_id = COALESCE(sqlc.narg(parent_item_id), parent_item_id),
    submission_id = COALESCE(sqlc.narg(submission_id), submission_id),
    occurred_on = COALESCE(sqlc.narg(occurred_on), occurred_on),
    protected = COALESCE(sqlc.narg(protected), protected)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND record_version = sqlc.arg(record_version)
RETURNING id, record_version, updated_at;
