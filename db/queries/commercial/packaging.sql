-- Client Packaging reads the job and the package request need (LLD §7.4.25, §7.4.26).

-- name: ClaimSubmissionPackages :many
-- The packaging job's claim: packages in assembling whose next attempt is due. The lease is the run's deadline.
SELECT tenant_id::uuid AS tenant_id, submission_package_id::uuid AS package_id
FROM claim_submission_packages(sqlc.arg(batch)::int, make_interval(secs => sqlc.arg(lease_seconds)::int));

-- name: GetSubmissionPackageByID :one
SELECT * FROM submission_package WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: ListPackageArtifacts :many
-- The named artifacts that are sealed artifacts of a Deliverable of the Tender, with the Deliverable's key and title.
SELECT a.id, d.deliverable_key, d.title, a.sealed_object_key::text AS sealed_object_key, a.sealed_hash::text AS sealed_hash
FROM artifact a
JOIN deliverable d ON d.tenant_id = a.tenant_id AND d.id = a.deliverable_id
WHERE a.tenant_id = sqlc.arg(tenant_id) AND d.tender_id = sqlc.arg(tender_id) AND a.state = 'sealed'
  AND a.id = ANY(sqlc.arg(ids)::text[]::uuid[]);

-- name: ListPackageNativeVersions :many
-- The named content versions that are the current version of an approved native-file Deliverable of the Tender.
SELECT v.id, d.deliverable_key, d.title, v.object_key, v.content_hash, v.file_name::text AS file_name
FROM content_version v
JOIN section s ON s.tenant_id = v.tenant_id AND s.id = v.section_id
JOIN deliverable d ON d.tenant_id = s.tenant_id AND d.id = s.deliverable_id
WHERE v.tenant_id = sqlc.arg(tenant_id) AND d.tender_id = sqlc.arg(tender_id) AND d.native_file AND d.state = 'approved'
  AND s.current_content_version_id = v.id AND v.id = ANY(sqlc.arg(ids)::text[]::uuid[]);

-- name: GetTenderClientReference :one
SELECT COALESCE(client_reference, '')::text AS client_reference FROM tender WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);
