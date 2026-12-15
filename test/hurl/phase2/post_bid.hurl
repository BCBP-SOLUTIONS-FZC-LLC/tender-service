# The post-bid register: reads, refusals of a new item and of an edit.
# Release phase 2: run.sh globs this folder, as DeployedPhase is 2.
#
# The register opens when the Tender holds a current main offer record (or is
# Submitted, Won, Contracted or Lost). A main offer needs an approved offer
# Deliverable and a submission package, and the blackbox stack reaches neither,
# so creation and update have no 2xx path here: they are covered by their
# refusals, and the end-to-end and database suites cover their main path.
#
# GET   /api/v1/tenders/{tender_id}/post-bid-items
# POST  /api/v1/tenders/{tender_id}/post-bid-items
# GET   /api/v1/tenders/{tender_id}/post-bid-items/{item_id}
# PATCH /api/v1/tenders/{tender_id}/post-bid-items/{item_id}
#
# Callers: the Tender Admin; a Tender/BD member; a member with no standing.

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Post-bid work", "estimated_value": "1000000", "estimated_value_currency": "AED"}
HTTP 201
[Captures]
tender_id: jsonpath "$.id"

# A Tender with no item lists none, on any kind or submission filter.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/post-bid-items
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.items" count == 0
jsonpath "$.next_cursor" == null

GET {{base_url}}/api/v1/tenders/{{tender_id}}/post-bid-items?kind=query&submission_id={{newUuid}}&limit=10
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
HTTP 200
[Asserts]
jsonpath "$.items" count == 0

GET {{base_url}}/api/v1/tenders/{{tender_id}}/post-bid-items?kind=sleeping
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/post-bid-items?limit=0
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/post-bid-items?cursor=not-a-cursor
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "INVALID_CURSOR"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/post-bid-items
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/post-bid-items
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# A Received Tender takes no item.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/post-bid-items
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
Idempotency-Key: {{newUuid}}
{"kind": "grading", "text": "Technical score 82 of 100."}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "POST_BID_NOT_ALLOWED_IN_STATE"

# An Active Tender with no main offer record takes none either.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/acceptance
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{}
HTTP 200

POST {{base_url}}/api/v1/tenders/{{tender_id}}/decisions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"kind": "bid", "outcome": "bid", "rationale": "We bid."}
HTTP 201
[Captures]
decision_id: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/decisions/{{decision_id}}/approvals
x-tenant-id: {{tenant}}
x-user-id: {{eng_approver}}
x-departments: {{dept_eng}}:reviewer,{{dept_bd}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"record_version": 1}
HTTP 200
[Asserts]
jsonpath "$.state" == "sealed"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/post-bid-items
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"kind": "query", "text": "Please confirm the programme."}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "POST_BID_NOT_ALLOWED_IN_STATE"

# The shape checks.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/post-bid-items
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"kind": "sleeping", "text": "Unknown kind."}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/post-bid-items
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"kind": "query"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/post-bid-items
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"kind": "query", "text": "No key."}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

# The role and standing checks.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/post-bid-items
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-departments: {{dept_procurement}}:preparator
Idempotency-Key: {{newUuid}}
{"kind": "query", "text": "No standing."}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{newUuid}}/post-bid-items
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
Idempotency-Key: {{newUuid}}
{"kind": "query", "text": "No Tender."}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# An item that does not exist is not found, whatever the edit says.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/post-bid-items/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "POST_BID_ITEM_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/post-bid-items/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/post-bid-items/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 1, "text": "Edited."}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "POST_BID_ITEM_NOT_FOUND"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/post-bid-items/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"text": "No version."}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/post-bid-items/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-departments: {{dept_procurement}}:preparator
{"record_version": 1, "text": "No standing."}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

PATCH {{base_url}}/api/v1/tenders/{{newUuid}}/post-bid-items/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
{"record_version": 1, "text": "No Tender."}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"
