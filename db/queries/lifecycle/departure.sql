-- Tenant departure queries (LLD sections 3.9, 19.6). tenant_departure and key_destruction have no row-level security. The
-- membership consumer writes the departure row under the loop login on the inbox pool, the departure job under the
-- retention purge role, and the destruction reconciler reads both under the system role.

-- name: GetTenantDeparture :one
SELECT * FROM tenant_departure WHERE departing_tenant_id = sqlc.arg(tenant_id);

-- name: GetTenantDepartureByExport :one
SELECT * FROM tenant_departure WHERE export_id = sqlc.arg(export_id);

-- name: InsertTenantDeparture :exec
INSERT INTO tenant_departure (departing_tenant_id, state, last_state_changed_at, window_opened_at, destruction_started_at, purged_event_id)
VALUES (sqlc.arg(tenant_id), sqlc.arg(state), sqlc.narg(changed_at), sqlc.narg(window_opened_at), sqlc.narg(destruction_started_at),
  sqlc.narg(purged_event_id))
ON CONFLICT (departing_tenant_id) DO NOTHING;

-- name: MoveTenantDeparture :execrows
-- The move is guarded by the state it starts from, so a concurrent consumer or job moves nothing twice. A closed window that
-- reopens forgets the export it had and whom it wrote to, whether or not the job has cleared it yet (§19.6).
UPDATE tenant_departure
SET export_id = CASE WHEN state = 'closed' AND sqlc.arg(to_state)::tenant_departure_state = 'window_open' THEN NULL ELSE export_id END,
    export_ready_at = CASE WHEN state = 'closed' AND sqlc.arg(to_state)::tenant_departure_state = 'window_open' THEN NULL ELSE export_ready_at END,
    export_token_sha256 = CASE WHEN state = 'closed' AND sqlc.arg(to_state)::tenant_departure_state = 'window_open' THEN NULL ELSE export_token_sha256 END,
    export_link_protected = CASE WHEN state = 'closed' AND sqlc.arg(to_state)::tenant_departure_state = 'window_open' THEN NULL ELSE export_link_protected END,
    export_parts = CASE WHEN state = 'closed' AND sqlc.arg(to_state)::tenant_departure_state = 'window_open' THEN NULL ELSE export_parts END,
    export_manifest_sha256 = CASE WHEN state = 'closed' AND sqlc.arg(to_state)::tenant_departure_state = 'window_open' THEN NULL ELSE export_manifest_sha256 END,
    protected = CASE WHEN state = 'closed' AND sqlc.arg(to_state)::tenant_departure_state = 'window_open' THEN NULL ELSE protected END,
    state = sqlc.arg(to_state),
    last_state_changed_at = COALESCE(sqlc.narg(changed_at), last_state_changed_at),
    window_opened_at = COALESCE(sqlc.narg(window_opened_at), window_opened_at),
    destruction_started_at = COALESCE(sqlc.narg(destruction_started_at), destruction_started_at),
    purged_event_id = COALESCE(sqlc.narg(purged_event_id), purged_event_id)
WHERE departing_tenant_id = sqlc.arg(tenant_id) AND state = sqlc.arg(from_state);

-- name: NoteTenantStateChange :execrows
UPDATE tenant_departure SET last_state_changed_at = sqlc.arg(changed_at)
WHERE departing_tenant_id = sqlc.arg(tenant_id) AND (last_state_changed_at IS NULL OR last_state_changed_at < sqlc.arg(changed_at));

-- name: SetDepartureContact :execrows
UPDATE tenant_departure SET protected = sqlc.arg(protected)
WHERE departing_tenant_id = sqlc.arg(tenant_id) AND protected IS NULL;

-- name: StartDepartureExport :execrows
UPDATE tenant_departure SET export_id = sqlc.arg(export_id)
WHERE departing_tenant_id = sqlc.arg(tenant_id) AND state = 'window_open' AND export_id IS NULL;

-- name: MarkDepartureExportReady :execrows
UPDATE tenant_departure
SET state = 'export_ready', export_ready_at = sqlc.arg(ready_at), export_parts = sqlc.arg(parts), export_manifest_sha256 = sqlc.arg(manifest_sha256)
WHERE departing_tenant_id = sqlc.arg(tenant_id) AND state = 'window_open' AND export_id = sqlc.arg(export_id);

-- name: SetDepartureExportToken :execrows
UPDATE tenant_departure SET export_token_sha256 = sqlc.arg(token_sha256), export_link_protected = sqlc.narg(link_protected)
WHERE departing_tenant_id = sqlc.arg(tenant_id) AND state = 'export_ready' AND export_id = sqlc.arg(export_id);

-- name: ClearDepartureExport :execrows
UPDATE tenant_departure
SET export_id = NULL, export_ready_at = NULL, export_token_sha256 = NULL, export_link_protected = NULL, export_parts = NULL, export_manifest_sha256 = NULL
WHERE departing_tenant_id = sqlc.arg(tenant_id) AND state = 'closed';

-- name: ListDeparturesWithWork :many
-- A window with no export ready, a destruction under way, and a closed window whose export objects are still to delete.
-- Destructions come first, then each group by its last attempt with the never attempted first, so a tenant that fails on
-- every run falls behind the others instead of holding the batch.
SELECT * FROM tenant_departure
WHERE state IN ('window_open', 'destroying') OR (state = 'closed' AND export_id IS NOT NULL)
ORDER BY (state = 'destroying') DESC, last_attempt_at NULLS FIRST, departing_tenant_id
LIMIT sqlc.arg(batch)::int;

-- name: NoteDepartureAttempt :execrows
UPDATE tenant_departure SET last_attempt_at = sqlc.arg(attempted_at) WHERE departing_tenant_id = sqlc.arg(tenant_id);

-- name: LockTenantDeparture :one
-- The row locked for the rest of the transaction, so a concurrent move or run waits for it.
SELECT * FROM tenant_departure WHERE departing_tenant_id = sqlc.arg(tenant_id) FOR UPDATE;

-- name: SetDestructionStep :execrows
UPDATE tenant_departure SET destruction_step = sqlc.arg(step)
WHERE departing_tenant_id = sqlc.arg(tenant_id) AND state = 'destroying' AND destruction_step = sqlc.arg(step) - 1;

-- name: MarkDepartureDestroyed :execrows
UPDATE tenant_departure SET state = 'destroyed', destroyed_at = sqlc.arg(destroyed_at), destruction_step = 8
WHERE departing_tenant_id = sqlc.arg(tenant_id) AND state = 'destroying' AND destruction_step = 7;

-- name: OldestDepartureWork :many
-- The age of the oldest departure per step, for the stuck alert (LLD section 13.4).
SELECT CASE WHEN state = 'destroying' THEN 'destruction' WHEN state = 'closed' THEN 'cleanup' ELSE 'export' END::text AS step,
       COALESCE(EXTRACT(EPOCH FROM now() - MIN(updated_at)), 0)::float8 AS age_seconds
FROM tenant_departure
WHERE state IN ('window_open', 'destroying') OR (state = 'closed' AND export_id IS NOT NULL)
GROUP BY 1;

-- name: InsertKeyDestruction :execrows
INSERT INTO key_destruction (id, departed_tenant_id, key_purpose, key_name, reason, authorized_by_event_id, approved_at, recorded_at,
  audit_event_id)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(key_purpose), sqlc.arg(key_name), sqlc.arg(reason), sqlc.arg(authorized_by_event_id),
  sqlc.arg(approved_at), sqlc.arg(recorded_at), sqlc.arg(audit_event_id))
ON CONFLICT (departed_tenant_id, key_name) DO NOTHING;

-- name: SetKeyDestructionAuditEvent :execrows
UPDATE key_destruction SET audit_event_id = sqlc.arg(audit_event_id) WHERE id = sqlc.arg(id);

-- name: GetKeyDestruction :one
SELECT * FROM key_destruction WHERE departed_tenant_id = sqlc.arg(tenant_id) AND key_name = sqlc.arg(key_name);

-- name: ListTenantKeyDestructions :many
-- Both register rows of a departing tenant, the erasure key first (LLD §19.6 step 4).
SELECT * FROM key_destruction WHERE departed_tenant_id = sqlc.arg(tenant_id) ORDER BY key_purpose DESC;

-- name: RecordKeyAttempt :execrows
-- One destruction attempt on a row; a confirmed or already absent key sets destroyed_at once (LLD §19.6 step 4).
UPDATE key_destruction SET attempts = attempts + 1, last_attempt_at = sqlc.arg(attempted_at), last_result = sqlc.arg(result),
  last_error_class = sqlc.narg(error_class),
  destroyed_at = CASE WHEN sqlc.arg(result)::text IN ('confirmed', 'already_absent') THEN coalesce(destroyed_at, sqlc.arg(attempted_at))
    ELSE destroyed_at END,
  updated_at = now(), record_version = record_version + 1
WHERE id = sqlc.arg(id);

-- name: SetKeyDestroyedEvent :execrows
UPDATE key_destruction SET destroyed_event_id = sqlc.arg(destroyed_event_id), updated_at = now(), record_version = record_version + 1
WHERE id = sqlc.arg(id) AND destroyed_event_id IS NULL;

-- name: ListKeyDestructions :many
SELECT * FROM key_destruction
WHERE id > sqlc.arg(after_id)
ORDER BY id
LIMIT sqlc.arg(batch)::int;

-- name: EncryptionClosed :one
-- The write gate: from TenantMembershipsPurged the service makes no new encryption and no new data key for the tenant
-- (LLD §3.10).
SELECT EXISTS (
  SELECT 1 FROM tenant_departure WHERE departing_tenant_id = sqlc.arg(tenant_id) AND state IN ('destroying', 'destroyed')
) AS closed;

-- name: PageKeyDestructions :many
-- The destruction register read of the Company Records Service: rows approved or destroyed after changed_after, by id
-- after the cursor (LLD §5.2.1.12.8). It names only the columns the application role may read.
SELECT id, departed_tenant_id, key_purpose, approved_at, destroyed_at
FROM key_destruction
WHERE (approved_at > sqlc.arg(changed_after)::timestamptz OR destroyed_at > sqlc.arg(changed_after)::timestamptz)
  AND (sqlc.narg(cursor_id)::uuid IS NULL OR id > sqlc.narg(cursor_id)::uuid)
ORDER BY id
LIMIT sqlc.arg(page_size)::int;

-- name: ListDepartureTenderIDs :many
SELECT id FROM tender WHERE tenant_id = sqlc.arg(tenant_id) AND id > sqlc.arg(after_id) ORDER BY id LIMIT sqlc.arg(batch)::int;

-- name: LockTenderForDeparture :one
SELECT id FROM tender WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(tender_id) FOR UPDATE;

-- name: DeleteTenantLevelDocumentVersions :execrows
DELETE FROM document_version WHERE tenant_id = sqlc.arg(tenant_id);

-- name: DeleteTenantScanRequests :execrows
DELETE FROM scan_request WHERE tenant_id = sqlc.arg(tenant_id);

-- name: DeleteTenantTerminalFailures :execrows
DELETE FROM terminal_failure WHERE tenant_id = sqlc.arg(tenant_id);

-- name: DeleteTenantHandoverFileLinks :execrows
DELETE FROM handover_file_link WHERE tenant_id = sqlc.arg(tenant_id);

-- name: DeleteTenantHandovers :execrows
DELETE FROM handover WHERE tenant_id = sqlc.arg(tenant_id);

-- name: DeleteTenantPrivacyRequests :execrows
DELETE FROM privacy_request WHERE tenant_id = sqlc.arg(tenant_id);

-- name: DeleteTenantIdempotencyKeys :execrows
DELETE FROM idempotency_key WHERE tenant_id = sqlc.arg(tenant_id);

-- name: DeleteTenantDraftingPreferences :execrows
DELETE FROM drafting_preference WHERE tenant_id = sqlc.arg(tenant_id);

-- name: DeleteTenantWorkflowBindings :execrows
DELETE FROM stage_workflow_binding WHERE tenant_id = sqlc.arg(tenant_id);

-- name: DeleteTenantTenderOutcomes :execrows
-- The retention purge keeps the outcome records, so they leave with the tenant (§2.18.7, §19.6 destruction step 6).
DELETE FROM tender_outcome WHERE tenant_id = sqlc.arg(tenant_id);

-- name: DeleteTenantClientCopies :execrows
DELETE FROM client_copy WHERE tenant_id = sqlc.arg(tenant_id);

-- name: DeleteTenantVendorCopies :execrows
DELETE FROM vendor_copy WHERE tenant_id = sqlc.arg(tenant_id);

-- name: DeleteTenantLibraryItemCopies :execrows
DELETE FROM library_item_copy WHERE tenant_id = sqlc.arg(tenant_id);

-- name: DeleteTenantCopyState :execrows
DELETE FROM company_copy_state WHERE tenant_id = sqlc.arg(tenant_id);

-- name: DeleteTenantSettings :execrows
DELETE FROM tenant_settings WHERE tenant_id = sqlc.arg(tenant_id);

-- name: DeleteTenantWaivers :execrows
DELETE FROM two_person_rule_waiver WHERE tenant_id = sqlc.arg(tenant_id);

-- name: DeleteTenantEvidenceText :execrows
DELETE FROM evidence_entry_text WHERE tenant_id = sqlc.arg(tenant_id);

-- name: DeleteTenantEvidenceLog :execrows
DELETE FROM evidence_log WHERE tenant_id = sqlc.arg(tenant_id);

-- name: DeleteTenantIntegrityChecks :execrows
DELETE FROM integrity_check WHERE tenant_id = sqlc.arg(tenant_id);

-- name: DeleteTenantChainHeads :execrows
DELETE FROM chain_head WHERE tenant_id = sqlc.arg(tenant_id);
