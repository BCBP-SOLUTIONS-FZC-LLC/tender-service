-- Queries of the documents module (LLD section 4).
-- Row-level security supplies the tenant; every tenant-scoped query still filters by tenant_id.

-- name: InsertDocumentVersion :one
-- The id is the upload id minted with the upload URL. A repeated confirm inserts nothing.
INSERT INTO document_version (id, tenant_id, tender_id, handover_id, tenant_level, document_id, version_no, archive_version_id,
                              package_id, partner_id, vendor_id, object_key, object_version_id, content_hash, size_bytes, media_type,
                              received_at, ingest_stage, document_role, role_source, role_confidence, name, folder_path, duplicate_of_id,
                              wrapped_data_key, data_key_version, encrypted_at, archive_expansion, announced_at, scan_state, scan_completed_at)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.narg(tender_id), sqlc.narg(handover_id), false, sqlc.arg(document_id),
        sqlc.arg(version_no), sqlc.narg(archive_version_id), sqlc.narg(package_id), sqlc.narg(partner_id), sqlc.narg(vendor_id),
        sqlc.arg(object_key), sqlc.arg(object_version_id), sqlc.arg(content_hash), sqlc.arg(size_bytes), sqlc.arg(media_type),
        sqlc.arg(received_at), sqlc.narg(ingest_stage), sqlc.arg(document_role), sqlc.arg(role_source), sqlc.arg(role_confidence),
        sqlc.arg(name), sqlc.narg(folder_path), sqlc.narg(duplicate_of_id), sqlc.narg(wrapped_data_key),
        sqlc.narg(data_key_version), sqlc.narg(encrypted_at), sqlc.narg(archive_expansion)::archive_expansion_state,
        sqlc.narg(announced_at), sqlc.arg(scan_state)::document_scan_state,
        CASE WHEN sqlc.arg(scan_state)::document_scan_state <> 'pending' THEN now() END)
ON CONFLICT (id) DO NOTHING
RETURNING *;

-- name: InsertTenantDocumentVersion :one
-- A tenant-level version, uploaded for a library item or a vendor's prequalification (LLD §7.2.21 step 3). The id is
-- the upload id. A duplicate carries its original's object and key, as a Tender's duplicate does.
INSERT INTO document_version (id, tenant_id, tenant_level, tenant_purpose, document_id, version_no, object_key, object_version_id,
                              content_hash, size_bytes, media_type, received_at, document_role, role_source, role_confidence, name,
                              duplicate_of_id, wrapped_data_key, data_key_version, encrypted_at, announced_at, scan_state, scan_completed_at)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), true, sqlc.arg(tenant_purpose), sqlc.arg(document_id), 1, sqlc.arg(object_key),
        sqlc.narg(object_version_id), sqlc.arg(content_hash), sqlc.arg(size_bytes), sqlc.arg(media_type), sqlc.arg(received_at),
        sqlc.arg(document_role), sqlc.arg(role_source), sqlc.arg(role_confidence), sqlc.arg(name), sqlc.narg(duplicate_of_id),
        sqlc.narg(wrapped_data_key), sqlc.narg(data_key_version), sqlc.narg(encrypted_at), sqlc.narg(announced_at),
        sqlc.arg(scan_state)::document_scan_state,
        CASE WHEN sqlc.arg(scan_state)::document_scan_state <> 'pending' THEN now() END)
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
SELECT id, tenant_purpose, name, media_type, size_bytes, content_hash, ingest_state, (deleted_at IS NOT NULL)::boolean AS deleted, received_at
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
-- hash and is no original.
SELECT * FROM document_version
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND content_hash = sqlc.arg(content_hash)
  AND deleted_at IS NULL AND duplicate_of_id IS NULL AND scan_state IN ('pending', 'clean')
  AND quarantine_reason IS DISTINCT FROM 'staging_hash_mismatch';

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
                            duplicate_of_id = COALESCE(sqlc.narg(duplicate_of_id), duplicate_of_id),
                            announced_at = CASE WHEN sqlc.arg(announce)::boolean THEN now() ELSE announced_at END
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND deleted_at IS NOT NULL AND purged_at IS NULL
  AND purge_due_at > now() AND deleted_reason = 'person'
RETURNING *;

-- name: SoftDeleteHandoverVersions :many
-- Handover rejected or expired. The deleted reason is handover_rejected or handover_expired.
UPDATE document_version SET deleted_at = now(), deleted_reason = sqlc.arg(reason), purge_due_at = sqlc.arg(purge_due_at)
WHERE tenant_id = sqlc.arg(tenant_id) AND handover_id = sqlc.arg(handover_id) AND deleted_at IS NULL
RETURNING id;

-- name: FileHandoverVersions :many
-- Attach or record as new. Sets the Tender once on every version of the handover. A version whose bytes equal a live
-- original of the target Tender becomes a duplicate of it in the same statement.
UPDATE document_version v SET tender_id = sqlc.arg(tender_id),
  duplicate_of_id = (SELECT o.id FROM document_version o
                     WHERE o.tenant_id = v.tenant_id AND o.tender_id = sqlc.arg(tender_id) AND o.content_hash = v.content_hash
                       AND o.deleted_at IS NULL AND o.duplicate_of_id IS NULL AND o.scan_state IN ('pending', 'clean')
                       AND o.quarantine_reason IS DISTINCT FROM 'staging_hash_mismatch'
                       AND o.id <> v.id
                     LIMIT 1)
WHERE v.tenant_id = sqlc.arg(tenant_id) AND v.handover_id = sqlc.arg(handover_id) AND v.tender_id IS NULL
  AND v.deleted_at IS NULL
RETURNING v.id, v.document_id, v.version_no, v.duplicate_of_id;

-- name: ListHandoverVersions :many
SELECT id, document_id, version_no, name, media_type, size_bytes, document_role, role_source, role_confidence, deleted_at, purged_at
FROM document_version
WHERE tenant_id = sqlc.arg(tenant_id) AND handover_id = sqlc.arg(handover_id)
ORDER BY received_at, id;

-- name: MarkVersionPurgedImmediate :one
-- Tenant Admin purge of a version that belongs to no Tender. The deleted state and the purge happen in one transaction.
UPDATE document_version SET purged_at = now(), name = NULL, folder_path = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND tender_id IS NULL AND deleted_at IS NOT NULL AND purged_at IS NULL
RETURNING *;

-- name: ListVersionsDueForPurge :many
-- Purge job. Retention purge role. Deleted, not purged, not cited, purge time reached.
SELECT * FROM document_version
WHERE purge_due_at <= now() AND purged_at IS NULL AND NOT cited AND deleted_at IS NOT NULL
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
-- The claim also returns Deliverable files. None is cleared before the scan job of LLD §7.2.22 exists, and their
-- encryption is the step of §7.3.7 step 12.
SELECT tenant_id::uuid AS tenant_id, version_id::uuid AS document_version_id
FROM claim_document_encryptions(sqlc.arg(batch)::int, make_interval(secs => sqlc.arg(lease_seconds)::int))
WHERE target_kind = 'document_version';

-- name: StartEncryption :exec
UPDATE document_version SET encryption_upload_id = sqlc.arg(upload_id), encryption_next_part = 1,
                            encryption_wrapped_key_pending = sqlc.arg(wrapped_key),
                            encryption_staging_version = sqlc.arg(staging_version)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND wrapped_data_key IS NULL;

-- name: ClearEncryptionUpload :exec
-- An upload that cannot be resumed is dropped, so the next attempt starts with a new data key (§7.2.19 step 4).
UPDATE document_version SET encryption_upload_id = NULL, encryption_next_part = NULL,
                            encryption_wrapped_key_pending = NULL, encryption_staging_version = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND encryption_upload_id = sqlc.arg(upload_id);

-- name: AdvanceEncryptionPart :exec
UPDATE document_version SET encryption_next_part = sqlc.arg(next_part)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND encryption_upload_id = sqlc.arg(upload_id);

-- name: CompleteEncryption :one
-- announced_at marks the versions the job announces: those of a Tender and the library_item versions of the tenant that are live
-- and not archives (§7.2.19 step 6).
UPDATE document_version SET object_version_id = sqlc.arg(object_version_id), wrapped_data_key = encryption_wrapped_key_pending,
  data_key_version = sqlc.arg(data_key_version), encrypted_at = now(), encryption_upload_id = NULL, encryption_next_part = NULL,
  encryption_wrapped_key_pending = NULL, encryption_staging_version = NULL, encryption_attempts = 0,
  announced_at = CASE WHEN (tender_id IS NOT NULL OR tenant_purpose = 'library_item') AND archive_expansion IS NULL AND deleted_at IS NULL THEN now() END
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND encryption_upload_id = sqlc.arg(upload_id)
RETURNING *;

-- name: CopyEncryptionToDuplicates :many
-- Each row that shares the version's object key takes its object and key (§7.2.19 step 5).
UPDATE document_version d SET object_version_id = o.object_version_id, wrapped_data_key = o.wrapped_data_key,
  data_key_version = o.data_key_version, encrypted_at = o.encrypted_at,
  announced_at = CASE WHEN (d.tender_id IS NOT NULL OR d.tenant_purpose = 'library_item') AND d.archive_expansion IS NULL AND d.deleted_at IS NULL THEN now() END
FROM document_version o
WHERE o.tenant_id = sqlc.arg(tenant_id) AND o.id = sqlc.arg(id) AND d.tenant_id = o.tenant_id AND d.object_key = o.object_key
  AND d.id <> o.id AND d.wrapped_data_key IS NULL
RETURNING d.*;

-- name: FailEncryption :one
UPDATE document_version SET encryption_attempts = encryption_attempts + 1, encryption_next_attempt_at = sqlc.arg(next_attempt_at)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id)
RETURNING encryption_attempts;

-- name: ResetEncryptionAttempts :exec
-- Replay of a document_encryption terminal failure (§7.2.19 step 9): the version is claimable at once.
UPDATE document_version SET encryption_attempts = 0, encryption_next_attempt_at = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND wrapped_data_key IS NULL;

-- name: QuarantineStagingMismatch :one
UPDATE document_version SET ingest_state = 'quarantined', quarantine_reason = 'staging_hash_mismatch',
  encryption_upload_id = NULL, encryption_next_part = NULL, encryption_wrapped_key_pending = NULL,
  encryption_staging_version = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND wrapped_data_key IS NULL
RETURNING *;

-- ---------- Role correction and quarantine retry (§7.2.10, §7.2.11) ----------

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

-- name: MarkDocumentVersionsCited :exec
-- Sets cited on the named versions of the Tender, and on tenant-level versions, in the transaction of the citing record
-- (a sealed decision or artifact). A cited version is never purged. A version of another Tender is left alone.
UPDATE document_version SET cited = true
WHERE tenant_id = sqlc.arg(tenant_id) AND id = ANY(sqlc.arg(ids)::text[]::uuid[]) AND NOT cited
  AND (tender_id = sqlc.arg(tender_id) OR (tender_id IS NULL AND tenant_level));
