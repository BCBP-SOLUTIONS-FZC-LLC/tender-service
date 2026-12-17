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

-- One preparator of the engineering department, whom the scenarios name as a Deliverable's owner.
WITH member AS (
  INSERT INTO tenant_memberships (tenant_id, user_id)
  SELECT :'tenant', '00000000-0000-4000-8000-00000000d001'
  WHERE NOT EXISTS (SELECT 1 FROM tenant_memberships WHERE tenant_id = :'tenant' AND user_id = '00000000-0000-4000-8000-00000000d001')
  RETURNING id, tenant_id, user_id
)
INSERT INTO dept_memberships (tenant_id, user_id, tenant_membership_id, department_id, role_level, granted_by)
SELECT tenant_id, user_id, id, '0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7a10', 'preparator', user_id FROM member;
