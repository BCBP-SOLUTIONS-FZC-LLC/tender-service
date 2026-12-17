-- 000011_business_requirements: the schema of the business's response of 9 December 2026 (LLD 0.35).
SET lock_timeout = '5s';

-- The Document Intake Service scans every file before it delivers it, so no version holds a verdict (§7.2.22).
ALTER TABLE document_version DROP COLUMN malware_scan_verdict;

-- The company's finance-approved rates into its base currency, one per currency (§2.18.9).
ALTER TABLE tenant_settings ADD COLUMN exchange_rates jsonb NOT NULL DEFAULT '[]';
