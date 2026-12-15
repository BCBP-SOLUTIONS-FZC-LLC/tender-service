-- 000006_tenant_export: the departure record keeps the files of a built export and its manifest hash (LLD §3.9, §19.6 export
-- steps 5 to 7), the public export download finds the record by export id (§5.2.1.14.3), and a tenant that continued
-- after its window closed can still be purged (§19.6, a TenantMembershipsPurged on a closed record). Expand-only.
SET lock_timeout = '5s';

ALTER TABLE tenant_departure
  ADD COLUMN export_parts jsonb,
  ADD COLUMN export_manifest_sha256 text,
  ADD CONSTRAINT tenant_departure_export_parts_check CHECK (export_ready_at IS NULL OR (export_parts IS NOT NULL AND export_manifest_sha256 IS NOT NULL));

CREATE UNIQUE INDEX tenant_departure_export_idx ON tenant_departure (export_id) WHERE export_id IS NOT NULL;

INSERT INTO state_transition (machine, from_state, to_state) VALUES ('tenant_departure', 'closed', 'destroying')
ON CONFLICT DO NOTHING;
