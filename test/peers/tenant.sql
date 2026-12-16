-- One active tenant in Org & Membership, with the scenario departments; the closed unit is inactive.
INSERT INTO tenants (id, slug, name, plan, status, subscription_started_at)
VALUES (:'tenant', 'scenario-' || :'tenant', 'Scenario tenant', 'enterprise', 'active', now())
ON CONFLICT (id) DO NOTHING;

INSERT INTO tenant_departments (tenant_id, department_id, is_active)
SELECT :'tenant', d::uuid, d <> '0198c0a2-0000-7000-8000-0000000000d9'
FROM unnest(ARRAY['0198c0a2-0000-7000-8000-0000000000b1', '0198c0a2-0000-7000-8000-0000000000b2',
                  '0198c0a2-0000-7000-8000-0000000000b3', '0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7a10',
                  '0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7a11', '0198c0a2-0000-7000-8000-0000000000d9']) AS d
ON CONFLICT DO NOTHING;
