-- Privacy request queries (LLD sections 3.9, 19.4 and 19.5). The routes run under the application role; the erasure job
-- under the retention purge role, across tenants; the subject access job under the loop role in each tenant.

-- name: InsertPrivacyRequest :one
INSERT INTO privacy_request (id, tenant_id, kind, subject_kind, subject_user_id, contact_owner_kind, contact_owner_id, contact_entry_id,
                             tender_id, document_version_id, legal_determination_ref, basis, reference, requested_by_subject_id)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(kind), sqlc.arg(subject_kind), sqlc.narg(subject_user_id), sqlc.narg(contact_owner_kind),
        sqlc.narg(contact_owner_id), sqlc.narg(contact_entry_id), sqlc.narg(tender_id), sqlc.narg(document_version_id),
        sqlc.narg(legal_determination_ref), sqlc.narg(basis), sqlc.arg(reference), sqlc.arg(requested_by_subject_id))
RETURNING *;

-- name: GetPrivacyRequest :one
SELECT * FROM privacy_request WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: PrivacyUserKnown :one
-- A user is known to the tenant when the evidence log holds an entry the user acted in (index evidence_log_actor_idx).
SELECT EXISTS (SELECT 1 FROM evidence_log WHERE tenant_id = sqlc.arg(tenant_id) AND actor_subject_id = sqlc.arg(user_id)) AS known;

-- name: PrivacyVersionCited :one
-- Read across modules (LLD section 1.3): the cited flag of a document version of the Tender.
SELECT cited FROM document_version
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND id = sqlc.arg(id);

-- name: ClaimPrivacyRequests :many
SELECT tenant_id::uuid AS tenant_id, request_id::uuid AS request_id FROM claim_privacy_requests(sqlc.arg(kind)::privacy_request_kind, sqlc.arg(batch)::int,
                                                       make_interval(secs => sqlc.arg(lease_seconds)::int));

-- name: ClaimExpiredPrivacyExports :many
SELECT tenant_id::uuid AS tenant_id, request_id::uuid AS request_id FROM claim_expired_privacy_exports(sqlc.arg(batch)::int);

-- name: CompleteErasureRequest :one
UPDATE privacy_request SET state = 'completed', completed_at = now(), row_counts = sqlc.arg(row_counts)::jsonb
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND kind = 'erasure' AND state = 'pending'
RETURNING *;

-- name: CompleteSubjectAccessRequest :one
UPDATE privacy_request SET state = 'completed', completed_at = now(), export_object_key = sqlc.arg(export_object_key),
                           export_plain_size = sqlc.arg(export_plain_size), export_plain_hash = sqlc.arg(export_plain_hash),
                           export_expires_at = now() + make_interval(days => sqlc.arg(export_days)::int)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND kind = 'subject_access' AND state = 'pending'
RETURNING *;

-- name: ExpirePrivacyExport :one
UPDATE privacy_request SET state = 'expired'
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND state = 'completed' AND export_object_key IS NOT NULL
  AND export_expires_at <= now()
RETURNING *;

-- name: ListAuthoredComments :many
-- Authored values of a person, in id order after a cursor. A system-written comment has no author to erase.
SELECT c.id, c.tender_id, c.protected FROM (
  SELECT c.id, s.tender_id, c.protected FROM comment c JOIN section s ON s.tenant_id = c.tenant_id AND s.id = c.section_id
  WHERE c.tenant_id = sqlc.arg(tenant_id) AND c.author_subject_id = sqlc.arg(subject_id) AND NOT c.system_authored
) c WHERE c.id > sqlc.arg(after_id) ORDER BY c.id LIMIT sqlc.arg(page_limit);

-- name: ListAuthoredGaps :many
-- The closing person wrote the assumption and the note a gap keeps in its protected value (LLD section 7.3.20 step 10).
SELECT id, tender_id, protected FROM gap
WHERE tenant_id = sqlc.arg(tenant_id) AND closed_by_subject_id = sqlc.arg(subject_id) AND id > sqlc.arg(after_id)
ORDER BY id LIMIT sqlc.arg(page_limit);

-- name: ListAuthoredPostBidItems :many
SELECT id, tender_id, protected FROM post_bid_item
WHERE tenant_id = sqlc.arg(tenant_id) AND recorded_by_subject_id = sqlc.arg(subject_id) AND id > sqlc.arg(after_id)
ORDER BY id LIMIT sqlc.arg(page_limit);

-- name: ListAuthoredWaivers :many
SELECT id, protected FROM two_person_rule_waiver
WHERE tenant_id = sqlc.arg(tenant_id) AND switched_off_by = sqlc.arg(subject_id) AND id > sqlc.arg(after_id)
ORDER BY id LIMIT sqlc.arg(page_limit);

-- name: ListAuthoredClarifications :many
-- The creator of a Register item wrote its question (LLD section 19.4 step 3). An item no user created has no author to erase.
SELECT id, tender_id, protected FROM clarification_item
WHERE tenant_id = sqlc.arg(tenant_id) AND authored_by_subject_id = sqlc.arg(subject_id) AND id > sqlc.arg(after_id)
ORDER BY id LIMIT sqlc.arg(page_limit);

-- name: ListAuthoredComplianceItems :many
SELECT id, tender_id, protected FROM compliance_item
WHERE tenant_id = sqlc.arg(tenant_id) AND recorded_by_subject_id = sqlc.arg(subject_id) AND id > sqlc.arg(after_id)
ORDER BY id LIMIT sqlc.arg(page_limit);

-- name: ListAuthoredEntryTexts :many
-- A text an erasure replaced is not listed again. The chain names the Tender when the entry is in a Tender's chain.
SELECT x.entry_id AS id, t.id AS tender_id, x.protected FROM evidence_entry_text x
LEFT JOIN tender t ON t.tenant_id = x.tenant_id AND t.id = x.chain_key
WHERE x.tenant_id = sqlc.arg(tenant_id) AND x.author_subject_id = sqlc.arg(subject_id) AND x.erased_at IS NULL
  AND x.entry_id > sqlc.arg(after_id)
ORDER BY x.entry_id LIMIT sqlc.arg(page_limit);

-- name: ListAuthoredDecisions :many
SELECT id, tender_id, protected FROM decision_record
WHERE tenant_id = sqlc.arg(tenant_id) AND accountable_subject_id = sqlc.arg(subject_id) AND protected <> 'redacted'
  AND id > sqlc.arg(after_id)
ORDER BY id LIMIT sqlc.arg(page_limit);

-- name: ListAuthoredResponses :many
SELECT id, tender_id, protected FROM counterparty_response
WHERE tenant_id = sqlc.arg(tenant_id) AND recorded_by_subject_id = sqlc.arg(subject_id) AND protected IS NOT NULL AND protected <> 'redacted'
  AND id > sqlc.arg(after_id)
ORDER BY id LIMIT sqlc.arg(page_limit);

-- name: ReplaceCommentProtected :execrows
UPDATE comment SET protected = sqlc.arg(next) WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND protected = sqlc.arg(prev);

-- name: ReplaceGapProtected :execrows
UPDATE gap SET protected = sqlc.arg(next) WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND protected = sqlc.arg(prev);

-- name: ReplacePostBidItemProtected :execrows
UPDATE post_bid_item SET protected = sqlc.arg(next) WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND protected = sqlc.arg(prev);

-- name: ReplaceWaiverProtected :execrows
UPDATE two_person_rule_waiver SET protected = sqlc.arg(next) WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND protected = sqlc.arg(prev);

-- name: ReplaceClarificationProtected :execrows
UPDATE clarification_item SET protected = sqlc.arg(next) WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND protected = sqlc.arg(prev);

-- name: ReplaceComplianceItemProtected :execrows
UPDATE compliance_item SET protected = sqlc.arg(next) WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND protected = sqlc.arg(prev);

-- name: ReplaceEntryTextProtected :execrows
UPDATE evidence_entry_text SET protected = sqlc.arg(next), erased_at = now()
WHERE tenant_id = sqlc.arg(tenant_id) AND entry_id = sqlc.arg(id) AND protected = sqlc.arg(prev) AND erased_at IS NULL;

-- name: RedactDecisionRecords :execrows
-- The redaction marker is the one write the freeze trigger lets the retention purge role make on a sealed decision.
UPDATE decision_record SET protected = 'redacted' WHERE id IN (
  SELECT d.id FROM decision_record d
  WHERE d.tenant_id = sqlc.arg(tenant_id) AND d.accountable_subject_id = sqlc.arg(subject_id) AND d.protected <> 'redacted'
  ORDER BY d.id LIMIT sqlc.arg(page_limit) FOR UPDATE);

-- name: RedactCounterpartyResponses :execrows
UPDATE counterparty_response SET protected = 'redacted' WHERE id IN (
  SELECT r.id FROM counterparty_response r
  WHERE r.tenant_id = sqlc.arg(tenant_id) AND r.recorded_by_subject_id = sqlc.arg(subject_id) AND r.protected IS NOT NULL
    AND r.protected <> 'redacted'
  ORDER BY r.id LIMIT sqlc.arg(page_limit) FOR UPDATE);

-- name: DeleteDraftingPreferences :execrows
DELETE FROM drafting_preference WHERE tenant_id = sqlc.arg(tenant_id) AND user_id = sqlc.arg(user_id);

-- name: DeleteSectionDrafts :execrows
DELETE FROM section_draft WHERE section_id IN (
  SELECT d.section_id FROM section_draft d WHERE d.tenant_id = sqlc.arg(tenant_id) AND d.saved_by_subject_id = sqlc.arg(user_id)
  ORDER BY d.section_id LIMIT sqlc.arg(page_limit));

-- name: FirstEvidenceAt :many
-- The oldest entry of the actor, through index evidence_log_actor_idx; no row when the actor has none.
SELECT occurred_at FROM evidence_log
WHERE tenant_id = sqlc.arg(tenant_id) AND actor_subject_id = sqlc.arg(actor_id)
ORDER BY occurred_at LIMIT 1;

-- name: ListEvidenceByActor :many
-- One partition range of the log: the bounds on occurred_at let the planner prune the other partitions (LLD section 19.5 step 3).
SELECT id, occurred_at, chain_key, seq, entry_type, payload FROM evidence_log
WHERE tenant_id = sqlc.arg(tenant_id) AND actor_subject_id = sqlc.arg(actor_id)
  AND occurred_at >= sqlc.arg(range_from)::timestamptz AND occurred_at < sqlc.arg(range_until)::timestamptz
  AND (occurred_at, id) > (sqlc.arg(after_at)::timestamptz, sqlc.arg(after_id)::uuid)
ORDER BY occurred_at, id LIMIT sqlc.arg(page_limit);

-- name: ListUploadedVersions :many
-- The versions the person recorded, read from the DocumentVersionReceived entries, and those uploaded against a mail
-- link that no entry of theirs records, such as a file of a held handover (LLD section 19.5 step 5). The second kind
-- pages by its version id and receipt time.
SELECT u.entry_id, u.recorded, u.occurred_at, u.version_id, u.name, u.tender_id FROM (
  SELECT e.id AS entry_id, true AS recorded, e.occurred_at, v.id AS version_id, v.name, v.tender_id
  FROM evidence_log e
  JOIN document_version v ON v.tenant_id = e.tenant_id AND v.id = (e.payload->>'document_version_id')::uuid
  WHERE e.tenant_id = sqlc.arg(tenant_id) AND e.actor_subject_id = sqlc.arg(actor_id) AND e.entry_type = 'DocumentVersionReceived'
  UNION ALL
  SELECT d.id, false, d.received_at, d.id, d.name, d.tender_id
  FROM document_version d
  WHERE d.tenant_id = sqlc.arg(tenant_id) AND d.uploaded_by_subject_id = sqlc.arg(actor_id)
    AND NOT EXISTS (SELECT 1 FROM evidence_log r
      WHERE r.tenant_id = d.tenant_id AND r.actor_subject_id = d.uploaded_by_subject_id AND r.entry_type = 'DocumentVersionReceived'
        AND r.payload->>'document_version_id' = d.id::text)
) u
WHERE (u.occurred_at, u.entry_id) > (sqlc.arg(after_at)::timestamptz, sqlc.arg(after_id)::uuid)
ORDER BY u.occurred_at, u.entry_id LIMIT sqlc.arg(page_limit);

-- name: ListDraftingPreferences :many
SELECT capability, automation FROM drafting_preference
WHERE tenant_id = sqlc.arg(tenant_id) AND user_id = sqlc.arg(user_id) ORDER BY capability;

-- name: ListRestrictedOfTenders :many
SELECT id FROM tender WHERE tenant_id = sqlc.arg(tenant_id) AND id = ANY(sqlc.arg(ids)::text[]::uuid[]) AND restricted;

-- name: OldestPendingErasureAge :one
-- Seconds since the oldest pending erasure request was created, 0 when none is pending. It scans every tenant, under the retention purge role.
SELECT COALESCE(EXTRACT(EPOCH FROM now() - MIN(created_at)), 0)::float8 AS age_seconds
FROM privacy_request
WHERE kind = 'erasure' AND state = 'pending';
