# The two internal routes, called by mesh workloads as the system user.
# GET /api/v1/internal/tenants/{tenant_id}/tenders/{tender_id}/exists
# POST /api/v1/internal/tenants/{tenant_id}/restrictions:republish

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"title": "Bridge works"}
HTTP 201
[Captures]
tender_id: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/acceptance
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{}
HTTP 200

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenders/{{tender_id}}/exists
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: {{xfcc_delegation}}
HTTP 200
[Asserts]
jsonpath "$.exists" == true
jsonpath "$.live" == true

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenders/{{newUuid}}/exists
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: {{xfcc_delegation}}
HTTP 200
[Asserts]
jsonpath "$.exists" == false
jsonpath "$.live" == false

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenders/not-a-uuid/exists
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: {{xfcc_delegation}}
HTTP 200
[Asserts]
jsonpath "$.exists" == false

# Another workload, a person, a path tenant that differs and a missing role are refused.
GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenders/{{tender_id}}/exists
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: {{xfcc_operator}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "CALLER_NOT_ADMITTED"

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenders/{{tender_id}}/exists
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "CALLER_NOT_ADMITTED"

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenders/{{tender_id}}/exists
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-forwarded-client-cert: {{xfcc_delegation}}
HTTP 401
[Asserts]
jsonpath "$.errorCode" == "IDENTITY_MISSING"

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenders/{{tender_id}}/exists
x-tenant-id: {{other_tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: {{xfcc_delegation}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "TENANT_PATH_MISMATCH"

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenders/{{tender_id}}/exists
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: tender_admin
x-forwarded-client-cert: {{xfcc_delegation}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

# The operator republishes the restriction of every restricted Tender; the
# run's other tenant has none.
POST {{base_url}}/api/v1/internal/tenants/{{other_tenant}}/restrictions:republish
x-tenant-id: {{other_tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: {{xfcc_operator}}
HTTP 202
[Asserts]
jsonpath "$.tender_count" == 0

# Once a Tender of the tenant is restricted, it is announced again.
PUT {{base_url}}/api/v1/tenders/{{tender_id}}/restriction
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"retained_grants": []}
HTTP 200
[Asserts]
jsonpath "$.tender.restricted" == true

POST {{base_url}}/api/v1/internal/tenants/{{tenant}}/restrictions:republish
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: {{xfcc_operator}}
HTTP 202
[Asserts]
jsonpath "$.tender_count" >= 1

POST {{base_url}}/api/v1/internal/tenants/{{other_tenant}}/restrictions:republish
x-tenant-id: {{other_tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: {{xfcc_delegation}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "CALLER_NOT_ADMITTED"

POST {{base_url}}/api/v1/internal/tenants/{{other_tenant}}/restrictions:republish
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: {{xfcc_operator}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "TENANT_PATH_MISMATCH"
