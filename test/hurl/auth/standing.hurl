# Standing on a Tender (LLD §7.1.0, §12.5, §12.6): broad roles, Tender BD
# membership, working departments, and on a restricted Tender the grants alone.
# The Tender ACL stub grants view to {{grant_view_user}}, edit to
# {{grant_edit_user}} and approve to {{grant_approve_user}} on every Tender.
#
# POST  /api/v1/tenders
# GET   /api/v1/tenders/{tender_id}
# PATCH /api/v1/tenders/{tender_id}
# GET   /api/v1/tenders
# PUT   /api/v1/tenders/{tender_id}/restriction
# GET   /api/v1/tenders/{tender_id}/access-grants

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"title": "Standing boundaries"}
HTTP 201
[Captures]
tender_id: jsonpath "$.id"

# Unrestricted: a person with no role, department or grant does not see it,
# and its absence reads as a Tender that does not exist.
GET {{base_url}}/api/v1/tenders/{{tender_id}}
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# Another tenant's caller never sees it either.
GET {{base_url}}/api/v1/tenders/{{tender_id}}
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# A Tender BD member and a tenant admin have broad standing.
GET {{base_url}}/api/v1/tenders/{{tender_id}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.id" == "{{tender_id}}"
[Captures]
rv: jsonpath "$.record_version"

GET {{base_url}}/api/v1/tenders/{{tender_id}}
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-tenant-roles: tenant_admin
x-auth-time: {{auth_time}}
HTTP 200

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
x-auth-time: {{auth_time}}
{"record_version": {{rv}}, "sector": "roads"}
HTTP 200
[Asserts]
jsonpath "$.sector" == "roads"
[Captures]
rv: jsonpath "$.record_version"

# A grant gives no standing on an unrestricted Tender.
GET {{base_url}}/api/v1/tenders/{{tender_id}}
x-tenant-id: {{tenant}}
x-user-id: {{grant_edit_user}}
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# The restriction is a Tender Admin's to set.
PUT {{base_url}}/api/v1/tenders/{{tender_id}}/restriction
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:approver
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"retained_grants": []}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/restriction
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"retained_grants": [{"user_id": "{{grant_edit_user}}", "access_level": "edit", "reason": "prices the works"}]}
HTTP 200
[Asserts]
jsonpath "$.tender.restricted" == true

# Restricted: broad standing no longer counts; only a grant does.
GET {{base_url}}/api/v1/tenders/{{tender_id}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:approver
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# A view grant reads. An edit needs the role and an edit grant: a Tender BD
# member holding a view grant is refused for the grant's level.
GET {{base_url}}/api/v1/tenders/{{tender_id}}
x-tenant-id: {{tenant}}
x-user-id: {{grant_view_user}}
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.restricted" == true
[Captures]
rv: jsonpath "$.record_version"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}
x-tenant-id: {{tenant}}
x-user-id: {{grant_view_user}}
x-auth-time: {{auth_time}}
{"record_version": {{rv}}, "region": "north"}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}
x-tenant-id: {{tenant}}
x-user-id: {{grant_view_user}}
x-departments: {{dept_bd}}:preparator
x-auth-time: {{auth_time}}
{"record_version": {{rv}}, "region": "north"}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "GRANT_LEVEL_INSUFFICIENT"

# An edit grant edits.
PATCH {{base_url}}/api/v1/tenders/{{tender_id}}
x-tenant-id: {{tenant}}
x-user-id: {{grant_edit_user}}
x-departments: {{dept_bd}}:preparator
x-auth-time: {{auth_time}}
{"record_version": {{rv}}, "region": "north"}
HTTP 200
[Asserts]
jsonpath "$.region" == "north"

# The list shows a restricted Tender only to its grantees.
GET {{base_url}}/api/v1/tenders?q=Standing
x-tenant-id: {{tenant}}
x-user-id: {{grant_view_user}}
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items[*].id" contains "{{tender_id}}"

GET {{base_url}}/api/v1/tenders?q=Standing
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:approver
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items[*].id" not contains "{{tender_id}}"

# The grant list is a Tender Admin's read, and a grant holder's standing
# does not open it.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/access-grants
x-tenant-id: {{tenant}}
x-user-id: {{grant_approve_user}}
x-auth-time: {{auth_time}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"
