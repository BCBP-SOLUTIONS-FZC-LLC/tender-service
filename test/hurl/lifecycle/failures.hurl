# Terminal failures. A failure row is written only after a background
# operation exhausts its retries (24 engine attempts for a Stage start), which
# no route reaches, so the reads cover the empty list and the item routes
# cover their refusals.
# GET /api/v1/terminal-failures
# GET /api/v1/terminal-failures/{failure_id}
# POST /api/v1/terminal-failures/{failure_id}/replay
# POST /api/v1/terminal-failures/{failure_id}/dismiss

GET {{base_url}}/api/v1/terminal-failures
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 0

GET {{base_url}}/api/v1/terminal-failures?state=all&limit=10
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 0

GET {{base_url}}/api/v1/terminal-failures
x-tenant-id: {{other_tenant}}
x-user-id: {{plain_user}}
x-auth-time: {{auth_time}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

GET {{base_url}}/api/v1/terminal-failures?state=pending
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/terminal-failures?tender_id=x
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/terminal-failures?limit=0
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/terminal-failures?cursor=@@
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "INVALID_CURSOR"

GET {{base_url}}/api/v1/terminal-failures/{{newUuid}}
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TERMINAL_FAILURE_NOT_FOUND"

GET {{base_url}}/api/v1/terminal-failures/not-a-uuid
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TERMINAL_FAILURE_NOT_FOUND"

POST {{base_url}}/api/v1/terminal-failures/{{newUuid}}/replay
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
{}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/terminal-failures/{{newUuid}}/replay
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"note": ""}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/terminal-failures/{{newUuid}}/replay
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"note": "binding fixed"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TERMINAL_FAILURE_NOT_FOUND"

POST {{base_url}}/api/v1/terminal-failures/{{newUuid}}/dismiss
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
{}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/terminal-failures/not-a-uuid/dismiss
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TERMINAL_FAILURE_NOT_FOUND"

POST {{base_url}}/api/v1/terminal-failures/{{newUuid}}/dismiss
x-tenant-id: {{other_tenant}}
x-user-id: {{plain_user}}
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"
