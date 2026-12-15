-- 000007_privacy_job_claims: reverses the up migration.
SET lock_timeout = '5s';

DROP FUNCTION IF EXISTS claim_expired_privacy_exports(int);
REVOKE EXECUTE ON FUNCTION claim_privacy_requests(privacy_request_kind, int, interval) FROM tender_purge;
