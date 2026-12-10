-- Tenant settings queries added for the phase 1 routes (LLD section 4.6.8).

-- name: ReadTenantSettings :one
SELECT * FROM tenant_settings WHERE tenant_id = sqlc.arg(tenant_id);

-- name: LockTenantSettings :one
-- Locks the tenant's row so a change compares the values it replaces with the stored ones.
SELECT * FROM tenant_settings WHERE tenant_id = sqlc.arg(tenant_id) FOR UPDATE;
