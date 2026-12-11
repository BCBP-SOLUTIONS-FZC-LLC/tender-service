-- Tenant settings queries added for the phase 1 routes (LLD section 4.6.8).

-- name: ReadTenantSettings :one
SELECT * FROM tenant_settings WHERE tenant_id = sqlc.arg(tenant_id);

-- name: LockTenantSettings :one
-- Locks the tenant's row so a change compares the values it replaces with the stored ones.
SELECT * FROM tenant_settings WHERE tenant_id = sqlc.arg(tenant_id) FOR UPDATE;

-- name: InsertTwoPersonRuleWaiver :exec
-- A switch-off opens a waiver holding the encrypted reason, the caller and the time (§7.6.14 step 5).
INSERT INTO two_person_rule_waiver (id, tenant_id, switched_off_at, switched_off_by, protected)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(switched_off_at), sqlc.arg(switched_off_by), sqlc.arg(protected));

-- name: CloseTwoPersonRuleWaiver :execrows
-- A switch-on closes the tenant's open waiver.
UPDATE two_person_rule_waiver SET switched_on_at = sqlc.arg(switched_on_at)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND switched_on_at IS NULL;

-- name: GetTwoPersonRuleWaiver :one
SELECT id, protected FROM two_person_rule_waiver WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);
