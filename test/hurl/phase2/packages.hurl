# Procurement packages of a Tender: creation, list, detail, update, abandon and
# re-tender, with the role, standing, version and state refusals.
# Release phase 2: run.sh globs this folder, as DeployedPhase is 2.
#
# A package re-tender succeeds only from offers_received, under_evaluation or
# selected. The first needs the deadline job and the others need the
# evaluation workflow and a sealed selection, and the blackbox stack runs none
# of them, so the route is covered here by its refusals; the end-to-end and
# database suites cover its main path.
#
# GET   /api/v1/tenders/{tender_id}/packages
# POST  /api/v1/tenders/{tender_id}/packages
# GET   /api/v1/tenders/{tender_id}/packages/{package_id}
# PATCH /api/v1/tenders/{tender_id}/packages/{package_id}
# POST  /api/v1/tenders/{tender_id}/packages/{package_id}/abandon
# POST  /api/v1/tenders/{tender_id}/packages/{package_id}/retender
#
# Callers: a Procurement user (also in Tender/BD, which gives standing on a
# Tender with no Procurement Deliverable); a Tender/BD member outside
# Procurement; a Procurement member outside Tender/BD; the Tender Admin.

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Packages work"}
HTTP 201
[Captures]
tender_id: jsonpath "$.id"

# A Tender with no Package lists none.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/packages
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.items" count == 0
jsonpath "$.next_cursor" == null

# A Procurement user creates the first Package; the same key answers the same Package.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: first-{{tender_id}}
{"name": "Civil works", "owning_department_id": "{{dept_procurement}}", "offer_due_at": "2031-03-01T12:00:00Z"}
HTTP 201
[Asserts]
jsonpath "$.tender_id" == "{{tender_id}}"
jsonpath "$.name" == "Civil works"
jsonpath "$.owning_department_id" == "{{dept_procurement}}"
jsonpath "$.state" == "drafting"
jsonpath "$.ordinal" == 1
jsonpath "$.round" == 1
jsonpath "$.offer_due_at" == "2031-03-01T12:00:00Z"
jsonpath "$.invited_count" == 0
jsonpath "$.responded_count" == 0
jsonpath "$.outstanding_count" == 0
jsonpath "$.record_version" == 1
jsonpath "$.abandon_reason" == null
[Captures]
first_id: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: first-{{tender_id}}
{"name": "Civil works", "owning_department_id": "{{dept_procurement}}", "offer_due_at": "2031-03-01T12:00:00Z"}
HTTP 201
[Asserts]
jsonpath "$.id" == "{{first_id}}"

# The same key with another body is a reused key.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: first-{{tender_id}}
{"name": "Other works", "owning_department_id": "{{dept_procurement}}"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REUSED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"name": "No key", "owning_department_id": "{{dept_procurement}}"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

# The second Package takes the next position and needs no offer due date yet.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"name": "Electrical works", "owning_department_id": "{{dept_eng}}"}
HTTP 201
[Asserts]
jsonpath "$.ordinal" == 2
jsonpath "$.offer_due_at" == null
jsonpath "$.owning_department_id" == "{{dept_eng}}"
[Captures]
second_id: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"name": "Mechanical works", "owning_department_id": "{{dept_eng}}"}
HTTP 201
[Captures]
third_id: jsonpath "$.id"

# Creation refusals: a missing or empty name, a department that does not exist
# or is inactive, a member outside Procurement, a person with no standing and an unknown Tender.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"owning_department_id": "{{dept_procurement}}"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"name": "", "owning_department_id": "{{dept_procurement}}"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"name": "Ghost department", "owning_department_id": "{{newUuid}}"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "PACKAGE_REFERENCE_INVALID"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"name": "Closed unit", "owning_department_id": "{{dept_inactive}}"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "PACKAGE_REFERENCE_INVALID"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"name": "Not procurement", "owning_department_id": "{{dept_procurement}}"}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-departments: {{dept_procurement}}:preparator
Idempotency-Key: {{newUuid}}
{"name": "No standing", "owning_department_id": "{{dept_procurement}}"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{newUuid}}/packages
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"name": "No Tender", "owning_department_id": "{{dept_procurement}}"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# The list is in package-list order with the counts of the current round.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/packages
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.items" count == 3
jsonpath "$.items[0].id" == "{{first_id}}"
jsonpath "$.items[1].id" == "{{second_id}}"
jsonpath "$.items[2].id" == "{{third_id}}"
jsonpath "$.items[0].ordinal" == 1
jsonpath "$.items[0].invited_count" == 0
jsonpath "$.next_cursor" == null

GET {{base_url}}/api/v1/tenders/{{tender_id}}/packages?limit=2
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.items" count == 2
jsonpath "$.next_cursor" isString
[Captures]
next: jsonpath "$.next_cursor"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/packages?limit=2&cursor={{next}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].id" == "{{third_id}}"
jsonpath "$.next_cursor" == null

GET {{base_url}}/api/v1/tenders/{{tender_id}}/packages?state=issued
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.items" count == 0

GET {{base_url}}/api/v1/tenders/{{tender_id}}/packages?state=drafting
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.items" count == 3

GET {{base_url}}/api/v1/tenders/{{tender_id}}/packages?state=sleeping
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/packages?cursor=not-a-cursor
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "INVALID_CURSOR"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/packages?limit=0
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/packages
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/packages
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-departments: {{dept_procurement}}:preparator
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# The detail.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{first_id}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.id" == "{{first_id}}"
jsonpath "$.name" == "Civil works"
jsonpath "$.state" == "drafting"
jsonpath "$.round" == 1
jsonpath "$.issues" count == 0
jsonpath "$.record_version" == 1
jsonpath "$.updated_at" isString

GET {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "PACKAGE_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/packages/{{first_id}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# An update takes the record version; the Package of another tenant is not found.
PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{second_id}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"record_version": 1, "name": "Electrical and ELV works", "owning_department_id": "{{dept_procurement}}", "offer_due_at": "2031-04-01T12:00:00Z"}
HTTP 200
[Asserts]
jsonpath "$.name" == "Electrical and ELV works"
jsonpath "$.owning_department_id" == "{{dept_procurement}}"
jsonpath "$.offer_due_at" == "2031-04-01T12:00:00Z"
jsonpath "$.record_version" == 2
jsonpath "$.state" == "drafting"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{second_id}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"record_version": 1, "name": "Stale write"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "OPTIMISTIC_LOCK_CONFLICT"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{second_id}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"name": "No version"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{second_id}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"record_version": 2, "owning_department_id": "{{newUuid}}"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "PACKAGE_REFERENCE_INVALID"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{second_id}}
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 2, "name": "Not procurement"}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"record_version": 1, "name": "Ghost"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "PACKAGE_NOT_FOUND"

PATCH {{base_url}}/api/v1/tenders/{{newUuid}}/packages/{{second_id}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"record_version": 1, "name": "Ghost Tender"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# A re-tender is refused for a Package that is still drafting, and the state
# is checked before the role.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{first_id}}/retender
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"record_version": 1, "offer_due_at": "2031-05-01T12:00:00Z"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "PACKAGE_STATE_INVALID"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{first_id}}/retender
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"record_version": 1}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "PACKAGE_STATE_INVALID"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{first_id}}/retender
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"offer_due_at": "2031-05-01T12:00:00Z"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{first_id}}/retender
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"record_version": 1}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{newUuid}}/retender
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"record_version": 1}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "PACKAGE_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{newUuid}}/packages/{{first_id}}/retender
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"record_version": 1}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# An abandon is the Tender Admin's. A version that is not current conflicts.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{third_id}}/abandon
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"record_version": 1}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{third_id}}/abandon
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
Idempotency-Key: {{newUuid}}
{}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{third_id}}/abandon
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
{"record_version": 1}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{third_id}}/abandon
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
Idempotency-Key: {{newUuid}}
{"record_version": 7}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "OPTIMISTIC_LOCK_CONFLICT"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{newUuid}}/abandon
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
Idempotency-Key: {{newUuid}}
{"record_version": 1}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "PACKAGE_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{newUuid}}/packages/{{third_id}}/abandon
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
Idempotency-Key: {{newUuid}}
{"record_version": 1}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{third_id}}/abandon
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
Idempotency-Key: abandon-{{third_id}}
{"record_version": 1}
HTTP 200
[Asserts]
jsonpath "$.id" == "{{third_id}}"
jsonpath "$.state" == "abandoned"
jsonpath "$.abandon_reason" == "by_user"
jsonpath "$.record_version" == 2

# The same key replays the first answer; a new key finds the Package abandoned.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{third_id}}/abandon
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
Idempotency-Key: abandon-{{third_id}}
{"record_version": 1}
HTTP 200
[Asserts]
jsonpath "$.state" == "abandoned"
jsonpath "$.record_version" == 2

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{third_id}}/abandon
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
Idempotency-Key: {{newUuid}}
{"record_version": 2}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "PACKAGE_STATE_INVALID"

# An abandoned Package takes no update and no re-tender.
PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{third_id}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"record_version": 2, "name": "Too late"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "PACKAGE_STATE_INVALID"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{third_id}}/retender
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"record_version": 2}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "PACKAGE_STATE_INVALID"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/packages?state=abandoned
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].id" == "{{third_id}}"
jsonpath "$.items[0].abandon_reason" == "by_user"

# A Tender that is closed takes no new Package. A Received enquiry rejected at
# intake is closed.
POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Packages closed"}
HTTP 201
[Captures]
closed_id: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{closed_id}}/packages
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"name": "Before the close", "owning_department_id": "{{dept_procurement}}"}
HTTP 201
[Captures]
closed_package: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{closed_id}}/rejection
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"rationale": "Not our trade."}
HTTP 200

POST {{base_url}}/api/v1/tenders/{{closed_id}}/packages
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"name": "After the close", "owning_department_id": "{{dept_procurement}}"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "TENDER_CLOSED"

# The close moved the open Package to abandoned with the reason tender_closed.
GET {{base_url}}/api/v1/tenders/{{closed_id}}/packages/{{closed_package}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.state" == "abandoned"
jsonpath "$.abandon_reason" == "tender_closed"
