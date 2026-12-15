-- 000005_privacy_job_claims: reverses the up migration.
SET lock_timeout = '5s';

DROP INDEX IF EXISTS privacy_request_export_expiry_idx;
CREATE INDEX privacy_request_export_expiry_idx ON privacy_request (tenant_id, export_expires_at) WHERE state = 'completed' AND export_object_key IS NOT NULL;
DROP INDEX IF EXISTS clarification_item_author_idx;
ALTER TABLE clarification_item DROP COLUMN IF EXISTS authored_by_subject_id;
DROP FUNCTION IF EXISTS claim_expired_privacy_exports(int);
REVOKE EXECUTE ON FUNCTION claim_privacy_requests(privacy_request_kind, int, interval) FROM tender_purge;
