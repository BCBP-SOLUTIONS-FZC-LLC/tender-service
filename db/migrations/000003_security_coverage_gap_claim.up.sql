-- 000003_security_coverage_gap_claim: the coverage-gap claim measures a bid bond against the Tender's offer validity
-- end and any other security against its own required end, with no gap when it has none (LLD §7.6.3, §7.6.4 step 4).
-- Expand-only: the function keeps its signature, owner and grants.
SET lock_timeout = '5s';

CREATE OR REPLACE FUNCTION claim_security_coverage_gaps(p_after_tenant uuid, p_after_id uuid, p_limit int)
RETURNS TABLE (tenant_id uuid, security_record_id uuid)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = public, pg_temp AS $$
  SELECT x.tenant_id, x.id FROM security_record x
  JOIN tender t ON t.tenant_id = x.tenant_id AND t.id = x.tender_id
  WHERE x.valid_until IS NOT NULL AND t.terminal_at IS NULL
    AND x.status IN ('received', 'submitted', 'extension_requested', 'extended')
    AND x.valid_until < CASE WHEN x.kind = 'bid_bond' THEN (t.offer_valid_until AT TIME ZONE 'UTC')::date
                             ELSE x.required_until END
    AND (p_after_tenant IS NULL OR (x.tenant_id, x.id) > (p_after_tenant, p_after_id))
  ORDER BY x.tenant_id, x.id
  LIMIT p_limit;
$$;
