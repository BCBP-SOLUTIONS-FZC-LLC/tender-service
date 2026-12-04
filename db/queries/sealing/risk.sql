-- The inputs of a Risk Profile computation (LLD §7.4.20).

-- name: GetTenderForRisk :one
-- The state and client of a Tender, read before the computation locks the row.
SELECT state, client_id FROM tender WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: GetContractPositions :one
-- The tenant's standard contract positions (§2.18.8). A tenant with no settings row has none.
SELECT contract_positions FROM tenant_settings WHERE tenant_id = sqlc.arg(tenant_id);
