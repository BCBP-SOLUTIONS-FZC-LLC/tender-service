# Identity header refusals on the user and internal chains (LLD §12.4, §12.9).
#
# GET  /api/v1/tenders
# POST /api/v1/tenders
# GET  /api/v1/internal/tenants/{tenant_id}/tenders/{tender_id}/exists

# A user route needs one x-tenant-id and one x-user-id, each a UUID.
GET {{base_url}}/api/v1/tenders
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 401
[Asserts]
jsonpath "$.errorCode" == "IDENTITY_MISSING"

GET {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-tenant-roles: tender_admin
HTTP 401
[Asserts]
jsonpath "$.errorCode" == "IDENTITY_MISSING"

GET {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: not-a-uuid
x-tenant-roles: tender_admin
HTTP 401
[Asserts]
jsonpath "$.errorCode" == "IDENTITY_MISSING"

GET {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 401
[Asserts]
jsonpath "$.errorCode" == "IDENTITY_MISSING"

# A UUID without its hyphens is no identity.
GET {{base_url}}/api/v1/tenders
x-tenant-id: 00000000000000000000000000000001
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 401
[Asserts]
jsonpath "$.errorCode" == "IDENTITY_MISSING"

# More than 64 roles is outside the header bounds.
GET {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,r,tender_admin
HTTP 401
[Asserts]
jsonpath "$.errorCode" == "IDENTITY_MISSING"

# A read-only tenant reads but writes nothing.
GET {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-feature-flags: read_only
HTTP 200

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-feature-flags: read_only
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"title": "Refused while read-only"}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "TENANT_READ_ONLY"

# The internal chain admits only the system user from an admitted mesh caller,
# for the tenant of the path.
GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenders/{{newUuid}}/exists
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: iam-system
x-forwarded-client-cert: {{xfcc_delegation}}
HTTP 401
[Asserts]
jsonpath "$.errorCode" == "IDENTITY_MISSING"

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenders/{{newUuid}}/exists
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "CALLER_NOT_ADMITTED"

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenders/{{newUuid}}/exists
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: {{xfcc_gateway}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "CALLER_NOT_ADMITTED"

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenders/{{newUuid}}/exists
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-forwarded-client-cert: {{xfcc_delegation}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

GET {{base_url}}/api/v1/internal/tenants/{{other_tenant}}/tenders/{{newUuid}}/exists
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: {{xfcc_delegation}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "TENANT_PATH_MISMATCH"
