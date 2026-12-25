-- Idempotency keys (LLD §3.9, §10.3). Row-level security supplies the tenant; every query still
-- filters by tenant_id.

-- name: InsertIdempotencyKey :one
-- A concurrent duplicate waits on the primary key, then inserts nothing and reads the committed row.
INSERT INTO idempotency_key (tenant_id, idempotency_key, fingerprint, lease_until, expires_at)
VALUES (
  sqlc.arg(tenant_id), sqlc.arg(idempotency_key), sqlc.arg(fingerprint), sqlc.narg(lease_until),
  sqlc.arg(expires_at)
)
ON CONFLICT (tenant_id, idempotency_key) DO NOTHING
RETURNING idempotency_key;

-- name: DeleteExpiredIdempotencyKey :execrows
-- A key past its expiry that the prune has not yet removed counts as absent (§10.3 rule 12).
DELETE FROM idempotency_key
WHERE tenant_id = sqlc.arg(tenant_id) AND idempotency_key = sqlc.arg(idempotency_key)
  AND expires_at < now() AND NOT (result_type IS NOT DISTINCT FROM 'connector_submission' AND response_status IS NULL);

-- name: GetIdempotencyKeyForUpdate :one
SELECT fingerprint, response_status, lease_until, result_type, result_id, result_artifact_id, result_user_id, result_count, record_version, pending_protected
FROM idempotency_key
WHERE tenant_id = sqlc.arg(tenant_id) AND idempotency_key = sqlc.arg(idempotency_key)
FOR UPDATE;

-- name: GetIdempotencyKey :one
-- A keyed request reads its key before its checks, so a completed key replays whatever state the checks would see.
SELECT fingerprint, response_status, lease_until, result_type, result_id, result_artifact_id, result_user_id, result_count, record_version, pending_protected
FROM idempotency_key
WHERE tenant_id = sqlc.arg(tenant_id) AND idempotency_key = sqlc.arg(idempotency_key)
  AND (expires_at >= now() OR (result_type IS NOT DISTINCT FROM 'connector_submission' AND response_status IS NULL));

-- name: TakeOverIdempotencyKey :exec
-- A duplicate that arrives after the lease passed takes the request over (§10.3 rule 7).
UPDATE idempotency_key SET lease_until = sqlc.arg(lease_until)
WHERE tenant_id = sqlc.arg(tenant_id) AND idempotency_key = sqlc.arg(idempotency_key)
  AND response_status IS NULL;

-- name: CompleteIdempotencyKey :execrows
-- The effect transaction stores the result, so a replay re-reads it (§10.3 rules 4, 5, 8 and 9).
UPDATE idempotency_key
SET response_status = sqlc.arg(response_status), result_type = sqlc.narg(result_type),
    result_id = sqlc.narg(result_id), result_artifact_id = sqlc.narg(result_artifact_id),
    result_user_id = sqlc.narg(result_user_id), result_count = sqlc.narg(result_count), lease_until = NULL, pending_protected = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND idempotency_key = sqlc.arg(idempotency_key)
  AND response_status IS NULL;

-- name: SetIdempotencyKeyPending :exec
-- A call-then-commit request names the row it acts on at its claim, so a reconciler can find the request when it dies
-- after its peer call (§7.4.13 step 4).
UPDATE idempotency_key SET result_type = sqlc.arg(result_type), result_id = sqlc.arg(result_id)
WHERE tenant_id = sqlc.arg(tenant_id) AND idempotency_key = sqlc.arg(idempotency_key) AND response_status IS NULL;

-- name: PendingIdempotencyKeyExists :one
-- Whether a request that named the row at its claim has no response yet (§7.4.10 step 7).
SELECT EXISTS (
  SELECT 1 FROM idempotency_key
  WHERE tenant_id = sqlc.arg(tenant_id) AND result_type = sqlc.arg(result_type)::text AND result_id = sqlc.arg(result_id)::uuid
    AND response_status IS NULL AND expires_at >= now()
);

-- name: SetIdempotencyKeyPendingRequest :exec
-- The request a repair needs, encrypted by the caller before the claim transaction (§8.6).
UPDATE idempotency_key SET pending_protected = sqlc.arg(pending_protected)
WHERE tenant_id = sqlc.arg(tenant_id) AND idempotency_key = sqlc.arg(idempotency_key) AND response_status IS NULL;

-- name: ReleaseIdempotencyKey :exec
-- A refused call-then-commit effect gives its key back, so a retry runs from the start (§7.4.2 step 18, §7.4.4 step 6).
DELETE FROM idempotency_key
WHERE tenant_id = sqlc.arg(tenant_id) AND idempotency_key = sqlc.arg(idempotency_key) AND response_status IS NULL;

-- name: ClaimStaleApprovalAttempts :many
-- The approval reconciler's claim (§4.4.6): call-then-commit rows whose lease passed with no response, across tenants.
SELECT tenant_id::uuid AS tenant_id, idempotency_key::text AS idempotency_key, result_type::text AS result_type, result_id::uuid AS result_id
FROM claim_stale_approval_attempts(sqlc.arg(batch)::int, make_interval(secs => sqlc.arg(lease_seconds)::int));

-- name: DeleteExpiredIdempotencyKeys :execrows
-- Pruning job (§15.2), retention purge role across tenants. A connector submission with no response stays
-- until its terminal-failure record exists.
DELETE FROM idempotency_key k
WHERE (k.tenant_id, k.idempotency_key) IN (
  SELECT tenant_id, idempotency_key FROM idempotency_key
  WHERE expires_at < now() AND NOT (result_type IS NOT DISTINCT FROM 'connector_submission' AND response_status IS NULL)
  LIMIT sqlc.arg(batch_limit));

-- name: ClaimConnectorSubmissions :many
-- The decision step job's claim of connector Submission records not yet sealed (§7.4.17 step 7), across tenants. Each
-- claim counts one attempt.
SELECT tenant_id::uuid AS tenant_id, idempotency_key::text AS idempotency_key, attempts::int AS attempts
FROM claim_connector_submissions(sqlc.arg(batch)::int, make_interval(secs => sqlc.arg(lease_seconds)::int));
