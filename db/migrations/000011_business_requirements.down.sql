-- 000011_business_requirements: reverses the up migration.
SET lock_timeout = '5s';

ALTER TABLE deliverable DROP COLUMN due_at, DROP COLUMN owner_user_id;

ALTER TABLE artifact DROP COLUMN two_person_rule_waiver_id;

ALTER TABLE tender_outcome DROP COLUMN withdrawn_by, DROP COLUMN bid_cost_by_category;

ALTER TABLE tenant_settings DROP COLUMN exchange_rates;

ALTER TABLE document_version ADD COLUMN malware_scan_verdict text,
  ADD CHECK (malware_scan_verdict IS NULL OR (handover_id IS NOT NULL AND malware_scan_verdict IN ('clean','not_scanned')));
