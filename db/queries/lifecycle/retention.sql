-- Whole-Tender purge (§19.2). Every statement runs under the retention purge role in one transaction, children first.
-- The Tender's cycles of foreign keys are deferred to the commit.

-- name: DueTendersForPurge :many
-- Tenders whose terminal_at is older than their retention: 3 years for a Tender Rejected at intake, else the tenant's
-- record_retention_years, 7 for a tenant with no settings row.
SELECT t.tenant_id::uuid AS tenant_id, t.id::uuid AS tender_id
FROM tender t
LEFT JOIN tenant_settings s ON s.tenant_id = t.tenant_id
WHERE t.terminal_at IS NOT NULL
  AND t.terminal_at < now() - make_interval(years => CASE WHEN t.state = 'rejected' THEN 3 ELSE COALESCE(s.record_retention_years, 7) END)
ORDER BY t.terminal_at, t.id
LIMIT sqlc.arg(batch)::int;

-- name: OldestPurgeDueAge :one
-- Seconds since the Tender that fell due for purge first did, 0 when none is due. It scans every tenant, under the system role.
SELECT COALESCE(EXTRACT(EPOCH FROM now() - MIN(t.terminal_at + make_interval(years => CASE WHEN t.state = 'rejected' THEN 3 ELSE COALESCE(s.record_retention_years, 7) END))), 0)::float8 AS age_seconds
FROM tender t
LEFT JOIN tenant_settings s ON s.tenant_id = t.tenant_id
WHERE t.terminal_at IS NOT NULL
  AND t.terminal_at < now() - make_interval(years => CASE WHEN t.state = 'rejected' THEN 3 ELSE COALESCE(s.record_retention_years, 7) END);

-- name: IsTenderDueForPurge :one
-- Read right before the Tender's first object is deleted (§19.2 step 3).
SELECT EXISTS (
  SELECT 1 FROM tender t
  LEFT JOIN tenant_settings s ON s.tenant_id = t.tenant_id
  WHERE t.tenant_id = sqlc.arg(tenant_id) AND t.id = sqlc.arg(tender_id)
    AND t.terminal_at IS NOT NULL
    AND t.terminal_at < now() - make_interval(years => CASE WHEN t.state = 'rejected' THEN 3 ELSE COALESCE(s.record_retention_years, 7) END)
) AS due;

-- name: LockDueTenderForPurge :one
SELECT t.id FROM tender t
LEFT JOIN tenant_settings s ON s.tenant_id = t.tenant_id
WHERE t.tenant_id = sqlc.arg(tenant_id) AND t.id = sqlc.arg(tender_id)
  AND t.terminal_at IS NOT NULL
  AND t.terminal_at < now() - make_interval(years => CASE WHEN t.state = 'rejected' THEN 3 ELSE COALESCE(s.record_retention_years, 7) END)
FOR UPDATE OF t SKIP LOCKED;

-- name: PurgeDocumentObjectKeys :many
-- Keys in the document bucket: document versions (a handover's too), content versions, rendered artifacts and pricing
-- bundles. A file whose plain bytes may still be there names its staging object too (§19.2 step 2). A mail goes with a
-- Tender it is filed under, or with the Tender it only suggested while it is filed nowhere (§3.3).
SELECT k.key::text AS key FROM (
  SELECT document_version.object_key AS key FROM document_version WHERE document_version.tenant_id = sqlc.arg(tenant_id) AND (document_version.tender_id = sqlc.arg(tender_id) OR document_version.handover_id IN (SELECT handover.id FROM handover WHERE handover.tenant_id = sqlc.arg(tenant_id) AND (handover.tender_id = sqlc.arg(tender_id) OR (handover.tender_id IS NULL AND handover.matched_tender_id = sqlc.arg(tender_id)))))
  UNION
  SELECT 'staging/tenants/' || document_version.tenant_id::text || '/' || regexp_replace(document_version.object_key, '^.*/', '') FROM document_version WHERE document_version.tenant_id = sqlc.arg(tenant_id) AND (document_version.tender_id = sqlc.arg(tender_id) OR document_version.handover_id IN (SELECT handover.id FROM handover WHERE handover.tenant_id = sqlc.arg(tenant_id) AND (handover.tender_id = sqlc.arg(tender_id) OR (handover.tender_id IS NULL AND handover.matched_tender_id = sqlc.arg(tender_id)))))
    AND (document_version.wrapped_data_key IS NULL OR document_version.bytes_removed_at IS NULL)
  UNION
  SELECT content_version.object_key FROM content_version WHERE content_version.tenant_id = sqlc.arg(tenant_id) AND content_version.section_id IN (SELECT section.id FROM section WHERE section.tenant_id = sqlc.arg(tenant_id) AND section.tender_id = sqlc.arg(tender_id))
  UNION
  SELECT 'staging/tenants/' || content_version.tenant_id::text || '/' || regexp_replace(content_version.object_key, '^.*/', '') FROM content_version WHERE content_version.tenant_id = sqlc.arg(tenant_id) AND content_version.section_id IN (SELECT section.id FROM section WHERE section.tenant_id = sqlc.arg(tenant_id) AND section.tender_id = sqlc.arg(tender_id))
    AND content_version.file_name IS NOT NULL AND (content_version.scan_state IS DISTINCT FROM 'clean' OR content_version.bytes_removed_at IS NULL)
  UNION
  SELECT artifact.rendered_object_key FROM artifact WHERE artifact.tenant_id = sqlc.arg(tenant_id) AND artifact.deliverable_id IN (SELECT deliverable.id FROM deliverable WHERE deliverable.tenant_id = sqlc.arg(tenant_id) AND deliverable.tender_id = sqlc.arg(tender_id))
  UNION
  SELECT pricing_handoff.bundle_object_key FROM pricing_handoff WHERE pricing_handoff.tenant_id = sqlc.arg(tenant_id) AND pricing_handoff.tender_id = sqlc.arg(tender_id)
) k ORDER BY k.key;

-- name: PurgeSealedObjectKeys :many
-- Keys in the artifact bucket: sealed artifacts with the native file locked beside one, Submission records, and
-- package archives with their converted files (named by the manifest).
SELECT k.key::text AS key FROM (
  SELECT artifact.sealed_object_key AS key FROM artifact WHERE artifact.tenant_id = sqlc.arg(tenant_id) AND artifact.deliverable_id IN (SELECT deliverable.id FROM deliverable WHERE deliverable.tenant_id = sqlc.arg(tenant_id) AND deliverable.tender_id = sqlc.arg(tender_id)) AND artifact.sealed_object_key IS NOT NULL
  UNION
  SELECT 'tenants/' || artifact.tenant_id::text || '/artifacts/' || artifact.id::text || '/native' FROM artifact
  WHERE artifact.tenant_id = sqlc.arg(tenant_id) AND artifact.deliverable_id IN (SELECT deliverable.id FROM deliverable WHERE deliverable.tenant_id = sqlc.arg(tenant_id) AND deliverable.tender_id = sqlc.arg(tender_id)) AND artifact.embedded_file_hash IS NOT NULL
  UNION
  SELECT submission_record.sealed_object_key FROM submission_record WHERE submission_record.tenant_id = sqlc.arg(tenant_id) AND submission_record.tender_id = sqlc.arg(tender_id)
  UNION
  SELECT submission_package.object_key FROM submission_package WHERE submission_package.tenant_id = sqlc.arg(tenant_id) AND submission_package.tender_id = sqlc.arg(tender_id) AND submission_package.object_key IS NOT NULL
  UNION
  SELECT entry.value ->> 'converted_key' FROM submission_package, jsonb_array_elements(COALESCE(submission_package.manifest, '[]'::jsonb)) AS entry(value)
  WHERE submission_package.tenant_id = sqlc.arg(tenant_id) AND submission_package.tender_id = sqlc.arg(tender_id) AND COALESCE(entry.value ->> 'converted_key', '') <> ''
) k ORDER BY k.key;

-- name: ClearReissuedTender :exec
-- Another Tender that reissues this one keeps its own rows and loses the reference.
UPDATE tender SET reissues_tender_id = NULL WHERE tender.tenant_id = sqlc.arg(tenant_id) AND tender.reissues_tender_id = sqlc.arg(tender_id);

-- name: PurgeComplianceItemRows :execrows
DELETE FROM compliance_item WHERE compliance_item.tenant_id = sqlc.arg(tenant_id) AND compliance_item.tender_id = sqlc.arg(tender_id);

-- name: PurgePostBidItemRows :execrows
DELETE FROM post_bid_item WHERE post_bid_item.tenant_id = sqlc.arg(tenant_id) AND post_bid_item.tender_id = sqlc.arg(tender_id);

-- name: PurgeBidCostItemRows :execrows
DELETE FROM bid_cost_item WHERE bid_cost_item.tenant_id = sqlc.arg(tenant_id) AND bid_cost_item.tender_id = sqlc.arg(tender_id);

-- name: PurgePricingHandoffRows :execrows
DELETE FROM pricing_handoff WHERE pricing_handoff.tenant_id = sqlc.arg(tenant_id) AND pricing_handoff.tender_id = sqlc.arg(tender_id);

-- name: PurgeSecurityRecordRows :execrows
DELETE FROM security_record WHERE security_record.tenant_id = sqlc.arg(tenant_id) AND security_record.tender_id = sqlc.arg(tender_id);

-- name: PurgeDecisionApprovalRows :execrows
DELETE FROM decision_approval WHERE decision_approval.tenant_id = sqlc.arg(tenant_id) AND decision_approval.decision_id IN (SELECT decision_record.id FROM decision_record WHERE decision_record.tenant_id = sqlc.arg(tenant_id) AND decision_record.tender_id = sqlc.arg(tender_id));

-- name: PurgeDecisionRecordRows :execrows
DELETE FROM decision_record WHERE decision_record.tenant_id = sqlc.arg(tenant_id) AND decision_record.tender_id = sqlc.arg(tender_id);

-- name: PurgeInvitationRows :execrows
DELETE FROM invitation WHERE invitation.tenant_id = sqlc.arg(tenant_id) AND invitation.package_id IN (SELECT package.id FROM package WHERE package.tenant_id = sqlc.arg(tenant_id) AND package.tender_id = sqlc.arg(tender_id));

-- name: PurgeGapRows :execrows
DELETE FROM gap WHERE gap.tenant_id = sqlc.arg(tenant_id) AND gap.tender_id = sqlc.arg(tender_id);

-- name: PurgeCommentRows :execrows
DELETE FROM comment WHERE comment.tenant_id = sqlc.arg(tenant_id) AND comment.section_id IN (SELECT section.id FROM section WHERE section.tenant_id = sqlc.arg(tenant_id) AND section.tender_id = sqlc.arg(tender_id));

-- name: PurgeReviewOutcomeRows :execrows
DELETE FROM review_outcome WHERE review_outcome.tenant_id = sqlc.arg(tenant_id) AND review_outcome.section_id IN (SELECT section.id FROM section WHERE section.tenant_id = sqlc.arg(tenant_id) AND section.tender_id = sqlc.arg(tender_id));

-- name: PurgeGenerationCitationRows :execrows
DELETE FROM generation_citation WHERE generation_citation.tenant_id = sqlc.arg(tenant_id) AND generation_citation.section_id IN (SELECT section.id FROM section WHERE section.tenant_id = sqlc.arg(tenant_id) AND section.tender_id = sqlc.arg(tender_id));

-- name: PurgeSectionDraftRows :execrows
DELETE FROM section_draft WHERE section_draft.tenant_id = sqlc.arg(tenant_id) AND section_draft.section_id IN (SELECT section.id FROM section WHERE section.tenant_id = sqlc.arg(tenant_id) AND section.tender_id = sqlc.arg(tender_id));

-- name: PurgeContentVersionRows :execrows
DELETE FROM content_version WHERE content_version.tenant_id = sqlc.arg(tenant_id) AND content_version.section_id IN (SELECT section.id FROM section WHERE section.tenant_id = sqlc.arg(tenant_id) AND section.tender_id = sqlc.arg(tender_id));

-- name: PurgeAutomationRunRows :execrows
DELETE FROM automation_run WHERE automation_run.tenant_id = sqlc.arg(tenant_id) AND automation_run.deliverable_id IN (SELECT deliverable.id FROM deliverable WHERE deliverable.tenant_id = sqlc.arg(tenant_id) AND deliverable.tender_id = sqlc.arg(tender_id));

-- name: PurgeParticipationQuestionRows :execrows
DELETE FROM participation_question WHERE participation_question.tenant_id = sqlc.arg(tenant_id) AND participation_question.tender_id = sqlc.arg(tender_id);

-- name: PurgeArtifactRows :execrows
DELETE FROM artifact WHERE artifact.tenant_id = sqlc.arg(tenant_id) AND artifact.deliverable_id IN (SELECT deliverable.id FROM deliverable WHERE deliverable.tenant_id = sqlc.arg(tenant_id) AND deliverable.tender_id = sqlc.arg(tender_id));

-- name: PurgeCounterpartyResponseRows :execrows
DELETE FROM counterparty_response WHERE counterparty_response.tenant_id = sqlc.arg(tenant_id) AND counterparty_response.tender_id = sqlc.arg(tender_id);

-- name: PurgeClarificationItemRows :execrows
DELETE FROM clarification_item WHERE clarification_item.tenant_id = sqlc.arg(tenant_id) AND clarification_item.tender_id = sqlc.arg(tender_id);

-- name: PurgeSubmissionRecordRows :execrows
DELETE FROM submission_record WHERE submission_record.tenant_id = sqlc.arg(tenant_id) AND submission_record.tender_id = sqlc.arg(tender_id);

-- name: PurgeSubmissionPackageRows :execrows
DELETE FROM submission_package WHERE submission_package.tenant_id = sqlc.arg(tenant_id) AND submission_package.tender_id = sqlc.arg(tender_id);

-- name: PurgeRiskProfileRows :execrows
DELETE FROM risk_profile WHERE risk_profile.tenant_id = sqlc.arg(tenant_id) AND risk_profile.tender_id = sqlc.arg(tender_id);

-- name: PurgeKtiVersionRows :execrows
DELETE FROM kti_version WHERE kti_version.tenant_id = sqlc.arg(tenant_id) AND kti_version.tender_id = sqlc.arg(tender_id);

-- name: PurgeSectionRows :execrows
DELETE FROM section WHERE section.tenant_id = sqlc.arg(tenant_id) AND section.tender_id = sqlc.arg(tender_id);

-- name: PurgeDeliverableRows :execrows
DELETE FROM deliverable WHERE deliverable.tenant_id = sqlc.arg(tenant_id) AND deliverable.tender_id = sqlc.arg(tender_id);

-- name: PurgeDocumentVersionRows :execrows
DELETE FROM document_version WHERE document_version.tenant_id = sqlc.arg(tenant_id) AND (document_version.tender_id = sqlc.arg(tender_id) OR document_version.handover_id IN (SELECT handover.id FROM handover WHERE handover.tenant_id = sqlc.arg(tenant_id) AND (handover.tender_id = sqlc.arg(tender_id) OR (handover.tender_id IS NULL AND handover.matched_tender_id = sqlc.arg(tender_id)))));

-- name: PurgeStageRows :execrows
DELETE FROM stage WHERE stage.tenant_id = sqlc.arg(tenant_id) AND stage.tender_id = sqlc.arg(tender_id);

-- name: PurgePackageRows :execrows
DELETE FROM package WHERE package.tenant_id = sqlc.arg(tenant_id) AND package.tender_id = sqlc.arg(tender_id);

-- name: PurgeHandoverFileLinkRows :execrows
DELETE FROM handover_file_link WHERE handover_file_link.tenant_id = sqlc.arg(tenant_id) AND handover_file_link.handover_id IN (SELECT handover.id FROM handover WHERE handover.tenant_id = sqlc.arg(tenant_id) AND (handover.tender_id = sqlc.arg(tender_id) OR (handover.tender_id IS NULL AND handover.matched_tender_id = sqlc.arg(tender_id))));

-- name: PurgeHandoverRows :execrows
DELETE FROM handover WHERE handover.tenant_id = sqlc.arg(tenant_id) AND (handover.tender_id = sqlc.arg(tender_id) OR (handover.tender_id IS NULL AND handover.matched_tender_id = sqlc.arg(tender_id)));

-- name: ClearPurgedMatches :exec
-- A mail filed under another Tender keeps its row and loses the suggestion (§3.3).
UPDATE handover SET matched_tender_id = NULL WHERE handover.tenant_id = sqlc.arg(tenant_id) AND handover.matched_tender_id = sqlc.arg(tender_id) AND handover.tender_id <> sqlc.arg(tender_id);

-- name: PurgeTerminalFailureRows :execrows
DELETE FROM terminal_failure WHERE terminal_failure.tenant_id = sqlc.arg(tenant_id) AND terminal_failure.tender_id = sqlc.arg(tender_id);

-- name: PurgeEvidenceEntryTextRows :execrows
DELETE FROM evidence_entry_text WHERE evidence_entry_text.tenant_id = sqlc.arg(tenant_id) AND evidence_entry_text.chain_key = sqlc.arg(tender_id);

-- name: PurgeEvidenceLogRows :execrows
DELETE FROM evidence_log WHERE evidence_log.tenant_id = sqlc.arg(tenant_id) AND evidence_log.chain_key = sqlc.arg(tender_id);

-- name: PurgeIntegrityCheckRows :execrows
-- The verification rows of the Tender's chain, a broken one included (§19.1).
DELETE FROM integrity_check WHERE integrity_check.tenant_id = sqlc.arg(tenant_id) AND integrity_check.chain_key = sqlc.arg(tender_id);

-- name: PurgeChainHeadRows :execrows
DELETE FROM chain_head WHERE chain_head.tenant_id = sqlc.arg(tenant_id) AND chain_head.chain_key = sqlc.arg(tender_id);

-- name: PurgeTenderRow :execrows
DELETE FROM tender WHERE tender.tenant_id = sqlc.arg(tenant_id) AND tender.id = sqlc.arg(tender_id);
