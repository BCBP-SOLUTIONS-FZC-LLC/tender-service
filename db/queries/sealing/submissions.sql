-- Submission records and what they name (LLD §7.4.15, §7.4.16, §7.4.23).

-- name: InsertSubmissionSealed :exec
-- A record whose sealed object is stored. The Tender row is locked by the caller.
INSERT INTO submission_record (
  id, tenant_id, tender_id, kind, channel, sent_at, issued_by_subject_id, envelope, submission_group_id,
  revises_submission_id, corrects_submission_id, package_id, about_document_version_id, proof_document_version_id,
  proof_kind, included_artifact_ids, submission_package_id, submission_package_hash, sealed_object_key, sealed_hash,
  seal_key_version, sealed_at, source, seal_version, tsa_profile
) VALUES (
  sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(tender_id), sqlc.arg(kind), sqlc.arg(channel), sqlc.arg(sent_at),
  sqlc.arg(issued_by_subject_id), sqlc.narg(envelope), sqlc.narg(submission_group_id), sqlc.narg(revises_submission_id),
  sqlc.narg(corrects_submission_id), sqlc.narg(package_id), sqlc.narg(about_document_version_id),
  sqlc.narg(proof_document_version_id), sqlc.narg(proof_kind), sqlc.arg(included_artifact_ids)::text[]::uuid[],
  sqlc.narg(submission_package_id), sqlc.narg(submission_package_hash), sqlc.arg(sealed_object_key), sqlc.arg(sealed_hash),
  sqlc.arg(seal_key_version), sqlc.arg(sealed_at), sqlc.arg(source), sqlc.arg(seal_version), sqlc.arg(tsa_profile)
);

-- name: ListSubmissionsWithSeal :many
-- The Tender's records, newest sent first. Corrected records are hidden unless include_corrected is true.
SELECT s.*, EXISTS (SELECT 1 FROM submission_record c WHERE c.corrects_submission_id = s.id) AS corrected
FROM submission_record s
WHERE s.tenant_id = sqlc.arg(tenant_id) AND s.tender_id = sqlc.arg(tender_id)
  AND (sqlc.narg(kind)::submission_kind IS NULL OR s.kind = sqlc.narg(kind)::submission_kind)
  AND (sqlc.narg(package_id)::uuid IS NULL OR s.package_id = sqlc.narg(package_id)::uuid)
  AND (sqlc.arg(include_corrected)::boolean OR NOT EXISTS (SELECT 1 FROM submission_record c WHERE c.corrects_submission_id = s.id))
  AND (sqlc.narg(cursor_sent_at)::timestamptz IS NULL
       OR (s.sent_at, s.id) < (sqlc.narg(cursor_sent_at)::timestamptz, sqlc.narg(cursor_id)::uuid))
ORDER BY s.sent_at DESC, s.id DESC
LIMIT sqlc.arg(page_size);

-- name: ListSealedArtifactsOfTender :many
-- The named artifacts that are sealed artifacts of a Deliverable of the Tender.
SELECT a.id, a.deliverable_id, a.sealed_hash, a.sealed_at
FROM artifact a
JOIN deliverable d ON d.tenant_id = a.tenant_id AND d.id = a.deliverable_id
WHERE a.tenant_id = sqlc.arg(tenant_id) AND d.tender_id = sqlc.arg(tender_id) AND a.state = 'sealed'
  AND a.id = ANY(sqlc.arg(ids)::text[]::uuid[]);

-- name: ListCurrentOfferRecords :many
-- The main-offer and revised-offer records of the Tender that no record corrects, oldest sent first.
SELECT s.id, s.kind::text AS kind
FROM submission_record s
WHERE s.tenant_id = sqlc.arg(tenant_id) AND s.tender_id = sqlc.arg(tender_id) AND s.kind IN ('main_offer', 'revised_offer')
  AND NOT EXISTS (SELECT 1 FROM submission_record c WHERE c.tenant_id = s.tenant_id AND c.corrects_submission_id = s.id)
ORDER BY s.sent_at, s.id;

-- name: GetLatestRevisedOfferMakeSealedAt :one
-- When the Tender's latest sealed revised-offer decision with outcome make was sealed, of those sealed before the time
-- given; no row when there is none.
SELECT sealed_at
FROM decision_record
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND kind = 'revised_offer'
  AND outcome = 'make' AND state = 'sealed' AND (sqlc.narg(before)::timestamptz IS NULL OR sealed_at < sqlc.narg(before)::timestamptz)
ORDER BY sealed_at DESC
LIMIT 1;

-- name: ListLiveDocumentVersionsOfTender :many
-- The named document versions of the Tender that are not deleted.
SELECT id, document_role, content_hash FROM document_version
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND deleted_at IS NULL
  AND id = ANY(sqlc.arg(ids)::text[]::uuid[]);

-- name: GetReturnablesHardStop :one
-- The tenant setting that refuses a main or revised offer while a required returnable is outstanding.
SELECT returnables_hard_stop FROM tenant_settings WHERE tenant_id = sqlc.arg(tenant_id);
