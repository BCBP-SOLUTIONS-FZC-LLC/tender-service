-- Evidence log appends and reads (LLD §3.9, §10.5). Every module appends through these queries.
-- Row-level security supplies the tenant; every query still filters by tenant_id.

-- name: LockChainHead :one
-- The append locks the head and computes seq and hash from it (§10.5 rule 4).
SELECT last_seq, last_hash FROM chain_head
WHERE tenant_id = sqlc.arg(tenant_id) AND chain_key = sqlc.arg(chain_key)
FOR UPDATE;

-- name: InsertChainHead :exec
-- The transaction that inserts a Tender inserts its head (§10.5 rule 2).
INSERT INTO chain_head (tenant_id, chain_key, last_seq, last_hash)
VALUES (sqlc.arg(tenant_id), sqlc.arg(chain_key), 0, repeat('0', 64));

-- name: InsertEvidenceEntry :exec
-- The chain trigger refuses an entry that does not follow the head, and advances it.
INSERT INTO evidence_log (
  id, tenant_id, occurred_at, chain_key, seq, entry_type, actor_kind, actor_subject_id,
  actor_sub_at_time, trace_id, payload, caused_by_entry_id, prev_hash, hash
) VALUES (
  sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(occurred_at), sqlc.arg(chain_key), sqlc.arg(seq),
  sqlc.arg(entry_type), sqlc.arg(actor_kind), sqlc.arg(actor_subject_id),
  sqlc.narg(actor_sub_at_time), sqlc.narg(trace_id), sqlc.arg(payload),
  sqlc.narg(caused_by_entry_id), sqlc.arg(prev_hash), sqlc.arg(hash)
);

-- name: InsertEvidenceEntryText :exec
INSERT INTO evidence_entry_text (tenant_id, entry_id, chain_key, author_subject_id, text_sha256, protected)
VALUES (
  sqlc.arg(tenant_id), sqlc.arg(entry_id), sqlc.arg(chain_key), sqlc.arg(author_subject_id),
  sqlc.arg(text_sha256), sqlc.arg(protected)
);

-- name: ListChainEntries :many
-- A chain read in seq order, paged by keyset on seq. Verification recomputes every hash from it.
SELECT id, occurred_at, seq, entry_type, actor_kind, actor_subject_id, actor_sub_at_time, trace_id,
       payload, caused_by_entry_id, prev_hash, hash
FROM evidence_log
WHERE tenant_id = sqlc.arg(tenant_id) AND chain_key = sqlc.arg(chain_key) AND seq > sqlc.arg(after_seq)
ORDER BY seq
LIMIT sqlc.arg(page_size);

-- name: GetChainHead :one
SELECT last_seq, last_hash FROM chain_head
WHERE tenant_id = sqlc.arg(tenant_id) AND chain_key = sqlc.arg(chain_key);

-- name: DeleteOldIntegrityChecks :execrows
-- Pruning job (§15.2), retention purge role across tenants: chain verifications older than 13 months that found
-- no break. A tenant checkpoint stays for the life of the tenant (§19.1).
DELETE FROM integrity_check
WHERE id IN (
  SELECT id FROM integrity_check
  WHERE kind = 'chain_verification' AND finished_at < now() - interval '13 months' AND result IS DISTINCT FROM 'broken'
  LIMIT sqlc.arg(batch_limit));
