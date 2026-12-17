-- Counterparty responses with their stated text and the outside answer (LLD §7.4.18, §7.4.19, §7.4.23).

-- name: ListResponsesWithText :many
-- Responses newest received first, with the protected text and the outside answer. Superseded responses are hidden unless
-- include_superseded is true.
SELECT r.*, EXISTS (SELECT 1 FROM counterparty_response c WHERE c.supersedes_response_id = r.id) AS superseded
FROM counterparty_response r
WHERE r.tenant_id = sqlc.arg(tenant_id) AND r.tender_id = sqlc.arg(tender_id)
  AND (sqlc.narg(kind)::response_kind IS NULL OR r.kind = sqlc.narg(kind)::response_kind)
  AND (sqlc.arg(include_superseded)::boolean OR NOT EXISTS (SELECT 1 FROM counterparty_response c WHERE c.supersedes_response_id = r.id))
  AND (sqlc.narg(cursor_received_at)::timestamptz IS NULL
       OR (r.received_at, r.id) < (sqlc.narg(cursor_received_at)::timestamptz, sqlc.narg(cursor_id)::uuid))
ORDER BY r.received_at DESC, r.id DESC
LIMIT sqlc.arg(page_size);

-- name: SetResponseWorkflowCompletion :execrows
-- Records the outside answer once, after the commit that recorded the response.
UPDATE counterparty_response SET workflow_completion = sqlc.arg(workflow_completion)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND workflow_completion IS NULL;

-- name: SettleFailedResponseWorkflowCompletion :execrows
-- A Tender Admin's replay of a failed outside answer settles it once more (§7.4.18 step 14, §7.1.30 step 4).
UPDATE counterparty_response SET workflow_completion = sqlc.arg(workflow_completion)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND workflow_completion = 'failed';

-- name: IsLiveDocumentVersionForSealing :one
SELECT EXISTS (SELECT 1 FROM document_version
               WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id)
                 AND tender_id = sqlc.arg(tender_id) AND deleted_at IS NULL) AS live;

-- name: IsCurrentSubmissionOfTender :one
SELECT EXISTS (SELECT 1 FROM submission_record s
               WHERE s.tenant_id = sqlc.arg(tenant_id) AND s.id = sqlc.arg(id) AND s.tender_id = sqlc.arg(tender_id)
                 AND NOT EXISTS (SELECT 1 FROM submission_record c WHERE c.corrects_submission_id = s.id)) AS current;
