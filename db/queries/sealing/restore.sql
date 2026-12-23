-- Rows a restore to a point in time lost, found again from the sealed objects (LLD §20.6).

-- name: ArtifactRowExists :one
SELECT EXISTS (SELECT 1 FROM artifact WHERE artifact.tenant_id = sqlc.arg(tenant_id) AND artifact.id = sqlc.arg(id)) AS present;

-- name: SubmissionRowExists :one
SELECT EXISTS (SELECT 1 FROM submission_record WHERE submission_record.tenant_id = sqlc.arg(tenant_id) AND submission_record.id = sqlc.arg(id)) AS present;

-- name: SubmissionReferencesMissing :one
-- What a Submission record names that the database no longer holds: its Tender, the document versions of its proof and of
-- the document it is about, the record it corrects and its submission package.
SELECT
  NOT EXISTS (SELECT 1 FROM tender WHERE tender.tenant_id = sqlc.arg(tenant_id) AND tender.id = sqlc.arg(tender_id)) AS tender_missing,
  COALESCE((sqlc.narg(proof_document_version_id)::uuid IS NOT NULL AND NOT EXISTS (
    SELECT 1 FROM document_version WHERE document_version.tenant_id = sqlc.arg(tenant_id) AND document_version.id = sqlc.narg(proof_document_version_id)::uuid)), false)::boolean AS proof_missing,
  COALESCE((sqlc.narg(about_document_version_id)::uuid IS NOT NULL AND NOT EXISTS (
    SELECT 1 FROM document_version WHERE document_version.tenant_id = sqlc.arg(tenant_id) AND document_version.id = sqlc.narg(about_document_version_id)::uuid)), false)::boolean AS about_missing,
  COALESCE((sqlc.narg(corrects_submission_id)::uuid IS NOT NULL AND NOT EXISTS (
    SELECT 1 FROM submission_record WHERE submission_record.tenant_id = sqlc.arg(tenant_id) AND submission_record.id = sqlc.narg(corrects_submission_id)::uuid)), false)::boolean AS corrects_missing,
  COALESCE((sqlc.narg(submission_package_id)::uuid IS NOT NULL AND NOT EXISTS (
    SELECT 1 FROM submission_package WHERE submission_package.tenant_id = sqlc.arg(tenant_id) AND submission_package.id = sqlc.narg(submission_package_id)::uuid)), false)::boolean AS package_missing;
