# The destruction register read the Company Records Service makes after a
# restore of its own database, to find the tenants that left after its restore
# point and delete their records again.
# Release phase 2: run.sh globs this folder, as DeployedPhase is 2.
#
# GET /api/v1/internal/key-destructions
#
# The route belongs to no tenant: no request here sends x-tenant-id. The
# Company Records caller identity is not a run.sh variable, so its header is
# written out. No tenant of a run departs, so a page is judged by its shape.

# A page with its snapshot time; a time far ahead lists nothing.
GET {{base_url}}/api/v1/internal/key-destructions?changed_after=2999-01-01T00:00:00Z
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/company-records
HTTP 200
[Asserts]
jsonpath "$.as_of" isIsoDate
jsonpath "$.items" count == 0
jsonpath "$.next_cursor" == null

# A page of the whole register, at most the limit.
GET {{base_url}}/api/v1/internal/key-destructions?changed_after=2000-01-01T00:00:00Z&limit=500
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/company-records
HTTP 200
[Asserts]
jsonpath "$.items" count <= 500

# changed_after is required and limit is bounded; both are named.
GET {{base_url}}/api/v1/internal/key-destructions?limit=0
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/company-records
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"
body contains "changed_after"
body contains "limit"

# A cursor not in the form of next_cursor.
GET {{base_url}}/api/v1/internal/key-destructions?changed_after=2000-01-01T00:00:00Z&cursor=!!
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/company-records
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "INVALID_CURSOR"

# Another workload is not admitted.
GET {{base_url}}/api/v1/internal/key-destructions?changed_after=2000-01-01T00:00:00Z
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/tender-reporting
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "CALLER_NOT_ADMITTED"

# The system role is required.
GET {{base_url}}/api/v1/internal/key-destructions?changed_after=2000-01-01T00:00:00Z
x-user-id: iam-system
x-tenant-roles: tender_admin
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/company-records
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

# A request without x-user-id has no identity.
GET {{base_url}}/api/v1/internal/key-destructions?changed_after=2000-01-01T00:00:00Z
x-tenant-roles: iam-system
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/company-records
HTTP 401
[Asserts]
jsonpath "$.errorCode" == "IDENTITY_MISSING"
