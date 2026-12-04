-- Compliance item queries added for the phase 1 routes (LLD section 4.6.6).

-- name: GetComplianceItemForUpdate :one
-- Locks the item of a Tender so a withdrawal, a return and an update read the state they write over.
SELECT * FROM compliance_item WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND id = sqlc.arg(id) FOR UPDATE;

-- name: GetComplianceItemOfTender :one
SELECT * FROM compliance_item WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND id = sqlc.arg(id);

-- name: CheckComplianceReferences :one
-- Whether each id an item names belongs to the Tender. A null id is no reference and passes.
SELECT
  (sqlc.narg(package_id)::uuid IS NULL OR EXISTS (
     SELECT 1 FROM package p WHERE p.tenant_id = sqlc.arg(tenant_id) AND p.tender_id = sqlc.arg(tender_id) AND p.id = sqlc.narg(package_id)::uuid)) AS package_ok,
  (sqlc.narg(section_id)::uuid IS NULL OR EXISTS (
     SELECT 1 FROM section s WHERE s.tenant_id = sqlc.arg(tenant_id) AND s.tender_id = sqlc.arg(tender_id) AND s.id = sqlc.narg(section_id)::uuid)) AS section_ok,
  (sqlc.narg(clarification_item_id)::uuid IS NULL OR EXISTS (
     SELECT 1 FROM clarification_item c WHERE c.tenant_id = sqlc.arg(tenant_id) AND c.tender_id = sqlc.arg(tender_id)
       AND c.id = sqlc.narg(clarification_item_id)::uuid)) AS clarification_ok;
