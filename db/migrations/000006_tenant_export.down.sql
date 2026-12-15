-- 000006_tenant_export: reverses the up migration.
SET lock_timeout = '5s';

DELETE FROM state_transition WHERE machine = 'tenant_departure' AND from_state = 'closed' AND to_state = 'destroying';
DROP INDEX IF EXISTS tenant_departure_export_idx;
ALTER TABLE tenant_departure
  DROP CONSTRAINT IF EXISTS tenant_departure_export_parts_check,
  DROP COLUMN IF EXISTS export_manifest_sha256,
  DROP COLUMN IF EXISTS export_parts;
