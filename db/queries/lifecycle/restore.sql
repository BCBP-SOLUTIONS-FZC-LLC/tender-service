-- name: ClaimRestoreTenants :many
-- Restore reconciliation (§20.6): every tenant that has a chain, after the keyset.
SELECT tenant_id::uuid AS tenant_id
FROM claim_restore_tenants(sqlc.narg(after_tenant)::uuid, sqlc.arg(batch)::int);

-- name: StagesAmong :many
-- Restore reconciliation: the Stages of the tenant among the given ids.
SELECT id FROM stage
WHERE tenant_id = sqlc.arg(tenant_id) AND id = ANY(sqlc.arg(stage_ids)::text[]::uuid[])
ORDER BY id;

-- name: OpenDeliverablesOfStages :many
-- Restore reconciliation: the Deliverables of the given Stages that are under way, with the nodes of their tiers.
SELECT id AS deliverable_id, stage_id, state::text AS state, prepare_node_key, review_node_key, approve_node_key
FROM deliverable
WHERE tenant_id = sqlc.arg(tenant_id) AND stage_id = ANY(sqlc.arg(stage_ids)::text[]::uuid[])
  AND state IN ('in_preparation', 'in_review', 'awaiting_approval')
ORDER BY stage_id, id;

-- name: LiveInstancesOfTenant :many
-- Restore reconciliation: every Stage whose engine instance has not ended.
SELECT id AS stage_id, workflow_instance_id::uuid AS instance_id
FROM stage
WHERE tenant_id = sqlc.arg(tenant_id) AND workflow_instance_id IS NOT NULL AND engine_ended_at IS NULL
ORDER BY id;

-- name: RestoreAppliedRecorded :one
-- Restore reconciliation: the tenant chain already holds RestoreApplied for this restore point.
SELECT EXISTS (
  SELECT 1 FROM evidence_log
  WHERE tenant_id = sqlc.arg(tenant_id) AND chain_key = sqlc.arg(tenant_id)
    AND entry_type = 'RestoreApplied' AND payload ->> 'restore_point' = sqlc.arg(restore_point)::text) AS recorded;

-- name: SupersededAnchorRefs :many
-- Restore reconciliation: the checkpoint anchors the tenant holds that were taken after the restore point.
SELECT anchor_ref::text AS anchor_ref
FROM integrity_check
WHERE tenant_id = sqlc.arg(tenant_id) AND kind = 'tenant_checkpoint' AND finished_at > sqlc.arg(since)::timestamptz
ORDER BY finished_at, id;

-- name: RequestCopyResyncAfterRestore :execrows
-- Restore reconciliation: the tenant's copy of the company records is read again at its current epoch (§20.6).
UPDATE company_copy_state
SET resync_requested_at = now(), resync_attempts = 0, resync_next_attempt_at = now()
WHERE tenant_id = sqlc.arg(tenant_id);
