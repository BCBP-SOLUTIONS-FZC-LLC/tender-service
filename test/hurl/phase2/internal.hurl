# The reporting export, called by the Tender Reporting Service as the system
# user to rebuild its read model.
# Release phase 2: run.sh globs this folder, as DeployedPhase is 2.
#
# GET /api/v1/internal/tenants/{tenant_id}/reporting-export
#
# The Tender Reporting caller identity is not a run.sh variable, so its header
# is written out. The tenant holds other files' Tenders, so a page is judged by
# its shape and by the Tender this file creates, found in a page of 500 (the
# tenant of a run holds far fewer Tenders).
#
# The other internal routes of this phase are in tenant_export.hurl (the export
# link) and tenant_documents.hurl (the document version read).

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Reporting export works"}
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

# Every kind answers a page with the snapshot time and the kind asked for.
GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/reporting-export?kind=tender
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/tender-reporting
HTTP 200
[Asserts]
jsonpath "$.kind" == "tender"
jsonpath "$.as_of" isIsoDate
jsonpath "$.items" isCollection
jsonpath "$.items[?(@.tender_id=='{{tender_id}}')].state" == "assessing"
jsonpath "$.items[?(@.tender_id=='{{tender_id}}')].restricted" == false
jsonpath "$.items[?(@.tender_id=='{{tender_id}}')].chain_seq" >= 1

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/reporting-export?kind=deliverable&limit=5
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/tender-reporting
HTTP 200
[Asserts]
jsonpath "$.kind" == "deliverable"
jsonpath "$.items" count <= 5

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/reporting-export?kind=section&limit=5
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/tender-reporting
HTTP 200
[Asserts]
jsonpath "$.kind" == "section"

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/reporting-export?kind=record&limit=5
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/tender-reporting
HTTP 200
[Asserts]
jsonpath "$.kind" == "record"

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/reporting-export?kind=outcome&limit=5
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/tender-reporting
HTTP 200
[Asserts]
jsonpath "$.kind" == "outcome"

# The exchange_rates kind is always one page of one item (LLD §7.6.13 item 2).
# Other files set the tenant's settings, so the item is judged by its shape.
GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/reporting-export?kind=exchange_rates&limit=5
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/tender-reporting
HTTP 200
[Asserts]
jsonpath "$.kind" == "exchange_rates"
jsonpath "$.items" count == 1
jsonpath "$.items[0].rates" isCollection
jsonpath "$.items[0].settings_version" isInteger
jsonpath "$.next_cursor" == null

# A page of one names its last item in next_cursor; the cursor opens the page after it.
GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/reporting-export?kind=tender&limit=1
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/tender-reporting
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.next_cursor" isString
[Captures]
first_id: jsonpath "$.items[0].tender_id"
cursor: jsonpath "$.next_cursor"

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/reporting-export
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/tender-reporting
[Query]
kind: tender
limit: 1
cursor: {{cursor}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].tender_id" != "{{first_id}}"

# A well-formed cursor that names no row is accepted.
GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/reporting-export?kind=tender&cursor=AAAAAAAAAAAAAAAAAAAAAA
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/tender-reporting
HTTP 200

# Request shape: kind, limit and cursor.
GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/reporting-export
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/tender-reporting
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/reporting-export?kind=vendor
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/tender-reporting
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/reporting-export?kind=tender&limit=0
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/tender-reporting
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/reporting-export?kind=tender&limit=501
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/tender-reporting
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/reporting-export?kind=tender&cursor=@@
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/tender-reporting
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "INVALID_CURSOR"

# Caller identity: another workload, no certificate, a person, a missing role and
# a path tenant that differs.
GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/reporting-export?kind=tender
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: {{xfcc_operator}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "CALLER_NOT_ADMITTED"

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/reporting-export?kind=tender
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "CALLER_NOT_ADMITTED"

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/reporting-export?kind=tender
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/tender-reporting
HTTP 401
[Asserts]
jsonpath "$.errorCode" == "IDENTITY_MISSING"

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/reporting-export?kind=tender
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: tender_admin
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/tender-reporting
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

GET {{base_url}}/api/v1/internal/tenants/{{other_tenant}}/reporting-export?kind=tender
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/tender-reporting
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "TENANT_PATH_MISMATCH"

# The tenant read is scoped to its own rows: another tenant's page holds none of this file's Tender.
GET {{base_url}}/api/v1/internal/tenants/{{other_tenant}}/reporting-export?kind=tender
x-tenant-id: {{other_tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/tender-reporting
HTTP 200
[Asserts]
jsonpath "$.items[?(@.tender_id=='{{tender_id}}')]" not exists
