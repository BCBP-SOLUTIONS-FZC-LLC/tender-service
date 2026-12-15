-- 000006_tenant_export: reverses the up migration.
SET lock_timeout = '5s';

DROP TRIGGER IF EXISTS tenant_departure_touch ON tenant_departure;
CREATE TRIGGER tenant_departure_touch BEFORE UPDATE ON tenant_departure FOR EACH ROW WHEN (OLD.* IS DISTINCT FROM NEW.*) EXECUTE FUNCTION touch();
DELETE FROM state_transition WHERE machine = 'tenant_departure' AND from_state = 'closed' AND to_state = 'destroying';
DROP INDEX IF EXISTS tenant_departure_export_idx;
ALTER TABLE tenant_departure
  DROP CONSTRAINT IF EXISTS tenant_departure_export_parts_check,
  DROP COLUMN IF EXISTS export_link_protected,
  DROP COLUMN IF EXISTS last_attempt_at,
  DROP COLUMN IF EXISTS export_manifest_sha256,
  DROP COLUMN IF EXISTS export_parts;
