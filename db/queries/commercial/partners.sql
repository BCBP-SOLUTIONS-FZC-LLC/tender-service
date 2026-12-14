-- Joint-venture partner queries (LLD sections 2.18.6 and 7.6.11). The partners are one encrypted list in the Tender's
-- protected column, so the list has no table of its own.

-- name: GetTenderPartners :one
SELECT protected FROM tender WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: ReplaceTenderPartners :execrows
-- Writes the sealed list of a Tender the caller has locked, when the stored one is still the one the caller read.
UPDATE tender SET protected = sqlc.arg(next)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND protected IS NOT DISTINCT FROM sqlc.narg(prev)::text;

-- name: ListUnknownDeliverables :many
-- The ids of the list that are not Deliverables of the Tender.
SELECT u.id::uuid AS id FROM unnest(sqlc.arg(ids)::text[]::uuid[]) AS u(id)
WHERE NOT EXISTS (SELECT 1 FROM deliverable d WHERE d.tenant_id = sqlc.arg(tenant_id) AND d.tender_id = sqlc.arg(tender_id) AND d.id = u.id);

-- name: ListUnknownSections :many
-- The ids of the list that are not Sections of the Tender.
SELECT u.id::uuid AS id FROM unnest(sqlc.arg(ids)::text[]::uuid[]) AS u(id)
WHERE NOT EXISTS (SELECT 1 FROM section s WHERE s.tenant_id = sqlc.arg(tenant_id) AND s.tender_id = sqlc.arg(tender_id) AND s.id = u.id);
