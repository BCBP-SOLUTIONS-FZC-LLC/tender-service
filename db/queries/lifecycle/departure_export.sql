-- Reads of the tenant export build (LLD section 19.6 export). Every read runs under the retention purge role, which bypasses
-- row-level security, so each filters on the tenant. Rows are read in keyset pages.

-- name: ExportChainHeads :many
SELECT chain_key, last_seq, last_hash FROM chain_head WHERE tenant_id = sqlc.arg(tenant_id) ORDER BY chain_key;

-- name: ExportEvidencePage :many
SELECT e.id::uuid AS id, e.occurred_at, e.seq, e.entry_type, e.actor_kind::text AS actor_kind, e.actor_subject_id, e.actor_sub_at_time,
       e.trace_id, e.payload, e.caused_by_entry_id, e.prev_hash, e.hash,
       t.protected AS text_protected, t.text_sha256 AS text_sha256, t.author_subject_id AS text_author, t.erased_at AS text_erased_at
FROM evidence_log e
LEFT JOIN evidence_entry_text t ON t.tenant_id = e.tenant_id AND t.entry_id = e.id
WHERE e.tenant_id = sqlc.arg(tenant_id) AND e.chain_key = sqlc.arg(chain_key) AND e.seq > sqlc.arg(after_seq)
ORDER BY e.seq
LIMIT sqlc.arg(batch)::int;

-- name: ExportIntegrityChecks :many
SELECT id, kind::text AS kind, chain_key, started_at, finished_at, result, first_bad_seq, heads_hash, chain_count, anchor_ref, anchor_token
FROM integrity_check
WHERE tenant_id = sqlc.arg(tenant_id) AND id > sqlc.arg(after_id)
ORDER BY id
LIMIT sqlc.arg(batch)::int;

-- name: ExportTenderRows :many
SELECT id, (to_jsonb(tender) - 'protected')::jsonb AS body, protected FROM tender
WHERE tenant_id = sqlc.arg(tenant_id) AND id > sqlc.arg(after_id) ORDER BY id LIMIT sqlc.arg(batch)::int;

-- name: ExportDecisionRecordRows :many
SELECT id, (to_jsonb(decision_record) - 'protected')::jsonb AS body, protected FROM decision_record
WHERE tenant_id = sqlc.arg(tenant_id) AND id > sqlc.arg(after_id) ORDER BY id LIMIT sqlc.arg(batch)::int;

-- name: ExportDecisionApprovalRows :many
SELECT id, to_jsonb(decision_approval)::jsonb AS body FROM decision_approval
WHERE tenant_id = sqlc.arg(tenant_id) AND id > sqlc.arg(after_id) ORDER BY id LIMIT sqlc.arg(batch)::int;

-- name: ExportCounterpartyResponseRows :many
SELECT id, (to_jsonb(counterparty_response) - 'protected')::jsonb AS body, protected FROM counterparty_response
WHERE tenant_id = sqlc.arg(tenant_id) AND id > sqlc.arg(after_id) ORDER BY id LIMIT sqlc.arg(batch)::int;

-- name: ExportTenderOutcomeRows :many
SELECT id, to_jsonb(tender_outcome)::jsonb AS body FROM tender_outcome
WHERE tenant_id = sqlc.arg(tenant_id) AND id > sqlc.arg(after_id) ORDER BY id LIMIT sqlc.arg(batch)::int;

-- name: ExportSubmissionRecordRows :many
SELECT id, to_jsonb(submission_record)::jsonb AS body FROM submission_record
WHERE tenant_id = sqlc.arg(tenant_id) AND id > sqlc.arg(after_id) ORDER BY id LIMIT sqlc.arg(batch)::int;

-- name: ExportArtifactRows :many
SELECT id, (to_jsonb(artifact) - 'protected')::jsonb AS body, protected FROM artifact
WHERE tenant_id = sqlc.arg(tenant_id) AND id > sqlc.arg(after_id) ORDER BY id LIMIT sqlc.arg(batch)::int;

-- name: ExportDocumentVersionRows :many
SELECT id, to_jsonb(document_version)::jsonb AS body FROM document_version
WHERE tenant_id = sqlc.arg(tenant_id) AND id > sqlc.arg(after_id) ORDER BY id LIMIT sqlc.arg(batch)::int;

-- name: ExportDocumentObjects :many
-- The versions the export carries or lists as left out: every one that is not purged.
SELECT id, tender_id, object_key, object_version_id, wrapped_data_key, duplicate_of_id, size_bytes, content_hash,
       scan_state::text AS scan_state
FROM document_version
WHERE tenant_id = sqlc.arg(tenant_id) AND id > sqlc.arg(after_id) AND purged_at IS NULL
ORDER BY id LIMIT sqlc.arg(batch)::int;

-- name: ExportContentFiles :many
SELECT id, object_key, object_version_id, wrapped_data_key, bound_version_id, size_bytes::bigint AS size_bytes, content_hash,
       scan_state::text AS scan_state
FROM content_version
WHERE tenant_id = sqlc.arg(tenant_id) AND id > sqlc.arg(after_id) AND file_name IS NOT NULL
ORDER BY id LIMIT sqlc.arg(batch)::int;

-- name: ExportSealedArtifacts :many
-- A native file's artifact carries the file, so it is named with the state that closes it.
SELECT a.id, a.sealed_object_key::text AS object_key, COALESCE(a.sealed_hash, '')::text AS sealed_hash,
       COALESCE((SELECT c.scan_state::text FROM content_version c
                 WHERE c.tenant_id = a.tenant_id AND c.file_name IS NOT NULL AND c.scan_state <> 'clean'
                   AND jsonb_exists(a.source_versions, c.id::text)
                 ORDER BY c.scan_state = 'pending', c.id LIMIT 1), '')::text AS file_state
FROM artifact a
WHERE a.tenant_id = sqlc.arg(tenant_id) AND a.id > sqlc.arg(after_id) AND a.sealed_object_key IS NOT NULL
ORDER BY a.id LIMIT sqlc.arg(batch)::int;

-- name: ExportSealedSubmissions :many
SELECT id, sealed_object_key AS object_key, sealed_hash FROM submission_record
WHERE tenant_id = sqlc.arg(tenant_id) AND id > sqlc.arg(after_id)
ORDER BY id LIMIT sqlc.arg(batch)::int;
