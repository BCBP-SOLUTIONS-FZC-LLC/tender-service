-- Integrity jobs (LLD §3.9, §15.2): chain verification, tenant checkpoints and partition maintenance.

-- name: ClaimChangedChains :many
-- chain_verification, across tenants through the claim function.
SELECT tenant_id::uuid AS tenant_id, chain_key::uuid AS chain_key
FROM claim_changed_chains(sqlc.arg(since)::timestamptz, sqlc.narg(after_tenant)::uuid, sqlc.narg(after_chain)::uuid, sqlc.arg(batch)::int);

-- name: ClaimAllChains :many
-- chain_verification_full, across tenants through the claim function.
SELECT tenant_id::uuid AS tenant_id, chain_key::uuid AS chain_key
FROM claim_all_chains(sqlc.narg(after_tenant)::uuid, sqlc.narg(after_chain)::uuid, sqlc.arg(batch)::int);

-- name: ClaimCheckpointTenants :many
-- tenant_checkpoint, across tenants through the claim function.
SELECT tenant_id::uuid AS tenant_id
FROM claim_checkpoint_tenants(sqlc.narg(after_tenant)::uuid, sqlc.arg(batch)::int);

-- name: ListChainHeads :many
-- Every chain head of the tenant in chain_key order, the input of the checkpoint's heads hash.
SELECT chain_key, last_seq, last_hash FROM chain_head
WHERE tenant_id = sqlc.arg(tenant_id)
ORDER BY chain_key;

-- name: InsertChainVerification :exec
INSERT INTO integrity_check (id, tenant_id, kind, chain_key, started_at, finished_at, result, first_bad_seq)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), 'chain_verification', sqlc.arg(chain_key), sqlc.arg(started_at),
        sqlc.arg(finished_at), sqlc.arg(result), sqlc.narg(first_bad_seq));

-- name: InsertTenantCheckpoint :exec
-- Written after the anchor's token is returned and verified (§3.9).
INSERT INTO integrity_check (id, tenant_id, kind, started_at, finished_at, heads_hash, chain_count, anchor_ref, anchor_token)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), 'tenant_checkpoint', sqlc.arg(started_at), sqlc.arg(finished_at),
        sqlc.arg(heads_hash), sqlc.arg(chain_count), sqlc.arg(anchor_ref), sqlc.arg(anchor_token));

-- name: CreateEvidencePartitions :one
-- partition_maintenance: the security-definer function creates only absent partitions.
SELECT create_evidence_partitions(sqlc.arg(months)::int)::int;

-- name: CountDefaultPartitionRows :one
SELECT evidence_default_partition_rows()::bigint;
