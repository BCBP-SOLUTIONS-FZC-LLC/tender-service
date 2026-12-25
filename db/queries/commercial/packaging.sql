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
SELECT v.id, d.deliverable_key, d.title, v.object_key, v.content_hash, v.file_name::text AS file_name,
       COALESCE(v.object_version_id, '')::text AS object_version_id, COALESCE(v.wrapped_data_key, '')::text AS wrapped_data_key,
       COALESCE(v.bound_version_id, v.id)::uuid AS bound_version_id, COALESCE(v.size_bytes, 0)::bigint AS size_bytes
FROM content_version v
JOIN section s ON s.tenant_id = v.tenant_id AND s.id = v.section_id
JOIN deliverable d ON d.tenant_id = s.tenant_id AND d.id = s.deliverable_id
WHERE v.tenant_id = sqlc.arg(tenant_id) AND d.tender_id = sqlc.arg(tender_id) AND d.native_file AND d.state = 'approved'
  AND s.current_content_version_id = v.id AND v.id = ANY(sqlc.arg(ids)::text[]::uuid[]);

-- name: ListUncleanPackageFiles :many
-- The scan states of the named file versions that are not clean, and of those the named artifacts were made from.
SELECT v.scan_state::text AS scan_state
FROM content_version v
WHERE v.tenant_id = sqlc.arg(tenant_id) AND v.scan_state IS NOT NULL AND v.scan_state <> 'clean'
  AND (v.id = ANY(sqlc.arg(native_ids)::text[]::uuid[])
    OR v.id IN (SELECT f.version_id::uuid FROM artifact a
                CROSS JOIN LATERAL jsonb_array_elements_text(a.source_versions) AS f(version_id)
                WHERE a.tenant_id = sqlc.arg(tenant_id) AND a.id = ANY(sqlc.arg(artifact_ids)::text[]::uuid[])));

-- name: GetTenderClientReference :one
SELECT COALESCE(client_reference, '')::text AS client_reference FROM tender WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);
