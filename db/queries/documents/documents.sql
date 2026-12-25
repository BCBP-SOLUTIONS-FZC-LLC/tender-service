-- Queries of the documents module (LLD section 4).
-- Row-level security supplies the tenant; every tenant-scoped query still filters by tenant_id.

-- name: InsertDocumentVersion :one
-- The id is the upload id minted with the upload URL. A repeated confirm inserts nothing.
INSERT INTO document_version (id, tenant_id, tender_id, handover_id, tenant_level, document_id, version_no, archive_version_id,
                              package_id, partner_id, vendor_id, object_key, object_version_id, content_hash, size_bytes, media_type,
                              received_at, ingest_stage, document_role, role_source, role_confidence, name, folder_path, duplicate_of_id,
                              wrapped_data_key, data_key_version, encrypted_at, archive_expansion, announced_at, scan_state, scan_completed_at,
                              scan_object_version_id, source, mail_link_no, uploaded_by_subject_id)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.narg(tender_id), sqlc.narg(handover_id), false, sqlc.arg(document_id),
        sqlc.arg(version_no), sqlc.narg(archive_version_id), sqlc.narg(package_id), sqlc.narg(partner_id), sqlc.narg(vendor_id),
        sqlc.arg(object_key), sqlc.arg(object_version_id), sqlc.arg(content_hash), sqlc.arg(size_bytes), sqlc.arg(media_type),
        sqlc.arg(received_at), sqlc.narg(ingest_stage), sqlc.arg(document_role), sqlc.arg(role_source), sqlc.arg(role_confidence),
        sqlc.arg(name), sqlc.narg(folder_path), sqlc.narg(duplicate_of_id), sqlc.narg(wrapped_data_key),
        sqlc.narg(data_key_version), sqlc.narg(encrypted_at), sqlc.narg(archive_expansion)::archive_expansion_state,
        sqlc.narg(announced_at), sqlc.arg(scan_state)::document_scan_state,
        CASE WHEN sqlc.arg(scan_state)::document_scan_state <> 'pending' THEN COALESCE(sqlc.narg(scan_completed_at)::timestamptz, now()) END,
        sqlc.narg(scan_object_version_id), sqlc.arg(source)::document_source, sqlc.narg(mail_link_no),
        sqlc.narg(uploaded_by_subject_id))
ON CONFLICT (id) DO NOTHING
RETURNING *;

-- name: InsertTenantDocumentVersion :one
-- A tenant-level version, uploaded for a library item or a vendor's prequalification (LLD §7.2.21 step 3). The id is
-- the upload id. A duplicate carries its original's object and key, as a Tender's duplicate does.
INSERT INTO document_version (id, tenant_id, tenant_level, tenant_purpose, document_id, version_no, object_key, object_version_id,
                              content_hash, size_bytes, media_type, received_at, document_role, role_source, role_confidence, name,
                              duplicate_of_id, wrapped_data_key, data_key_version, encrypted_at, announced_at, scan_state, scan_completed_at,
                              scan_object_version_id)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), true, sqlc.arg(tenant_purpose), sqlc.arg(document_id), 1, sqlc.arg(object_key),
        sqlc.narg(object_version_id), sqlc.arg(content_hash), sqlc.arg(size_bytes), sqlc.arg(media_type), sqlc.arg(received_at),
        sqlc.arg(document_role), sqlc.arg(role_source), sqlc.arg(role_confidence), sqlc.arg(name), sqlc.narg(duplicate_of_id),
        sqlc.narg(wrapped_data_key), sqlc.narg(data_key_version), sqlc.narg(encrypted_at), sqlc.narg(announced_at),
        sqlc.arg(scan_state)::document_scan_state,
        CASE WHEN sqlc.arg(scan_state)::document_scan_state <> 'pending' THEN COALESCE(sqlc.narg(scan_completed_at)::timestamptz, now()) END,
        sqlc.narg(scan_object_version_id))
ON CONFLICT (id) DO NOTHING
RETURNING *;

-- name: FindLiveTenantOriginalByHash :one
-- Duplicate arrival test among the tenant-level versions of one tenant (document_tenant_hash_uq).
SELECT * FROM document_version
WHERE tenant_id = sqlc.arg(tenant_id) AND tenant_level AND content_hash = sqlc.arg(content_hash)
  AND deleted_at IS NULL AND duplicate_of_id IS NULL AND scan_state IN ('pending', 'clean')
  AND quarantine_reason IS DISTINCT FROM 'staging_hash_mismatch';

-- name: GetTenantDocumentVersion :one
-- The mesh-only read of the Company Records Service (LLD §7.2.21 step 8). Only a tenant-level version that is not purged.
SELECT id, tenant_purpose, name, media_type, size_bytes, content_hash, ingest_state, (deleted_at IS NOT NULL)::boolean AS deleted, received_at,
       scan_state
FROM document_version
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND tenant_level AND purged_at IS NULL;

-- name: GetDocumentVersion :one
SELECT * FROM document_version WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: GetDocumentVersionForUpdate :one
SELECT * FROM document_version WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) FOR UPDATE;

-- name: NextVersionNumber :one
-- Version number of a replacement. The Tender row is locked first, so two replacements of one Document serialize.
SELECT COALESCE(max(version_no), 0) + 1 AS next_version_no, count(*) AS existing
FROM document_version
WHERE tenant_id = sqlc.arg(tenant_id) AND document_id = sqlc.arg(document_id) AND tender_id = sqlc.arg(tender_id);

-- name: FindLiveOriginalByHash :one
-- Duplicate arrival test within one Tender. A version quarantined for a staging hash mismatch holds no bytes of that
-- hash and is no original. The row is locked, so a duplicate copies the scan state a verdict that commits at the same
-- moment left (§7.2.22 step 12).
SELECT * FROM document_version
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND content_hash = sqlc.arg(content_hash)
  AND deleted_at IS NULL AND duplicate_of_id IS NULL AND scan_state IN ('pending', 'clean')
  AND quarantine_reason IS DISTINCT FROM 'staging_hash_mismatch'
FOR UPDATE;

-- name: ListDocuments :many
-- Document list: the latest live version of each Document. Sorted by receipt time, newest first.
SELECT v.*
FROM document_version v
WHERE v.tenant_id = sqlc.arg(tenant_id) AND v.tender_id = sqlc.arg(tender_id) AND v.deleted_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM document_version n
                  WHERE n.document_id = v.document_id AND n.version_no > v.version_no AND n.deleted_at IS NULL)
  AND (sqlc.narg(ingest_state)::ingest_state IS NULL OR v.ingest_state = sqlc.narg(ingest_state))
  AND (sqlc.narg(document_role)::text IS NULL OR v.document_role = sqlc.narg(document_role))
  AND (sqlc.narg(addendum_pending)::boolean IS NOT TRUE OR (v.addendum_reasons IS NOT NULL AND v.addendum_material IS NULL))
  AND (sqlc.narg(after_received_at)::timestamptz IS NULL
       OR (v.received_at, v.id) < (sqlc.narg(after_received_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY v.received_at DESC, v.id DESC
LIMIT sqlc.arg(page_limit);

-- name: SearchDocumentsByName :many
-- Search by file name inside one Tender, over live versions that are not purged. Sorted by lower-cased name.
-- A Tender holds about 30 documents and rarely more than a few hundred, so the filter runs over the Tender's own index.
SELECT v.*
FROM document_version v
WHERE v.tenant_id = sqlc.arg(tenant_id) AND v.tender_id = sqlc.arg(tender_id) AND v.deleted_at IS NULL
  AND (lower(v.name) LIKE '%' || lower(sqlc.arg(name_contains)::text) || '%' ESCAPE '\'
       OR lower(v.folder_path) LIKE '%' || lower(sqlc.arg(name_contains)::text) || '%' ESCAPE '\')
  AND (sqlc.narg(after_name)::text IS NULL OR (lower(v.name), v.id) > (lower(sqlc.narg(after_name)::text), sqlc.narg(after_id)::uuid))
ORDER BY lower(v.name), v.id
LIMIT sqlc.arg(page_limit);

-- name: ListDocumentVersions :many
-- All versions of one Document, newest version first, deleted ones included.
SELECT * FROM document_version
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND document_id = sqlc.arg(document_id)
  AND (sqlc.narg(after_version_no)::int IS NULL OR version_no < sqlc.narg(after_version_no))
ORDER BY version_no DESC
LIMIT sqlc.arg(page_limit);

-- name: ListDeletedVersions :many
-- Restore screen. Deleted versions that are not purged, soonest purge first.
SELECT * FROM document_version
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND deleted_at IS NOT NULL AND purged_at IS NULL
  AND (sqlc.narg(after_purge_due_at)::timestamptz IS NULL
       OR (purge_due_at, id) > (sqlc.narg(after_purge_due_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY purge_due_at, id
LIMIT sqlc.arg(page_limit);

-- name: ListQuarantinedVersions :many
SELECT * FROM document_version
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND ingest_state = 'quarantined' AND deleted_at IS NULL
  AND (sqlc.narg(after_received_at)::timestamptz IS NULL
       OR (received_at, id) < (sqlc.narg(after_received_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY received_at DESC, id DESC
LIMIT sqlc.arg(page_limit);

-- name: SoftDeleteVersion :one
UPDATE document_version SET deleted_at = now(), deleted_reason = sqlc.arg(reason), purge_due_at = sqlc.arg(purge_due_at)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND deleted_at IS NULL
RETURNING *;

-- name: RestoreVersion :one
-- The document trigger refuses the restore after purge_due_at, for the reasons moved, foreign_purge and handover_rejected,
-- and sets duplicate_of_id when a live original of the same bytes exists. announce records that the restore announces
-- a version the encryption job finished while it was deleted.
UPDATE document_version SET deleted_at = NULL, deleted_reason = NULL, purge_due_at = NULL,
                            duplicate_of_id = COALESCE(duplicate_of_id, sqlc.narg(duplicate_of_id)),
                            announced_at = CASE WHEN sqlc.arg(announce)::boolean THEN now() ELSE announced_at END
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND deleted_at IS NOT NULL AND purged_at IS NULL
  AND purge_due_at > now() AND deleted_reason = 'person'
RETURNING *;

-- name: SoftDeleteHandoverVersions :many
-- Handover rejected or expired. The deleted reason is handover_rejected or handover_expired.
UPDATE document_version SET deleted_at = now(), deleted_reason = sqlc.arg(reason), purge_due_at = sqlc.arg(purge_due_at)
WHERE tenant_id = sqlc.arg(tenant_id) AND handover_id = sqlc.arg(handover_id) AND deleted_at IS NULL
RETURNING id;

-- name: FileHandoverVersion :one
-- Attach or record as new files one held version at a time, so that the first of equal files is the original of the
-- others. A version the scan blocked is nobody's duplicate. An encrypted version is announced by the filing, and the
-- duplicate of an expanded archive is not expanded again (LLD §7.1.17 step 4).
UPDATE document_version v SET tender_id = sqlc.arg(tender_id),
  duplicate_of_id = CASE WHEN v.scan_state IN ('pending', 'clean') AND v.quarantine_reason IS DISTINCT FROM 'staging_hash_mismatch' THEN
    (SELECT o.id FROM document_version o
     WHERE o.tenant_id = v.tenant_id AND o.tender_id = sqlc.arg(tender_id)::uuid AND o.content_hash = v.content_hash
       AND o.deleted_at IS NULL AND o.duplicate_of_id IS NULL AND o.scan_state IN ('pending', 'clean')
       AND o.quarantine_reason IS DISTINCT FROM 'staging_hash_mismatch' AND o.id <> v.id
     LIMIT 1) END,
  archive_expansion = CASE WHEN v.archive_expansion = 'pending' AND EXISTS (
    SELECT 1 FROM document_version o
    WHERE o.tenant_id = v.tenant_id AND o.tender_id = sqlc.arg(tender_id)::uuid AND o.content_hash = v.content_hash
      AND o.deleted_at IS NULL AND o.duplicate_of_id IS NULL AND o.archive_expansion IS NOT NULL AND o.id <> v.id)
    THEN 'done'::archive_expansion_state ELSE v.archive_expansion END,
  announced_at = CASE WHEN v.encrypted_at IS NOT NULL AND v.archive_expansion IS NULL THEN now() ELSE v.announced_at END
WHERE v.tenant_id = sqlc.arg(tenant_id) AND v.id = sqlc.arg(id) AND v.tender_id IS NULL AND v.deleted_at IS NULL
RETURNING *;

-- name: ListHandoverVersions :many
SELECT * FROM document_version
WHERE tenant_id = sqlc.arg(tenant_id) AND handover_id = sqlc.arg(handover_id)
ORDER BY received_at, id;

-- name: CountLinkUploads :one
-- The files a person uploaded against the handover's links. The files an archive expansion records do not count (§7.2.23 step 6).
SELECT count(*) FROM document_version
WHERE tenant_id = sqlc.arg(tenant_id) AND handover_id = sqlc.arg(handover_id) AND uploaded_by_subject_id IS NOT NULL
  AND archive_version_id IS NULL;

-- name: MarkVersionPurgedImmediate :one
-- Tenant Admin purge of a version that belongs to no Tender. The deleted state and the purge happen in one transaction.
UPDATE document_version SET purged_at = now(), name = NULL, folder_path = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND tender_id IS NULL AND deleted_at IS NOT NULL AND purged_at IS NULL
RETURNING *;

-- name: ListVersionsDueForPurge :many
-- Purge job. Retention purge role. Deleted, not purged, not cited, purge time reached.
SELECT * FROM document_version
WHERE purge_due_at <= now() AND purged_at IS NULL AND NOT cited AND deleted_at IS NOT NULL AND scan_state <> 'pending'
ORDER BY purge_due_at
LIMIT sqlc.arg(batch_limit)
FOR UPDATE SKIP LOCKED;

-- name: DeleteUnnamedTenantVersions :many
-- Purge job, retention purge role. A tenant-level version that no company record names once the tenant's
-- deleted_document_retention_days have passed since it was received is deleted for an immediate purge.
UPDATE document_version v
SET deleted_at = now(), deleted_reason = 'unnamed', purge_due_at = now()
FROM (SELECT d.tenant_id, d.id FROM document_version d
      LEFT JOIN tenant_settings s ON s.tenant_id = d.tenant_id
      WHERE d.tenant_level AND NOT d.cited AND d.deleted_at IS NULL AND d.purged_at IS NULL
        AND d.received_at < now() - make_interval(days => COALESCE(s.deleted_document_retention_days, 30))
      ORDER BY d.received_at
      LIMIT sqlc.arg(batch_limit)
      FOR UPDATE OF d SKIP LOCKED) due
WHERE v.tenant_id = due.tenant_id AND v.id = due.id
RETURNING v.*;

-- name: PurgeVersion :one
UPDATE document_version SET purged_at = now(), name = NULL, folder_path = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND purged_at IS NULL AND deleted_at IS NOT NULL AND NOT cited
  AND purge_due_at <= now()
RETURNING *;

-- name: CountObjectSharers :one
-- The stored object is deleted only when no other unpurged row shares it.
SELECT count(*) AS sharers FROM document_version
WHERE tenant_id = sqlc.arg(tenant_id) AND object_key = sqlc.arg(object_key) AND id <> sqlc.arg(id) AND purged_at IS NULL;

-- name: SetRoleByPerson :one
-- Correction of a document role. The role number grows in the same statement. A stale role number matches no row.
UPDATE document_version SET document_role = sqlc.arg(document_role), role_source = 'person', role_confidence = 1,
                            role_version = role_version + 1
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND role_version = sqlc.arg(expected_role_version)
  AND deleted_at IS NULL
RETURNING *;

-- name: SetRoleByProposal :one
-- Reconciliation of an ingestion proposal. A role set by a person is never replaced. The ingestion state moves
-- through SetIngestState, which the move table checks.
UPDATE document_version SET document_role = sqlc.arg(document_role), role_source = 'proposal',
                            role_confidence = sqlc.arg(role_confidence), role_version = role_version + 1
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND role_source <> 'person'
RETURNING *;

-- name: SetIngestState :one
-- An ingestion event. The move trigger checks the move. The failure count only grows.
UPDATE document_version SET ingest_state = sqlc.arg(to_state), ingest_stage = COALESCE(sqlc.narg(ingest_stage), ingest_stage),
                            ingest_failure_count = GREATEST(ingest_failure_count, COALESCE(sqlc.narg(failure_count)::int, 0)),
                            quarantine_reason = sqlc.narg(quarantine_reason)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND ingest_state = sqlc.arg(from_state)
RETURNING *;

-- name: RetryQuarantinedVersion :one
-- Clears the reason, keeps the failure count.
UPDATE document_version SET ingest_state = 'received', quarantine_reason = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND ingest_state = 'quarantined' AND deleted_at IS NULL
RETURNING *;

-- name: FlagAddendum :one
-- Flags a version as a possibly material addendum. Refused once a decision exists.
UPDATE document_version SET addendum_reasons = (
  SELECT array_agg(DISTINCT r ORDER BY r) FROM unnest(COALESCE(addendum_reasons, '{}'::text[]) || sqlc.arg(reasons)::text[]) r
)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND addendum_decided_at IS NULL AND deleted_at IS NULL
RETURNING *;

-- name: DecideAddendum :one
UPDATE document_version SET addendum_material = sqlc.arg(material), addendum_decided_at = now(),
                            addendum_decided_by_subject_id = sqlc.arg(subject_id), addendum_stage_id = sqlc.narg(stage_id)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND tender_id = sqlc.arg(tender_id)
  AND addendum_reasons IS NOT NULL AND addendum_decided_at IS NULL AND deleted_at IS NULL
RETURNING *;

-- name: ListAddendumAcks :many
-- The acknowledgement marks of the Tender's live client addendum versions, oldest received first (§2.8.1).
SELECT id, addendum_acknowledged_mark, addendum_acknowledged_by, addendum_acknowledged_at, record_version
FROM document_version
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND document_role = 'addendum'
  AND deleted_at IS NULL AND purged_at IS NULL AND package_id IS NULL AND vendor_id IS NULL AND partner_id IS NULL
  AND duplicate_of_id IS NULL
ORDER BY received_at, id;

-- name: GetAddendumAckForUpdate :one
SELECT id, addendum_acknowledged_mark, addendum_acknowledged_by, addendum_acknowledged_at, record_version
FROM document_version
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND id = sqlc.arg(id) AND document_role = 'addendum'
  AND deleted_at IS NULL AND purged_at IS NULL AND package_id IS NULL AND vendor_id IS NULL AND partner_id IS NULL
  AND duplicate_of_id IS NULL
FOR UPDATE;

-- name: SetAddendumAck :one
-- Sets or withdraws (a null mark) the acknowledgement of a version, with the person and the time of the change.
UPDATE document_version SET addendum_acknowledged_mark = sqlc.narg(mark), addendum_acknowledged_by = sqlc.arg(marked_by),
                            addendum_acknowledged_at = sqlc.arg(marked_at)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id)
RETURNING record_version;

-- name: AcknowledgeAddendum :one
-- A client letter that names a live client addendum version marks its acknowledgement supplied. A version already
-- supplied is left as it is.
UPDATE document_version SET addendum_acknowledged_mark = 'supplied', addendum_acknowledged_by = sqlc.arg(marked_by),
                            addendum_acknowledged_at = sqlc.arg(marked_at)
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND id = sqlc.arg(id) AND document_role = 'addendum'
  AND deleted_at IS NULL AND purged_at IS NULL AND package_id IS NULL AND vendor_id IS NULL AND partner_id IS NULL
  AND duplicate_of_id IS NULL AND addendum_acknowledged_mark IS DISTINCT FROM 'supplied'
RETURNING id;

-- name: LatestVersionSinceReceived :one
-- The latest live version that arrived since the Tender left Received (§7.1.7 step 6).
SELECT dv.id FROM document_version dv
WHERE dv.tenant_id = sqlc.arg(tenant_id) AND dv.tender_id = sqlc.arg(tender_id) AND dv.deleted_at IS NULL
  AND dv.received_at >= (
    SELECT min(e.occurred_at) FROM evidence_log e
    WHERE e.tenant_id = sqlc.arg(tenant_id) AND e.chain_key = sqlc.arg(tender_id) AND e.entry_type = 'TenderMoved'
      AND e.payload ->> 'from_state' = 'received')
ORDER BY dv.received_at DESC, dv.id DESC
LIMIT 1;

-- name: SetArchiveExpansion :exec
UPDATE document_version SET archive_expansion = sqlc.arg(state)::archive_expansion_state
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: FailArchive :one
-- A failed expansion pass counts the attempt and moves the claim to the next attempt time (§7.2.3 step 8).
UPDATE document_version SET archive_attempts = archive_attempts + 1, archive_claimed_until = sqlc.arg(next_attempt_at)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id)
RETURNING archive_attempts;

-- name: QuarantineArchive :exec
-- ingest_failure_count stays as it is: it counts the failures ingestion reported, and an archive never reaches ingestion.
UPDATE document_version SET ingest_state = 'quarantined', quarantine_reason = sqlc.arg(reason), archive_expansion = 'failed'
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND ingest_state = 'received';

-- name: ClaimArchiveExpansions :many
SELECT tenant_id::uuid AS tenant_id, document_version_id::uuid AS document_version_id
FROM claim_archive_expansions(sqlc.arg(batch)::int, make_interval(secs => sqlc.arg(lease_seconds)::int));

-- name: ExpandedEntryExists :one
SELECT EXISTS (SELECT 1 FROM document_version
               WHERE tenant_id = sqlc.arg(tenant_id) AND archive_version_id = sqlc.arg(archive_version_id)
                 AND folder_path IS NOT DISTINCT FROM sqlc.narg(folder_path)::text AND name = sqlc.arg(name)) AS present;

-- name: InsertKtiVersion :one
-- The version number is the next one of the Tender. The unique extraction_ref makes a repeated completion insert nothing.
INSERT INTO kti_version (id, tenant_id, tender_id, version_no, source_document_version_id, extraction_ref, profile_version, protected)
SELECT sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(tender_id),
       COALESCE((SELECT max(k.version_no) FROM kti_version k WHERE k.tenant_id = sqlc.arg(tenant_id) AND k.tender_id = sqlc.arg(tender_id)), 0) + 1,
       sqlc.narg(source_document_version_id), sqlc.arg(extraction_ref), sqlc.arg(profile_version), sqlc.arg(protected)
ON CONFLICT (tenant_id, extraction_ref) DO NOTHING
RETURNING *;

-- name: GetLatestKtiVersion :one
SELECT * FROM kti_version
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id)
ORDER BY version_no DESC LIMIT 1;

-- name: GetKtiVersionByNumber :one
SELECT * FROM kti_version WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND version_no = sqlc.arg(version_no);

-- name: ListKtiVersions :many
-- Version list without the encrypted object.
SELECT id, version_no, source_document_version_id, profile_version, created_at, record_version FROM kti_version
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id)
  AND (sqlc.narg(before_version_no)::int IS NULL OR version_no < sqlc.narg(before_version_no))
ORDER BY version_no DESC
LIMIT sqlc.arg(page_limit);

-- name: UpdateKtiProtected :one
-- A change to one field writes the whole object with the record version that was read.
UPDATE kti_version SET protected = sqlc.arg(protected)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND record_version = sqlc.arg(record_version)
RETURNING *;

-- ---------- Document encryption job (§7.2.19) ----------

-- name: ClaimDocumentEncryptions :many
-- Received documents and Deliverable files (§7.2.19 step 1, §7.3.7 step 12).
SELECT tenant_id::uuid AS tenant_id, target_kind::text AS target_kind, version_id::uuid AS version_id
FROM claim_document_encryptions(sqlc.arg(batch)::int, make_interval(secs => sqlc.arg(lease_seconds)::int));

-- name: StartEncryption :execrows
-- The upload columns are written only while the version is clean: a block keeps them for the sweep (§7.2.19 step 2).
UPDATE document_version SET encryption_upload_id = sqlc.arg(upload_id), encryption_next_part = 1,
                            encryption_wrapped_key_pending = sqlc.arg(wrapped_key),
                            encryption_staging_version = sqlc.arg(staging_version)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND wrapped_data_key IS NULL AND scan_state = 'clean';

-- name: ClearEncryptionUpload :exec
-- An upload that cannot be resumed is dropped, so the next attempt starts with a new data key (§7.2.19 step 4).
UPDATE document_version SET encryption_upload_id = NULL, encryption_next_part = NULL,
                            encryption_wrapped_key_pending = NULL, encryption_staging_version = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND encryption_upload_id = sqlc.arg(upload_id) AND scan_state = 'clean';

-- name: AdvanceEncryptionPart :execrows
UPDATE document_version SET encryption_next_part = sqlc.arg(next_part)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND encryption_upload_id = sqlc.arg(upload_id) AND scan_state = 'clean';

-- name: CompleteEncryption :one
-- announced_at marks the versions the job announces: those of a Tender and the library_item versions of the tenant that are live
-- and not archives (§7.2.19 step 6).
UPDATE document_version SET object_version_id = sqlc.arg(object_version_id), wrapped_data_key = encryption_wrapped_key_pending,
  data_key_version = sqlc.arg(data_key_version), encrypted_at = now(), encryption_upload_id = NULL, encryption_next_part = NULL,
  encryption_wrapped_key_pending = NULL, encryption_staging_version = NULL, encryption_attempts = 0,
  announced_at = CASE WHEN (tender_id IS NOT NULL OR tenant_purpose = 'library_item') AND archive_expansion IS NULL AND deleted_at IS NULL THEN now() END
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND encryption_upload_id = sqlc.arg(upload_id) AND scan_state = 'clean'
RETURNING *;

-- name: CopyEncryptionToDuplicates :many
-- Each row that shares the version's object key takes its object and key (§7.2.19 step 5).
UPDATE document_version d SET object_version_id = o.object_version_id, wrapped_data_key = o.wrapped_data_key,
  data_key_version = o.data_key_version, encrypted_at = o.encrypted_at,
  announced_at = CASE WHEN (d.tender_id IS NOT NULL OR d.tenant_purpose = 'library_item') AND d.archive_expansion IS NULL AND d.deleted_at IS NULL THEN now() END
FROM document_version o
WHERE o.tenant_id = sqlc.arg(tenant_id) AND o.id = sqlc.arg(id) AND d.tenant_id = o.tenant_id AND d.object_key = o.object_key
  AND d.id <> o.id AND d.wrapped_data_key IS NULL AND d.scan_state = 'clean'
RETURNING d.*;

-- name: FailEncryption :one
-- A version no longer clean counts no failed attempt (§7.2.19 step 5).
UPDATE document_version SET encryption_attempts = encryption_attempts + 1, encryption_next_attempt_at = sqlc.arg(next_attempt_at)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND scan_state = 'clean'
RETURNING encryption_attempts;

-- name: ResetEncryptionAttempts :exec
-- Replay of a document_encryption terminal failure (§7.2.19 step 9): the version is claimable at once.
UPDATE document_version SET encryption_attempts = 0, encryption_next_attempt_at = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND wrapped_data_key IS NULL;

-- name: QuarantineStagingMismatch :one
UPDATE document_version SET ingest_state = 'quarantined', quarantine_reason = 'staging_hash_mismatch',
  encryption_upload_id = NULL, encryption_next_part = NULL, encryption_wrapped_key_pending = NULL,
  encryption_staging_version = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND wrapped_data_key IS NULL AND scan_state = 'clean'
RETURNING *;

-- ---------- Malware scan (§7.2.22) ----------

-- name: ClaimDocumentScans :many
-- Received documents and Deliverable files (§7.2.22 step 2).
SELECT tenant_id::uuid AS tenant_id, target_kind::text AS target_kind, version_id::uuid AS version_id
FROM claim_document_scans(sqlc.arg(batch)::int, make_interval(secs => sqlc.arg(lease_seconds)::int));

-- name: ClaimSweptBytes :many
SELECT tenant_id::uuid AS tenant_id, target_kind::text AS target_kind, version_id::uuid AS version_id
FROM claim_swept_bytes(sqlc.arg(batch)::int);

-- name: DatabaseNow :one
-- The scan job's waits are compared with the times the database set.
SELECT clock_timestamp()::timestamptz AS now;

-- name: OpenScanRequest :one
UPDATE document_version SET scan_request_id = sqlc.arg(request_id), scan_requested_at = now(), scan_accepted_at = NULL,
                            scan_object_version_id = sqlc.arg(object_version_id)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND scan_state = 'pending' AND scan_requested_at IS NULL
RETURNING *;

-- name: InsertScanRequest :exec
INSERT INTO scan_request (tenant_id, request_id, target_kind, target_id, object_key, object_version_id, content_hash, attempt, requested_at)
VALUES (sqlc.arg(tenant_id), sqlc.arg(request_id), sqlc.arg(target_kind)::scan_target_kind, sqlc.arg(target_id), sqlc.arg(object_key),
        sqlc.arg(object_version_id), sqlc.arg(content_hash), sqlc.arg(attempt), now());

-- name: GetScanRequest :one
SELECT request_id, target_kind::text AS target_kind, target_id, object_key, object_version_id, content_hash FROM scan_request
WHERE tenant_id = sqlc.arg(tenant_id) AND request_id = sqlc.arg(request_id);

-- name: RecordScanRequestVerdict :exec
UPDATE scan_request SET verdict = sqlc.arg(verdict)::document_scan_state, reason = sqlc.narg(reason), completed_at = now()
WHERE tenant_id = sqlc.arg(tenant_id) AND request_id = sqlc.arg(request_id);

-- name: MarkScanAccepted :exec
UPDATE document_version SET scan_accepted_at = now()
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND scan_request_id = sqlc.arg(request_id);

-- name: ScheduleScan :exec
UPDATE document_version SET scan_next_attempt_at = now() + make_interval(secs => sqlc.arg(delay_seconds)::float8)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND scan_state = 'pending';

-- name: EndScanAttempt :one
-- The request id stays, so a late answer to the ended attempt still applies until a new one is opened (§7.2.22 step 6).
UPDATE document_version SET scan_requested_at = NULL, scan_accepted_at = NULL, scan_next_attempt_at = NULL,
                            scan_attempts = scan_attempts + sqlc.arg(counted)::int
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND scan_state = 'pending' AND scan_request_id = sqlc.arg(request_id)
RETURNING scan_attempts;

-- name: LockPendingSharers :many
-- A purged version shares too: it holds the object's scan until a verdict ends it (§7.2.22 step 7).
SELECT * FROM document_version
WHERE tenant_id = sqlc.arg(tenant_id) AND object_key = sqlc.arg(object_key) AND scan_state = 'pending'
ORDER BY id
FOR UPDATE;

-- name: MarkScanClean :exec
UPDATE document_version SET scan_state = 'clean', scan_completed_at = now(), scan_engine = sqlc.narg(engine)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND scan_state = 'pending';

-- name: BlockScannedVersion :one
-- Quarantines a version the scan blocked. The upload columns of an encryption under way stay, so the sweep can abort the
-- upload before it takes the bytes again (§7.2.22 steps 7 and 16).
UPDATE document_version SET scan_state = sqlc.arg(state)::document_scan_state,
                            scan_completed_at = COALESCE(scan_completed_at, now()), scan_threats = sqlc.narg(threats)::text[],
                            scan_engine = COALESCE(sqlc.narg(engine), scan_engine), ingest_state = 'quarantined',
                            quarantine_reason = sqlc.arg(reason), bytes_removed_at = NULL, sweep_next_attempt_at = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND scan_state <> 'infected'
RETURNING *;

-- name: ListUninfectedContent :many
-- Every file of the tenant with these bytes that is not yet infected, in the order its rows are locked: Tender id, rows
-- with no Tender last, then version id (§7.2.22 step 9). Deliverable files are read across modules.
SELECT 'document_version'::text AS target_kind, d.id, d.tender_id
FROM document_version d
WHERE d.tenant_id = sqlc.arg(tenant_id) AND d.content_hash = sqlc.arg(content_hash) AND d.purged_at IS NULL AND d.scan_state <> 'infected'
UNION ALL
SELECT 'content_version'::text, c.id, s.tender_id
FROM content_version c JOIN section s ON s.tenant_id = c.tenant_id AND s.id = c.section_id
WHERE c.tenant_id = sqlc.arg(tenant_id) AND c.content_hash = sqlc.arg(content_hash) AND c.scan_state IS NOT NULL AND c.scan_state <> 'infected'
ORDER BY 3 NULLS LAST, 2;

-- name: ClearScannedContent :exec
UPDATE content_version SET scan_cleared_at = now(), scan_engine = sqlc.narg(engine)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND scan_state = 'pending' AND scan_cleared_at IS NULL;

-- name: BlockScannedContent :exec
UPDATE content_version SET scan_state = sqlc.arg(state)::document_scan_state, scan_completed_at = COALESCE(scan_completed_at, now()),
                           scan_threats = sqlc.narg(threats)::text[], scan_engine = COALESCE(sqlc.narg(engine), scan_engine),
                           scan_reason = sqlc.arg(reason), bytes_removed_at = NULL, sweep_next_attempt_at = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND scan_state <> 'infected';

-- name: GetContentFile :one
-- A Deliverable file as the scan and encryption jobs see it (§7.3.7 step 11).
SELECT sqlc.embed(c), s.tender_id
FROM content_version c JOIN section s ON s.tenant_id = c.tenant_id AND s.id = c.section_id
WHERE c.tenant_id = sqlc.arg(tenant_id) AND c.id = sqlc.arg(id) AND c.scan_state IS NOT NULL;

-- name: LockContentFile :one
SELECT sqlc.embed(c), s.tender_id
FROM content_version c JOIN section s ON s.tenant_id = c.tenant_id AND s.id = c.section_id
WHERE c.tenant_id = sqlc.arg(tenant_id) AND c.id = sqlc.arg(id) AND c.scan_state IS NOT NULL
FOR UPDATE OF c;

-- name: LockPendingContentSharers :many
-- The versions of one upload share its staged object, so a verdict applies to them together (§7.3.7 step 11).
SELECT sqlc.embed(c), s.tender_id
FROM content_version c JOIN section s ON s.tenant_id = c.tenant_id AND s.id = c.section_id
WHERE c.tenant_id = sqlc.arg(tenant_id) AND c.object_key = sqlc.arg(object_key) AND c.scan_state = 'pending'
ORDER BY c.id
FOR UPDATE OF c;

-- name: OpenContentScanRequest :one
UPDATE content_version SET scan_request_id = sqlc.arg(request_id), scan_requested_at = now(), scan_accepted_at = NULL,
                           scan_object_version_id = sqlc.arg(object_version_id)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND scan_state = 'pending' AND scan_cleared_at IS NULL
  AND scan_requested_at IS NULL
RETURNING *;

-- name: MarkContentScanAccepted :exec
UPDATE content_version SET scan_accepted_at = now()
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND scan_request_id = sqlc.arg(request_id);

-- name: ScheduleContentScan :exec
UPDATE content_version SET scan_next_attempt_at = now() + make_interval(secs => sqlc.arg(delay_seconds)::float8)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND scan_state = 'pending';

-- name: EndContentScanAttempt :one
UPDATE content_version SET scan_requested_at = NULL, scan_accepted_at = NULL, scan_next_attempt_at = NULL,
                           scan_attempts = scan_attempts + sqlc.arg(counted)::int
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND scan_state = 'pending' AND scan_request_id = sqlc.arg(request_id)
RETURNING scan_attempts;

-- name: StartContentEncryption :execrows
UPDATE content_version SET encryption_upload_id = sqlc.arg(upload_id), encryption_next_part = 1,
                           encryption_wrapped_key_pending = sqlc.arg(wrapped_key),
                           encryption_staging_version = sqlc.arg(staging_version)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND wrapped_data_key IS NULL AND scan_state = 'pending'
  AND scan_cleared_at IS NOT NULL;

-- name: ClearContentEncryptionUpload :exec
UPDATE content_version SET encryption_upload_id = NULL, encryption_next_part = NULL,
                           encryption_wrapped_key_pending = NULL, encryption_staging_version = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND encryption_upload_id = sqlc.arg(upload_id) AND scan_state = 'pending';

-- name: AdvanceContentEncryptionPart :execrows
UPDATE content_version SET encryption_next_part = sqlc.arg(next_part)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND encryption_upload_id = sqlc.arg(upload_id) AND scan_state = 'pending';

-- name: CompleteContentEncryption :many
-- Every cleared version that shares the object becomes clean under the key bound to the claimed row (§7.3.7 step 12).
UPDATE content_version v SET object_version_id = sqlc.arg(object_version_id), wrapped_data_key = o.encryption_wrapped_key_pending,
  data_key_version = sqlc.arg(data_key_version), encrypted_at = now(), bound_version_id = o.id, scan_state = 'clean',
  scan_completed_at = now(), encryption_upload_id = NULL, encryption_next_part = NULL, encryption_wrapped_key_pending = NULL,
  encryption_staging_version = NULL, encryption_attempts = 0
FROM content_version o
WHERE o.tenant_id = sqlc.arg(tenant_id) AND o.id = sqlc.arg(id) AND o.encryption_upload_id = sqlc.arg(upload_id)
  AND o.scan_state = 'pending' AND v.tenant_id = o.tenant_id AND v.object_key = o.object_key AND v.scan_state = 'pending'
  AND v.scan_cleared_at IS NOT NULL
RETURNING v.id;

-- name: FailContentEncryption :one
UPDATE content_version SET encryption_attempts = encryption_attempts + 1, encryption_next_attempt_at = sqlc.arg(next_attempt_at)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND scan_state = 'pending' AND scan_cleared_at IS NOT NULL
RETURNING encryption_attempts;

-- name: ResetContentEncryptionAttempts :exec
UPDATE content_version SET encryption_attempts = 0, encryption_next_attempt_at = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND wrapped_data_key IS NULL;

-- name: GetSweptContent :one
SELECT object_key, scan_state::text AS scan_state, scan_reason, encryption_upload_id FROM content_version
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND scan_state IS NOT NULL;

-- name: MarkBytesRemoved :exec
-- The sweep aborted the upload a block left, so its columns go with the bytes (§7.2.22 step 16).
UPDATE document_version SET bytes_removed_at = now(), encryption_upload_id = NULL, encryption_next_part = NULL,
                            encryption_wrapped_key_pending = NULL, encryption_staging_version = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND scan_state = sqlc.arg(state)::document_scan_state;

-- name: MarkContentBytesRemoved :exec
UPDATE content_version SET bytes_removed_at = now(), encryption_upload_id = NULL, encryption_next_part = NULL,
                           encryption_wrapped_key_pending = NULL, encryption_staging_version = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND scan_state = sqlc.arg(state)::document_scan_state;

-- ---------- Post-restore reconciliation of scan states (§20.6) ----------

-- name: PendingDocumentScans :many
SELECT * FROM document_version
WHERE tenant_id = sqlc.arg(tenant_id) AND id > sqlc.arg(after_id) AND scan_state = 'pending' AND purged_at IS NULL
ORDER BY id LIMIT sqlc.arg(batch)::int;

-- name: ReaskDocumentScan :exec
-- The scan job opens a new request for a pending version with none open.
UPDATE document_version SET scan_request_id = NULL, scan_requested_at = NULL, scan_accepted_at = NULL,
                            scan_object_version_id = NULL, scan_next_attempt_at = NULL, scan_attempts = 0
WHERE tenant_id = sqlc.arg(tenant_id) AND object_key = sqlc.arg(object_key) AND scan_state = 'pending' AND purged_at IS NULL;

-- name: RestoreDocumentEncryption :many
-- The versions sharing the object become clean under its key, and are announced as the encryption job announces them.
UPDATE document_version SET scan_state = 'clean', scan_completed_at = now(), object_version_id = sqlc.arg(object_version_id),
  wrapped_data_key = sqlc.arg(wrapped_data_key), data_key_version = sqlc.arg(data_key_version), encrypted_at = now(),
  announced_at = CASE WHEN (tender_id IS NOT NULL OR tenant_purpose = 'library_item') AND archive_expansion IS NULL AND deleted_at IS NULL THEN now() END
WHERE tenant_id = sqlc.arg(tenant_id) AND object_key = sqlc.arg(object_key) AND scan_state = 'pending'
  AND wrapped_data_key IS NULL AND purged_at IS NULL
RETURNING *;

-- name: PendingContentScans :many
SELECT sqlc.embed(c), s.tender_id
FROM content_version c JOIN section s ON s.tenant_id = c.tenant_id AND s.id = c.section_id
WHERE c.tenant_id = sqlc.arg(tenant_id) AND c.id > sqlc.arg(after_id) AND c.scan_state = 'pending'
ORDER BY c.id LIMIT sqlc.arg(batch)::int;

-- name: ReaskContentScan :exec
UPDATE content_version SET scan_request_id = NULL, scan_requested_at = NULL, scan_accepted_at = NULL,
                           scan_object_version_id = NULL, scan_next_attempt_at = NULL, scan_attempts = 0, scan_cleared_at = NULL,
                           encryption_upload_id = NULL, encryption_next_part = NULL, encryption_wrapped_key_pending = NULL,
                           encryption_staging_version = NULL, encryption_attempts = 0, encryption_next_attempt_at = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND object_key = sqlc.arg(object_key) AND scan_state = 'pending';

-- name: RestoreContentEncryption :many
UPDATE content_version SET scan_state = 'clean', scan_completed_at = now(), scan_cleared_at = COALESCE(scan_cleared_at, now()),
  object_version_id = sqlc.arg(object_version_id), wrapped_data_key = sqlc.arg(wrapped_data_key),
  data_key_version = sqlc.arg(data_key_version), encrypted_at = now(), bound_version_id = sqlc.arg(bound_version_id),
  encryption_upload_id = NULL, encryption_next_part = NULL, encryption_wrapped_key_pending = NULL,
  encryption_staging_version = NULL, encryption_attempts = 0
WHERE tenant_id = sqlc.arg(tenant_id) AND object_key = sqlc.arg(object_key) AND scan_state = 'pending'
RETURNING id;

-- name: ListBlockedSealedCopies :many
-- Read across modules: the sealed native files whose file the scan blocked. The object lock keeps their bytes (§20.6).
SELECT DISTINCT a.sealed_object_key::text AS sealed_object_key FROM artifact a
JOIN content_version c ON c.tenant_id = a.tenant_id AND jsonb_exists(a.source_versions, c.id::text)
WHERE a.tenant_id = sqlc.arg(tenant_id) AND a.sealed_object_key IS NOT NULL AND c.scan_state IN ('infected', 'unscannable', 'failed')
ORDER BY 1;

-- name: FindUploader :one
-- The person who recorded or moved the version, from its evidence entry: the version row holds no uploader. A job
-- records an unpacked file, so its uploader is the person who recorded the archive. A move names the version it created
-- as its target, in the chain of the target Tender.
SELECT e.actor_subject_id FROM document_version v
JOIN evidence_log e ON e.tenant_id = v.tenant_id AND e.chain_key = sqlc.arg(chain_key)
  AND e.entry_type IN ('DocumentVersionReceived', 'DuplicateArrivalRecorded', 'DocumentVersionMoved') AND e.actor_kind = 'person'
  AND e.payload ->> (CASE e.entry_type WHEN 'DocumentVersionMoved' THEN 'target_document_version_id' ELSE 'document_version_id' END)
      IN (v.id::text, v.archive_version_id::text)
WHERE v.tenant_id = sqlc.arg(tenant_id) AND v.id = sqlc.arg(version_id)
ORDER BY e.seq LIMIT 1;

-- name: OldestPendingScanAge :one
-- Seconds the oldest received file has waited for its verdict, 0 when none waits, for the gauge of §13.4. It scans every
-- tenant, under the system role.
SELECT COALESCE(EXTRACT(EPOCH FROM now() - MIN(w.created_at)), 0)::float8 AS age_seconds
FROM (SELECT d.created_at FROM document_version d WHERE d.scan_state = 'pending'
      UNION ALL
      SELECT c.created_at FROM content_version c WHERE c.scan_state = 'pending') w;

-- name: DeleteOrphanScanRequests :execrows
-- A request goes once no unpurged file of its tenant holds its hash (§7.2.22 step 17).
DELETE FROM scan_request WHERE (tenant_id, request_id) IN (
  SELECT r.tenant_id, r.request_id FROM scan_request r
  WHERE NOT EXISTS (SELECT 1 FROM document_version d WHERE d.tenant_id = r.tenant_id AND d.content_hash = r.content_hash AND d.purged_at IS NULL)
    AND NOT EXISTS (SELECT 1 FROM content_version c WHERE c.tenant_id = r.tenant_id AND c.content_hash = r.content_hash)
  LIMIT sqlc.arg(batch_limit));

-- ---------- Role correction and quarantine retry (§7.2.10, §7.2.11) ----------

-- name: RetryScan :many
-- Every version that shares the object of a version quarantined with engine_error waits for a new scan, a purged owner
-- included. One whose bytes have another live original becomes its duplicate (§7.2.11 step 8, §3.4).
UPDATE document_version v SET ingest_state = 'received', quarantine_reason = NULL, scan_state = 'pending', scan_attempts = 0,
  scan_completed_at = NULL, scan_requested_at = NULL, scan_accepted_at = NULL, scan_next_attempt_at = NULL,
  duplicate_of_id = COALESCE(v.duplicate_of_id, (SELECT o.id FROM document_version o
    WHERE o.tenant_id = v.tenant_id AND o.tender_id = v.tender_id AND o.content_hash = v.content_hash AND o.id <> v.id
      AND o.deleted_at IS NULL AND o.duplicate_of_id IS NULL AND o.scan_state IN ('pending', 'clean')
      AND o.quarantine_reason IS DISTINCT FROM 'staging_hash_mismatch'
    LIMIT 1))
WHERE v.tenant_id = sqlc.arg(tenant_id) AND v.scan_state = 'failed' AND v.ingest_state = 'quarantined'
  AND v.quarantine_reason = 'engine_error'
  AND v.object_key = (SELECT r.object_key FROM document_version r WHERE r.tenant_id = sqlc.arg(tenant_id) AND r.id = sqlc.arg(id)
    AND r.deleted_at IS NULL AND r.scan_state = 'failed' AND r.ingest_state = 'quarantined' AND r.quarantine_reason = 'engine_error')
RETURNING *;

-- name: TakeSharedScan :many
-- A retried version whose object was cleared since takes the scan state and key of that row, as a new duplicate does
-- (§7.2.22 step 12). Nothing would scan it again.
UPDATE document_version v SET scan_state = 'clean', scan_completed_at = d.scan_completed_at, scan_engine = d.scan_engine,
  scan_object_version_id = d.scan_object_version_id, object_version_id = d.object_version_id, wrapped_data_key = d.wrapped_data_key,
  data_key_version = d.data_key_version, encrypted_at = d.encrypted_at,
  announced_at = CASE WHEN d.wrapped_data_key IS NOT NULL AND (v.tender_id IS NOT NULL OR v.tenant_purpose = 'library_item')
    AND v.archive_expansion IS NULL AND v.deleted_at IS NULL THEN now() ELSE v.announced_at END
FROM (SELECT c.* FROM document_version c WHERE c.tenant_id = sqlc.arg(tenant_id) AND c.object_key = sqlc.arg(object_key)
  AND c.scan_state = 'clean' AND c.quarantine_reason IS DISTINCT FROM 'staging_hash_mismatch'
  ORDER BY (c.wrapped_data_key IS NULL), c.id LIMIT 1) d
WHERE v.tenant_id = sqlc.arg(tenant_id) AND v.object_key = sqlc.arg(object_key) AND v.scan_state = 'pending'
RETURNING v.*;

-- name: SetArchiveRetry :one
-- A quarantined archive returns to Received and its expansion is pending again, with no attempt counted and
-- no claim held (§7.2.11 step 7).
UPDATE document_version SET ingest_state = 'received', quarantine_reason = NULL, archive_expansion = 'pending',
                            archive_attempts = 0, archive_claimed_until = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND ingest_state = 'quarantined' AND deleted_at IS NULL
RETURNING *;

-- ---------- Deletion, restore, move and immediate purge (§7.2.5 to §7.2.8) ----------

-- name: GetDeletedDocumentRetentionDays :one
-- Read across modules (LLD section 1.3): the tenant setting that sets the purge time of a deleted version.
SELECT deleted_document_retention_days FROM tenant_settings WHERE tenant_id = sqlc.arg(tenant_id);

-- name: SoftDeleteVersionAtOnce :one
-- Immediate purge: the purge time equals the deletion time.
UPDATE document_version SET deleted_at = now(), deleted_reason = sqlc.arg(reason), purge_due_at = now()
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND deleted_at IS NULL
RETURNING *;

-- name: EraseVersionNow :one
-- An erasure request deletes the version with the reason erasure unless a deletion is already recorded, and brings its
-- purge time to now so the purge follows in the same transaction (LLD section 19.4 step 6). A cited version matches no row.
UPDATE document_version SET deleted_at = COALESCE(deleted_at, now()), deleted_reason = COALESCE(deleted_reason, 'erasure'),
                            purge_due_at = LEAST(COALESCE(purge_due_at, now()), now())
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND purged_at IS NULL AND NOT cited
RETURNING *;

-- ---------- Key Tender Information extraction (§7.2.18) ----------

-- name: ListIndexedVersionIds :many
-- The live indexed versions of a Tender, latest first, sent with an extraction call.
SELECT id FROM document_version
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND ingest_state = 'indexed' AND deleted_at IS NULL
ORDER BY received_at DESC, id DESC;

-- ---------- Ingestion events (§7.2.12) ----------

-- name: IngestMoveAllowed :one
-- Read before a move, so that a move with no row is acknowledged instead of failing the inbox transaction.
SELECT EXISTS (SELECT 1 FROM state_transition WHERE machine = 'document_ingest'
               AND from_state = sqlc.arg(from_state)::text AND to_state = sqlc.arg(to_state)::text) AS allowed;

-- name: RaiseRoleReindexed :exec
-- The role number ingestion last indexed. It never goes back.
UPDATE document_version SET role_reindexed_version = GREATEST(role_reindexed_version, sqlc.arg(role_version)::int)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: ListCitationStates :many
-- What the clean-files rule reads of the named versions, before anything is sealed (§7.2.22 step 18).
SELECT scan_state::text AS scan_state, quarantine_reason FROM document_version
WHERE tenant_id = sqlc.arg(tenant_id) AND id = ANY(sqlc.arg(ids)::text[]::uuid[]);

-- name: LockCitationStates :many
-- The same read in the citing transaction. Every named row is locked, in id order, so no verdict lands before the
-- record commits.
SELECT scan_state::text AS scan_state, quarantine_reason FROM document_version
WHERE tenant_id = sqlc.arg(tenant_id) AND id = ANY(sqlc.arg(ids)::text[]::uuid[])
ORDER BY id FOR UPDATE;

-- name: MarkDocumentVersionsCited :exec
-- Sets cited on the named versions of the Tender, and on tenant-level versions, in the transaction of the citing record
-- (a sealed decision or artifact). A cited version is never purged. A version of another Tender is left alone.
UPDATE document_version SET cited = true
WHERE tenant_id = sqlc.arg(tenant_id) AND id = ANY(sqlc.arg(ids)::text[]::uuid[]) AND NOT cited
  AND (tender_id = sqlc.arg(tender_id) OR (tender_id IS NULL AND tenant_level));
