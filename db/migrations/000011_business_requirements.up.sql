-- 000011_business_requirements: the schema of the business's response of 9 December 2026 (LLD 0.35).
SET lock_timeout = '5s';

-- The Document Intake Service scans every file before it delivers it, so no version holds a verdict (§7.2.22).
ALTER TABLE document_version DROP COLUMN malware_scan_verdict;

-- The company's finance-approved rates into its base currency, one per currency (§2.18.9).
ALTER TABLE tenant_settings ADD COLUMN exchange_rates jsonb NOT NULL DEFAULT '[]';

-- The outcome record keeps the bid cost by category and the party that withdrew, for the reports (§7.6.12).
ALTER TABLE tender_outcome
  ADD COLUMN bid_cost_by_category jsonb NOT NULL DEFAULT '{}',
  ADD COLUMN withdrawn_by text,
  ADD CONSTRAINT tender_outcome_withdrawn_by_check
    CHECK ((final_state = 'withdrawn') = (withdrawn_by IS NOT NULL) AND (withdrawn_by IS NULL OR withdrawn_by IN ('company', 'counterparty')));

-- An approval made while the two-person rule is off names the waiver that holds the reason (§2.10.1).
ALTER TABLE artifact ADD COLUMN two_person_rule_waiver_id uuid REFERENCES two_person_rule_waiver(id) ON DELETE RESTRICT;

-- The person responsible for a Deliverable and the date it is due (§2.9.2).
ALTER TABLE deliverable ADD COLUMN owner_user_id uuid, ADD COLUMN due_at timestamptz;
CREATE INDEX deliverable_owner_idx ON deliverable (tenant_id, owner_user_id) WHERE owner_user_id IS NOT NULL;
