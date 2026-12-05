# Fresh authentication (LLD §12.5): the four routes that take a binding
# decision refuse a sign-in older than FRESH_AUTH_MAX_AGE_SECONDS (900 s),
# one more than 60 s in the future, and a missing x-auth-time, before any
# Tender is read.
#
# POST /api/v1/tenders/{tender_id}/rejection
# POST /api/v1/tenders/{tender_id}/decisions
# POST /api/v1/tenders/{tender_id}/decisions/{decision_id}/approvals
# POST /api/v1/tenders/{tender_id}/deliverables/{deliverable_id}/approval

POST {{base_url}}/api/v1/tenders/{{newUuid}}/rejection
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{stale_auth_time}}
Idempotency-Key: {{newUuid}}
{"rationale": "Not our trade."}
HTTP 401
[Asserts]
jsonpath "$.errorCode" == "FRESH_AUTHENTICATION_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{newUuid}}/rejection
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
Idempotency-Key: {{newUuid}}
{"rationale": "Not our trade."}
HTTP 401
[Asserts]
jsonpath "$.errorCode" == "FRESH_AUTHENTICATION_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{newUuid}}/rejection
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{future_auth_time}}
Idempotency-Key: {{newUuid}}
{"rationale": "Not our trade."}
HTTP 401
[Asserts]
jsonpath "$.errorCode" == "FRESH_AUTHENTICATION_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{newUuid}}/rejection
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: not-a-time
Idempotency-Key: {{newUuid}}
{"rationale": "Not our trade."}
HTTP 401
[Asserts]
jsonpath "$.errorCode" == "FRESH_AUTHENTICATION_REQUIRED"

# A fresh sign-in passes the check and reaches the Tender read.
POST {{base_url}}/api/v1/tenders/{{newUuid}}/rejection
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"rationale": "Not our trade."}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{newUuid}}/decisions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{stale_auth_time}}
Idempotency-Key: {{newUuid}}
{"kind": "bid", "outcome": "bid", "rationale": "Strong fit."}
HTTP 401
[Asserts]
jsonpath "$.errorCode" == "FRESH_AUTHENTICATION_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{newUuid}}/decisions/{{newUuid}}/approvals
x-tenant-id: {{tenant}}
x-user-id: {{eng_approver}}
x-departments: {{dept_eng}}:approver
x-auth-time: {{stale_auth_time}}
Idempotency-Key: {{newUuid}}
{"record_version": 1}
HTTP 401
[Asserts]
jsonpath "$.errorCode" == "FRESH_AUTHENTICATION_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{newUuid}}/deliverables/{{newUuid}}/approval
x-tenant-id: {{tenant}}
x-user-id: {{eng_approver}}
x-departments: {{dept_eng}}:approver
x-auth-time: {{stale_auth_time}}
Idempotency-Key: {{newUuid}}
{"record_version": 1}
HTTP 401
[Asserts]
jsonpath "$.errorCode" == "FRESH_AUTHENTICATION_REQUIRED"

# A route that takes no binding decision ignores the sign-in time.
GET {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{stale_auth_time}}
HTTP 200
