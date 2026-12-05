# Department sharing, restriction and access grants.
# GET /api/v1/tenders/{tender_id}/departments
# PUT /api/v1/tenders/{tender_id}/shared-departments/{department_id}
# DELETE /api/v1/tenders/{tender_id}/shared-departments/{department_id}
# GET /api/v1/tenders/{tender_id}/restriction
# PUT /api/v1/tenders/{tender_id}/restriction
# GET /api/v1/tenders/{tender_id}/access-grants
# POST /api/v1/tenders/{tender_id}/access-grants
# DELETE /api/v1/tenders/{tender_id}/access-grants/{user_id}
#
# The Tender ACL stub lists no grant on any Tender, so a revoke is covered by
# its GRANT_NOT_FOUND answer; a successful revoke needs a grant in the list.

GET {{base_url}}/healthz
HTTP 200
[Captures]
restrict_key: header "X-Request-Id"

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Bridge works"}
HTTP 201
[Captures]
tender_id: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/acceptance
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{}
HTTP 200

GET {{base_url}}/api/v1/tenders/{{tender_id}}/departments
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Captures]
dept_version: jsonpath "$.version"
[Asserts]
jsonpath "$.items" count == 0

GET {{base_url}}/api/v1/tenders/not-a-uuid/departments
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/shared-departments/{{dept_eng}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].department_id" == "{{dept_eng}}"
jsonpath "$.items[0].name" == "Engineering"
jsonpath "$.items[0].relation" == "shared"
jsonpath "$.version" > {{dept_version}}

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/shared-departments/{{dept_inactive}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "DEPARTMENT_NOT_ACTIVE"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/shared-departments/not-a-uuid
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "DEPARTMENT_NOT_ACTIVE"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/shared-departments/{{dept_fin}}
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-auth-time: {{newDate}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

DELETE {{base_url}}/api/v1/tenders/{{tender_id}}/shared-departments/not-a-uuid
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "DEPARTMENT_NOT_ACTIVE"

# A person in the shared department reads the Tender.
GET {{base_url}}/api/v1/tenders/{{tender_id}}
x-tenant-id: {{tenant}}
x-user-id: {{eng_preparator}}
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
HTTP 200

GET {{base_url}}/api/v1/tenders/{{tender_id}}/restriction
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.restricted" == false
jsonpath "$.shared_departments" count == 1

# The sharing ends; the department list is empty again.
DELETE {{base_url}}/api/v1/tenders/{{tender_id}}/shared-departments/{{dept_eng}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 0

GET {{base_url}}/api/v1/tenders/{{tender_id}}/restriction
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.shared_departments" count == 0
jsonpath "$.open_step_holders" count == 0
jsonpath "$.open_step_holders_complete" == true

GET {{base_url}}/api/v1/tenders/not-a-uuid/restriction
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# An unrestricted Tender holds no grants.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/access-grants
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 0

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/restriction
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/restriction
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"retained_grants": [{"user_id": "{{grant_edit_user}}"}]}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/restriction
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"retained_grants": [{"user_id": "{{grant_edit_user}}", "access_level": "edit", "reason": ""}]}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/restriction
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{restrict_key}}
{"retained_grants": [{"user_id": "{{grant_edit_user}}", "access_level": "edit", "reason": "prices the works"}]}
HTTP 200
[Asserts]
jsonpath "$.tender.restricted" == true
jsonpath "$.grants" count == 1
jsonpath "$.grants[0].status" == "granted"
jsonpath "$.holders_without_grant" count == 0

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/restriction
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{restrict_key}}
{"retained_grants": [{"user_id": "{{grant_edit_user}}", "access_level": "edit", "reason": "prices the works"}]}
HTTP 200
[Asserts]
# A replay reads each outcome back from the ACL's grant list, which the stub
# keeps empty, so the status read back is not asserted.
jsonpath "$.tender.restricted" == true
jsonpath "$.grants[0].user_id" == "{{grant_edit_user}}"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/restriction
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.restricted" == true

# A restricted Tender is seen only with a grant: a department member without
# one gets not found, the view grantee reads it.
GET {{base_url}}/api/v1/tenders/{{tender_id}}
x-tenant-id: {{tenant}}
x-user-id: {{eng_preparator}}
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}
x-tenant-id: {{tenant}}
x-user-id: {{grant_view_user}}
x-auth-time: {{newDate}}
HTTP 200

GET {{base_url}}/api/v1/tenders/{{tender_id}}/access-grants
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" exists

GET {{base_url}}/api/v1/tenders/{{tender_id}}/access-grants?cursor=@@
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "INVALID_CURSOR"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/access-grants?limit=0
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/tenders/not-a-uuid/access-grants
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/access-grants
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/access-grants
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"user_id": "{{grant_view_user}}", "access_level": "owner"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/access-grants
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"user_id": "{{grant_view_user}}", "access_level": "view"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/access-grants
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"user_id": "{{grantee_inactive}}", "access_level": "view"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "GRANTEE_NOT_ACTIVE_MEMBER"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/access-grants
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"user_id": "{{grant_view_user}}", "access_level": "view", "reason": "reads the offer"}
HTTP 201
[Asserts]
jsonpath "$.user_id" == "{{grant_view_user}}"
jsonpath "$.access_level" == "view"
jsonpath "$.granted_by" == "{{admin_user}}"

DELETE {{base_url}}/api/v1/tenders/{{tender_id}}/access-grants/{{grant_view_user}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

DELETE {{base_url}}/api/v1/tenders/{{tender_id}}/access-grants/not-a-uuid
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "GRANT_NOT_FOUND"

DELETE {{base_url}}/api/v1/tenders/not-a-uuid/access-grants/{{grant_view_user}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

DELETE {{base_url}}/api/v1/tenders/{{tender_id}}/access-grants/{{grant_view_user}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "GRANT_NOT_FOUND"

# The ACL lists the view grant on this Tender alone, through a mapping this
# file adds to WireMock and removes after the revoke.
POST {{wiremock_url}}/__admin/mappings
{
  "priority": 1,
  "request": { "method": "GET", "urlPath": "/tender-acl/api/v1/tenants/{{tenant}}/tenders/{{tender_id}}/acl" },
  "response": {
    "status": 200,
    "headers": { "Content-Type": "application/json" },
    "jsonBody": {
      "entries": [ {
        "user_id": "{{grant_view_user}}", "access_level": "view", "expires_at": null, "reason": "reads the offer",
        "granted_by": "{{admin_user}}", "created_at": "2026-01-01T00:00:00Z", "record_version": 3
      } ],
      "has_more": false
    }
  }
}
HTTP 201
[Captures]
grant_mapping: jsonpath "$.id"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/access-grants
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].user_id" == "{{grant_view_user}}"

DELETE {{base_url}}/api/v1/tenders/{{tender_id}}/access-grants/{{grant_view_user}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
HTTP 204

DELETE {{wiremock_url}}/__admin/mappings/{{grant_mapping}}
HTTP 200

# A grant holds on its own Tender only. The ACL grants the run's scoped grantee
# view on this Tender alone, through a mapping keyed by the Tender id; on a
# second restricted Tender the same person has no grant and sees nothing.
POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Bridge works, second lot"}
HTTP 201
[Captures]
other_tender_id: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{other_tender_id}}/acceptance
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{}
HTTP 200

PUT {{base_url}}/api/v1/tenders/{{other_tender_id}}/restriction
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"retained_grants": []}
HTTP 200
[Asserts]
jsonpath "$.tender.restricted" == true

POST {{wiremock_url}}/__admin/mappings
{
  "priority": 1,
  "request": { "method": "GET", "urlPath": "/tender-acl/internal/tenants/{{tenant}}/tenders/{{tender_id}}/acl/{{scoped_grantee}}" },
  "response": {
    "status": 200,
    "headers": { "Content-Type": "application/json" },
    "jsonBody": { "has_access": true, "access_level": "view", "expires_at": null }
  }
}
HTTP 201
[Captures]
scoped_mapping: jsonpath "$.id"

GET {{base_url}}/api/v1/tenders/{{tender_id}}
x-tenant-id: {{tenant}}
x-user-id: {{scoped_grantee}}
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.id" == "{{tender_id}}"

GET {{base_url}}/api/v1/tenders/{{other_tender_id}}
x-tenant-id: {{tenant}}
x-user-id: {{scoped_grantee}}
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

DELETE {{wiremock_url}}/__admin/mappings/{{scoped_mapping}}
HTTP 200
