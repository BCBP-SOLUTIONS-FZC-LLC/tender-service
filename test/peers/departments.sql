-- The catalogue seeds its system departments with random ids; the scenarios name fixed ones. Run once
-- per stack, before any tenant has departments and before either service has cached a list.
UPDATE departments SET id = v.id::uuid
FROM (VALUES ('TENDER_BD', '0198c0a2-0000-7000-8000-0000000000b1'),
             ('PROCUREMENT', '0198c0a2-0000-7000-8000-0000000000b2'),
             ('CONTRACTS', '0198c0a2-0000-7000-8000-0000000000b3'),
             ('ENGINEERING', '0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7a10'),
             ('FINANCE', '0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7a11')) AS v(code, id)
WHERE departments.code = v.code AND departments.id <> v.id::uuid;

INSERT INTO departments (id, code, name)
VALUES ('0198c0a2-0000-7000-8000-0000000000d9', 'CLOSED_UNIT', 'Closed unit')
ON CONFLICT DO NOTHING;
