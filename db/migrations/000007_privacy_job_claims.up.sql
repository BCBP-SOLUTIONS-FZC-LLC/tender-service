-- 000007_privacy_job_claims: the erasure job runs under the retention purge role (LLD §19.4 step 2) and takes its requests
-- with the claim function, and the subject access job removes expired exports across tenants with a claim of its own
-- (LLD §19.5 step 9). Expand-only: a grant and a new function.
SET lock_timeout = '5s';

GRANT EXECUTE ON FUNCTION claim_privacy_requests(privacy_request_kind, int, interval) TO tender_purge;

CREATE FUNCTION claim_expired_privacy_exports(p_limit int)
RETURNS TABLE (tenant_id uuid, request_id uuid)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = public, pg_temp AS $$
  SELECT r.tenant_id, r.id FROM privacy_request r
  WHERE r.state = 'completed' AND r.export_object_key IS NOT NULL AND r.export_expires_at <= now()
  ORDER BY r.export_expires_at
  LIMIT p_limit;
$$;
ALTER FUNCTION claim_expired_privacy_exports(int) OWNER TO tender_system;
REVOKE ALL ON FUNCTION claim_expired_privacy_exports(int) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION claim_expired_privacy_exports(int) TO tender_loop;
