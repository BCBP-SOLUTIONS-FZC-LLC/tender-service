-- 000001_initial: reverses the initial migration, last part first.
SET lock_timeout = '5s';

-- Counterparty response outside answer: reverses the column, its grant and its trigger.
DROP TRIGGER IF EXISTS counterparty_response_immutable ON counterparty_response;
DROP FUNCTION IF EXISTS counterparty_response_guard();
ALTER TABLE IF EXISTS counterparty_response DROP COLUMN IF EXISTS workflow_completion;

-- Default partition row count: reverses the function and its grant.
DROP FUNCTION IF EXISTS evidence_default_partition_rows();

-- Schema version for readiness: reverses the function and its grant.
DROP FUNCTION IF EXISTS schema_version();

-- 000006_claim_grants: reverses the up migration.

REVOKE UPDATE (job_lease_until) ON automation_run FROM tender_system;
REVOKE UPDATE (job_lease_until) ON company_copy_state FROM tender_system;
REVOKE UPDATE (step_lease_until) ON decision_record FROM tender_system;
REVOKE UPDATE (alignment_lease_until) ON deliverable FROM tender_system;
REVOKE UPDATE (archive_claimed_until, encryption_next_attempt_at, scan_next_attempt_at) ON document_version FROM tender_system;
REVOKE UPDATE (encryption_next_attempt_at, scan_next_attempt_at) ON content_version FROM tender_system;
REVOKE UPDATE (attempts, lease_until) ON idempotency_key FROM tender_system;
REVOKE UPDATE (job_lease_until) ON package FROM tender_system;
REVOKE UPDATE (step_lease_until) ON participation_question FROM tender_system;
REVOKE UPDATE (job_lease_until) ON privacy_request FROM tender_system;
REVOKE UPDATE (job_lease_until) ON security_record FROM tender_system;
REVOKE UPDATE (engine_next_attempt_at, engine_start_sent_at) ON stage FROM tender_system;
REVOKE UPDATE (next_attempt_at) ON submission_package FROM tender_system;
REVOKE UPDATE (kti_extraction_due_at, risk_lease_until) ON tender FROM tender_system;
REVOKE UPDATE (job_lease_until) ON terminal_failure FROM tender_system;
-- Function ownership and EXECUTE grants go with the functions in 000005's down migration.

-- 000005_claim_functions: reverses the up migration.

DROP FUNCTION IF EXISTS claim_company_copy_resyncs(int, interval);
DROP FUNCTION IF EXISTS claim_durability_shard_tenants(int);
DROP FUNCTION IF EXISTS claim_risk_checks(int, interval);
DROP FUNCTION IF EXISTS claim_security_expiries(int, interval);
DROP FUNCTION IF EXISTS claim_security_coverage_gaps(uuid, uuid, int);
DROP FUNCTION IF EXISTS claim_security_warnings(timestamptz, timestamptz, uuid, uuid, int);
DROP FUNCTION IF EXISTS claim_package_reminders(timestamptz, timestamptz, int, interval);
DROP FUNCTION IF EXISTS claim_package_closes(int, interval);
DROP FUNCTION IF EXISTS claim_submission_packages(int, interval);
DROP FUNCTION IF EXISTS claim_stale_approval_attempts(int, interval);
DROP FUNCTION IF EXISTS claim_connector_submissions(int, interval);
DROP FUNCTION IF EXISTS claim_decision_steps(int, interval);
DROP FUNCTION IF EXISTS claim_projection_chains(timestamptz, uuid, uuid, int);
DROP FUNCTION IF EXISTS claim_participation_steps(int, interval);
DROP FUNCTION IF EXISTS claim_alignment_deliverables(int, interval);
DROP FUNCTION IF EXISTS claim_unapplied_steps(int, interval);
DROP FUNCTION IF EXISTS claim_runs_to_cancel(int, interval);
DROP FUNCTION IF EXISTS claim_started_runs(interval, int, interval);
DROP FUNCTION IF EXISTS claim_starting_runs(interval, int, interval);
DROP FUNCTION IF EXISTS claim_restore_tenants(uuid, int);
DROP FUNCTION IF EXISTS claim_expired_privacy_exports(int);
DROP FUNCTION IF EXISTS claim_privacy_requests(privacy_request_kind, int, interval);
DROP FUNCTION IF EXISTS claim_checkpoint_tenants(uuid, int);
DROP FUNCTION IF EXISTS claim_all_chains(uuid, uuid, int);
DROP FUNCTION IF EXISTS claim_changed_chains(timestamptz, uuid, uuid, int);
DROP FUNCTION IF EXISTS claim_date_warnings(timestamptz, timestamptz, uuid, uuid, int);
DROP FUNCTION IF EXISTS claim_won_review_candidates(timestamptz, timestamptz, uuid, uuid, int);
DROP FUNCTION IF EXISTS claim_lapse_candidates(timestamptz, timestamptz, interval, uuid, uuid, int);
DROP FUNCTION IF EXISTS claim_expired_handovers(int);
DROP FUNCTION IF EXISTS claim_archive_expansions(int, interval);
DROP FUNCTION IF EXISTS claim_kti_extractions(int, interval);
DROP FUNCTION IF EXISTS claim_unanswered_extractions(int, interval);
DROP FUNCTION IF EXISTS claim_document_encryptions(int, interval);
DROP FUNCTION IF EXISTS claim_document_scans(int, interval);
DROP FUNCTION IF EXISTS claim_swept_bytes(int);
DROP FUNCTION IF EXISTS claim_stage_engine_calls(int, interval);

-- 000004_roles: reverses the up migration.

ALTER DEFAULT PRIVILEGES IN SCHEMA public REVOKE SELECT, INSERT, UPDATE, DELETE ON TABLES FROM tender_app, tender_loop, tender_purge;
ALTER DEFAULT PRIVILEGES IN SCHEMA public REVOKE SELECT ON TABLES FROM tender_system;
REVOKE EXECUTE ON FUNCTION create_evidence_partitions(int) FROM tender_loop;
REVOKE ALL ON ALL TABLES IN SCHEMA public FROM tender_app, tender_loop, tender_system, tender_purge;
-- The roles are cluster-wide and may serve other databases, so they are kept.

-- 000003_transitions: reverses the up migration.

DELETE FROM state_transition;

-- 000002_triggers: reverses the up migration.

DROP TRIGGER IF EXISTS stage_rearm ON stage;
DROP TRIGGER IF EXISTS decision_record_awaiting_needs_slot ON decision_record;
DROP TRIGGER IF EXISTS decision_freeze ON decision_record;
DROP TRIGGER IF EXISTS artifact_freeze ON artifact;
DROP TRIGGER IF EXISTS submission_package_freeze ON submission_package;
DROP TRIGGER IF EXISTS package_round ON package;
DROP TRIGGER IF EXISTS handover_freeze ON handover;
DROP TRIGGER IF EXISTS chain_head_keep ON chain_head;
DROP TRIGGER IF EXISTS evidence_log_chain ON evidence_log;
DROP TRIGGER IF EXISTS stage_move_upd ON stage;
DROP TRIGGER IF EXISTS stage_move_ins ON stage;
DROP TRIGGER IF EXISTS tender_move ON tender;
DROP TABLE IF EXISTS evidence_log_default CASCADE;
DROP FUNCTION IF EXISTS stage_rearm() CASCADE;
DROP FUNCTION IF EXISTS create_evidence_partitions(int) CASCADE;
DROP FUNCTION IF EXISTS decision_awaiting_needs_slot() CASCADE;
DROP FUNCTION IF EXISTS decision_approval_freeze() CASCADE;
DROP FUNCTION IF EXISTS decision_freeze() CASCADE;
DROP FUNCTION IF EXISTS artifact_freeze() CASCADE;
DROP FUNCTION IF EXISTS submission_package_freeze() CASCADE;
DROP FUNCTION IF EXISTS package_round() CASCADE;
DROP FUNCTION IF EXISTS handover_freeze() CASCADE;
DROP FUNCTION IF EXISTS chain_head_keep() CASCADE;
DROP FUNCTION IF EXISTS chain_append() CASCADE;
DROP FUNCTION IF EXISTS stage_move() CASCADE;
DROP FUNCTION IF EXISTS review_outcome_two_person() CASCADE;
DROP FUNCTION IF EXISTS enforce_computed_move() CASCADE;
DROP FUNCTION IF EXISTS tender_move() CASCADE;

-- 000001_schema: reverses the up migration.

DROP TABLE IF EXISTS tenant_settings CASCADE;
DROP FUNCTION IF EXISTS default_approval_limits();
DROP TABLE IF EXISTS two_person_rule_waiver CASCADE;
DROP TABLE IF EXISTS company_copy_state CASCADE;
DROP TABLE IF EXISTS bid_cost_item CASCADE;
DROP TABLE IF EXISTS tender_outcome CASCADE;
DROP TABLE IF EXISTS compliance_item CASCADE;
DROP TABLE IF EXISTS library_item_copy CASCADE;
DROP TABLE IF EXISTS pricing_handoff CASCADE;
DROP TABLE IF EXISTS security_record CASCADE;
DROP TABLE IF EXISTS invitation CASCADE;
DROP TABLE IF EXISTS vendor_copy CASCADE;
DROP TABLE IF EXISTS client_copy CASCADE;
DROP TABLE IF EXISTS post_bid_item CASCADE;
DROP TABLE IF EXISTS package CASCADE;
DROP TABLE IF EXISTS risk_profile CASCADE;
DROP TABLE IF EXISTS counterparty_response CASCADE;
DROP TABLE IF EXISTS decision_approval CASCADE;
DROP TABLE IF EXISTS decision_record CASCADE;
DROP TABLE IF EXISTS submission_package CASCADE;
DROP TABLE IF EXISTS submission_record CASCADE;
DROP TABLE IF EXISTS artifact CASCADE;
DROP TABLE IF EXISTS drafting_preference CASCADE;
DROP TABLE IF EXISTS participation_question CASCADE;
DROP TABLE IF EXISTS automation_run CASCADE;
DROP TABLE IF EXISTS gap CASCADE;
DROP TABLE IF EXISTS clarification_item CASCADE;
DROP TABLE IF EXISTS comment CASCADE;
DROP TABLE IF EXISTS review_outcome CASCADE;
DROP TABLE IF EXISTS generation_citation CASCADE;
DROP TABLE IF EXISTS content_version CASCADE;
DROP FUNCTION IF EXISTS content_version_guard();
DROP FUNCTION IF EXISTS document_version_guard() CASCADE;
DROP TABLE IF EXISTS scan_request CASCADE;
DROP TABLE IF EXISTS section_draft CASCADE;
DROP TABLE IF EXISTS section CASCADE;
DROP TABLE IF EXISTS deliverable CASCADE;
DROP TABLE IF EXISTS kti_version CASCADE;
DROP TABLE IF EXISTS document_version CASCADE;
DROP TABLE IF EXISTS terminal_failure CASCADE;
DROP TABLE IF EXISTS stage CASCADE;
DROP TABLE IF EXISTS stage_workflow_binding CASCADE;
DROP TABLE IF EXISTS handover_file_link CASCADE;
DROP TABLE IF EXISTS handover CASCADE;
DROP TABLE IF EXISTS tender CASCADE;
DROP TABLE IF EXISTS state_transition CASCADE;
DROP TABLE IF EXISTS tenant_departure CASCADE;
DROP TABLE IF EXISTS privacy_request CASCADE;
DROP TABLE IF EXISTS key_destruction CASCADE;
DROP TABLE IF EXISTS idempotency_key CASCADE;
DROP TABLE IF EXISTS integrity_check CASCADE;
DROP TABLE IF EXISTS chain_head CASCADE;
DROP TABLE IF EXISTS evidence_entry_text CASCADE;
DROP TABLE IF EXISTS evidence_log CASCADE;
DROP FUNCTION IF EXISTS enforce_move() CASCADE;
DROP FUNCTION IF EXISTS refuse_change() CASCADE;
DROP FUNCTION IF EXISTS touch_except() CASCADE;
DROP FUNCTION IF EXISTS touch_generated() CASCADE;
DROP FUNCTION IF EXISTS touch() CASCADE;
DROP TYPE IF EXISTS submission_package_state CASCADE;
DROP TYPE IF EXISTS compliance_statement CASCADE;
DROP TYPE IF EXISTS library_kind CASCADE;
DROP TYPE IF EXISTS security_status CASCADE;
DROP TYPE IF EXISTS security_kind CASCADE;
DROP TYPE IF EXISTS invitation_status CASCADE;
DROP TYPE IF EXISTS post_bid_kind CASCADE;
DROP TYPE IF EXISTS package_state CASCADE;
DROP TYPE IF EXISTS award_kind CASCADE;
DROP TYPE IF EXISTS response_kind CASCADE;
DROP TYPE IF EXISTS submission_channel CASCADE;
DROP TYPE IF EXISTS submission_kind CASCADE;
DROP TYPE IF EXISTS decision_state CASCADE;
DROP TYPE IF EXISTS decision_kind CASCADE;
DROP TYPE IF EXISTS artifact_state CASCADE;
DROP TYPE IF EXISTS participation_state CASCADE;
DROP TYPE IF EXISTS automation_end_reason CASCADE;
DROP TYPE IF EXISTS gap_resolution CASCADE;
DROP TYPE IF EXISTS gap_state CASCADE;
DROP TYPE IF EXISTS gap_source CASCADE;
DROP TYPE IF EXISTS clarification_impact CASCADE;
DROP TYPE IF EXISTS clarification_state CASCADE;
DROP TYPE IF EXISTS section_type CASCADE;
DROP TYPE IF EXISTS section_state CASCADE;
DROP TYPE IF EXISTS deliverable_state CASCADE;
DROP TYPE IF EXISTS eligibility CASCADE;
DROP TYPE IF EXISTS failure_resolution CASCADE;
DROP TYPE IF EXISTS document_deleted_reason CASCADE;
DROP TYPE IF EXISTS handover_rejection_reason CASCADE;
DROP TYPE IF EXISTS scan_target_kind CASCADE;
DROP TYPE IF EXISTS document_scan_state CASCADE;
DROP TYPE IF EXISTS archive_expansion_state CASCADE;
DROP TYPE IF EXISTS classification_source CASCADE;
DROP TYPE IF EXISTS ingest_state CASCADE;
DROP TYPE IF EXISTS handover_state CASCADE;
DROP TYPE IF EXISTS handover_sender_check CASCADE;
DROP TYPE IF EXISTS handover_mail_kind CASCADE;
DROP TYPE IF EXISTS handover_mail_kind_source CASCADE;
DROP TYPE IF EXISTS handover_hold_reason CASCADE;
DROP TYPE IF EXISTS handover_link_state CASCADE;
DROP TYPE IF EXISTS handover_link_reason CASCADE;
DROP TYPE IF EXISTS document_source CASCADE;
DROP TYPE IF EXISTS engine_posture CASCADE;
DROP TYPE IF EXISTS stage_state CASCADE;
DROP TYPE IF EXISTS stage_type CASCADE;
DROP TYPE IF EXISTS tender_state CASCADE;
DROP TYPE IF EXISTS tenant_departure_state CASCADE;
DROP TYPE IF EXISTS erasure_basis CASCADE;
DROP TYPE IF EXISTS privacy_contact_owner CASCADE;
DROP TYPE IF EXISTS privacy_subject_kind CASCADE;
DROP TYPE IF EXISTS privacy_request_state CASCADE;
DROP TYPE IF EXISTS privacy_request_kind CASCADE;
DROP TYPE IF EXISTS actor_kind CASCADE;
DROP TYPE IF EXISTS verification_result CASCADE;
DROP TYPE IF EXISTS integrity_kind CASCADE;
