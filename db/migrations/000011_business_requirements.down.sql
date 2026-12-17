-- 000011_business_requirements: reverses the up migration.
SET lock_timeout = '5s';

ALTER TABLE tenant_settings DROP COLUMN exchange_rates;

ALTER TABLE document_version ADD COLUMN malware_scan_verdict text,
  ADD CHECK (malware_scan_verdict IS NULL OR (handover_id IS NOT NULL AND malware_scan_verdict IN ('clean','not_scanned')));
