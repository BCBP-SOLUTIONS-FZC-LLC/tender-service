# Risk Profile. A version is computed from Key Tender Information, which only
# an extraction completion writes; the blackbox stack runs no extraction, so the
# routes answer a Tender with no profile and no key information.
#
# GET  /api/v1/tenders/{tender_id}/risk-profile
# GET  /api/v1/tenders/{tender_id}/risk-profile/versions
# POST /api/v1/tenders/{tender_id}/risk-profile/recompute

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"title": "Sealing risk"}
HTTP 201
[Captures]
tender_id: jsonpath "$.id"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "RISK_PROFILE_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile?version=1
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "RISK_PROFILE_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile?version=x
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/risk-profile
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile/versions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 0

GET {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile/versions?cursor=@@
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "INVALID_CURSOR"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/risk-profile/versions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# A person with no standing sees no Tender.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile/versions
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# The recompute takes no body; the route reads one, so it asks for the JSON media type.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile/recompute
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Content-Type: application/json
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile/recompute
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"force": true}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile/recompute
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
Content-Type: application/json
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "NO_KEY_INFORMATION"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile/recompute
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "NO_KEY_INFORMATION"

POST {{base_url}}/api/v1/tenders/{{newUuid}}/risk-profile/recompute
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"
