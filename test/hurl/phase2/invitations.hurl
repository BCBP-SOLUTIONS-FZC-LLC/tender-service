# The bidder list of a Package: adding, listing, removing, entering an offer
# amount and moving the status of an invitation; the Package issue that sends
# the enquiry to the invited vendors; and a vendor's invitation history across
# Tenders. The vendors arrive as CompanyVendorChanged events sent to the
# companyrecords queue on Floci, as the Company Records Service publishes them.
# Release phase 2: run.sh globs this folder, as DeployedPhase is 2.
#
# A move to offer_received needs an offer document that names the invitation's
# Package and vendor, and a vendor offer reaches the platform through the
# deadline and intake jobs the blackbox stack does not run, so that move is
# covered here by its refusal.
#
# GET    /api/v1/tenders/{tender_id}/packages/{package_id}/invitations
# POST   /api/v1/tenders/{tender_id}/packages/{package_id}/invitations
# PATCH  /api/v1/tenders/{tender_id}/packages/{package_id}/invitations/{invitation_id}
# DELETE /api/v1/tenders/{tender_id}/packages/{package_id}/invitations/{invitation_id}
# POST   /api/v1/tenders/{tender_id}/packages/{package_id}/invitations/{invitation_id}/status
# POST   /api/v1/tenders/{tender_id}/packages/{package_id}/issue
# GET    /api/v1/invitations
#
# Callers: a Procurement user who is also in Tender/BD (bd_user); a Tender/BD
# member outside Procurement; the Tender Admin.

# A vendor copy is keyed by the vendor's id alone, and the stack's database
# outlives a run, so a run's vendors take new ids. The request id of a health
# probe is a fresh UUID.
GET {{base_url}}/healthz
HTTP 200
[Captures]
vendor_alpha: header "X-Request-Id"

GET {{base_url}}/healthz
HTTP 200
[Captures]
vendor_beta: header "X-Request-Id"

GET {{base_url}}/healthz
HTTP 200
[Captures]
vendor_gamma: header "X-Request-Id"

GET {{base_url}}/healthz
HTTP 200
[Captures]
vendor_delta: header "X-Request-Id"

GET {{base_url}}/healthz
HTTP 200
[Captures]
vendor_retired: header "X-Request-Id"

POST {{floci_url}}/000000000000/companyrecords-tender-q
[FormParams]
Action: SendMessage
MessageBody: {"id":"{{newUuid}}","type":"CompanyVendorChanged","source":"company-records","specversion":"1.0","tenant_id":"{{tenant}}","time":"{{event_time}}","data":{"vendor_id":"{{vendor_alpha}}","record_version":1,"restore_epoch":1,"name":"Alpha Civil LLC","client_approvals":{},"prequalified_until":"2031-12-31","prequalification_document_ids":[]}}
HTTP 200

POST {{floci_url}}/000000000000/companyrecords-tender-q
[FormParams]
Action: SendMessage
MessageBody: {"id":"{{newUuid}}","type":"CompanyVendorChanged","source":"company-records","specversion":"1.0","tenant_id":"{{tenant}}","time":"{{event_time}}","data":{"vendor_id":"{{vendor_beta}}","record_version":1,"restore_epoch":1,"name":"Beta Marine WLL","client_approvals":{},"prequalification_document_ids":[]}}
HTTP 200

POST {{floci_url}}/000000000000/companyrecords-tender-q
[FormParams]
Action: SendMessage
MessageBody: {"id":"{{newUuid}}","type":"CompanyVendorChanged","source":"company-records","specversion":"1.0","tenant_id":"{{tenant}}","time":"{{event_time}}","data":{"vendor_id":"{{vendor_gamma}}","record_version":1,"restore_epoch":1,"name":"Gamma Steel FZE","client_approvals":{},"prequalification_document_ids":[]}}
HTTP 200

POST {{floci_url}}/000000000000/companyrecords-tender-q
[FormParams]
Action: SendMessage
MessageBody: {"id":"{{newUuid}}","type":"CompanyVendorChanged","source":"company-records","specversion":"1.0","tenant_id":"{{tenant}}","time":"{{event_time}}","data":{"vendor_id":"{{vendor_delta}}","record_version":1,"restore_epoch":1,"name":"Delta Pipes LLC","client_approvals":{},"prequalification_document_ids":[]}}
HTTP 200

POST {{floci_url}}/000000000000/companyrecords-tender-q
[FormParams]
Action: SendMessage
MessageBody: {"id":"{{newUuid}}","type":"CompanyVendorChanged","source":"company-records","specversion":"1.0","tenant_id":"{{tenant}}","time":"{{event_time}}","data":{"vendor_id":"{{vendor_retired}}","record_version":1,"restore_epoch":1,"name":"Retired Contractors","client_approvals":{},"prequalification_document_ids":[],"archived_at":"2026-11-01T00:00:00Z"}}
HTTP 200

# An Active Tender: the sealed bid decision moves it there.
POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Invitations work", "estimated_value": "1000000", "estimated_value_currency": "AED"}
HTTP 201
[Captures]
tender_id: jsonpath "$.id"
received_at: jsonpath "$.received_at"

# A Received Tender stands in for one that takes no issue yet.
POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Invitations received"}
HTTP 201
[Captures]
received_id: jsonpath "$.id"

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

# Three Packages: one with an offer due date, one without, and one that is abandoned.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"name": "Civil works", "owning_department_id": "{{dept_procurement}}", "offer_due_at": "2031-03-01T12:00:00Z"}
HTTP 201
[Captures]
pkg: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"name": "Undated works", "owning_department_id": "{{dept_procurement}}"}
HTTP 201
[Captures]
undated_pkg: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"name": "Dropped works", "owning_department_id": "{{dept_procurement}}"}
HTTP 201
[Captures]
dropped_pkg: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{dropped_pkg}}/abandon
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
Idempotency-Key: {{newUuid}}
{"record_version": 1}
HTTP 200

# The first vendor is added once its copy has arrived; a replay of the key answers the same entry.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: alpha-{{tender_id}}
[Options]
retry: 30
retry-interval: 1000
{"vendor_id": "{{vendor_alpha}}"}
HTTP 201
[Asserts]
jsonpath "$.package_id" == "{{pkg}}"
jsonpath "$.vendor_id" == "{{vendor_alpha}}"
jsonpath "$.vendor_name" == "Alpha Civil LLC"
jsonpath "$.vendor_archived" == false
jsonpath "$.vendor_prequalified_until" == "2031-12-31"
jsonpath "$.round" == 1
jsonpath "$.status" == "invited"
jsonpath "$.offer_amount" == null
jsonpath "$.issued_submission_id" == null
jsonpath "$.record_version" == 1
[Captures]
alpha: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: alpha-{{tender_id}}
{"vendor_id": "{{vendor_alpha}}"}
HTTP 201
[Asserts]
jsonpath "$.id" == "{{alpha}}"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: alpha-{{tender_id}}
{"vendor_id": "{{vendor_beta}}"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REUSED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
[Options]
retry: 30
retry-interval: 1000
{"vendor_id": "{{vendor_beta}}"}
HTTP 201
[Captures]
beta: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
[Options]
retry: 30
retry-interval: 1000
{"vendor_id": "{{vendor_gamma}}"}
HTTP 201
[Captures]
gamma: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
[Options]
retry: 30
retry-interval: 1000
{"vendor_id": "{{vendor_delta}}"}
HTTP 201
[Captures]
delta: jsonpath "$.id"

# Refusals of an addition: a vendor already on the list, an unknown vendor, an
# archived vendor, a missing vendor, a Package that is abandoned or unknown, a
# caller outside Procurement or without standing, and a missing key.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"vendor_id": "{{vendor_alpha}}"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "DUPLICATE_INVITATION"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"vendor_id": "{{newUuid}}"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "VENDOR_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
[Options]
retry: 30
retry-interval: 1000
{"vendor_id": "{{vendor_retired}}"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "VENDOR_ARCHIVED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{dropped_pkg}}/invitations
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"vendor_id": "{{vendor_alpha}}"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "PACKAGE_STATE_INVALID"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{newUuid}}/invitations
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"vendor_id": "{{vendor_alpha}}"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "PACKAGE_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"vendor_id": "{{vendor_alpha}}"}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-departments: {{dept_procurement}}:preparator
Idempotency-Key: {{newUuid}}
{"vendor_id": "{{vendor_alpha}}"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"vendor_id": "{{vendor_alpha}}"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

# The bidder list of the current round, by status and in pages.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.items" count == 4
jsonpath "$.items[?(@.id == '{{alpha}}')].vendor_name" == "Alpha Civil LLC"
jsonpath "$.next_cursor" == null

GET {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations?status=invited&round=1
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.items" count == 4

GET {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations?status=declined
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.items" count == 0

GET {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations?round=2
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.items" count == 0

GET {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations?limit=3
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.items" count == 3
jsonpath "$.next_cursor" isString
[Captures]
next: jsonpath "$.next_cursor"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations?limit=3&cursor={{next}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.next_cursor" == null

GET {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations?status=sleeping
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations?cursor=not-a-cursor
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "INVALID_CURSOR"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{newUuid}}/invitations
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "PACKAGE_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/packages/{{pkg}}/invitations
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# The Package counts the round's invitations.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.invited_count" == 4
jsonpath "$.responded_count" == 0
jsonpath "$.outstanding_count" == 4

# An offer amount is entered on an invitation, against its version.
PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations/{{alpha}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"record_version": 1, "offer_amount": "125000.50", "offer_currency": "AED"}
HTTP 200
[Asserts]
jsonpath "$.offer_amount" == "125000.50"
jsonpath "$.offer_currency" == "AED"
jsonpath "$.status" == "invited"
jsonpath "$.record_version" == 2

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations/{{alpha}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"record_version": 1, "offer_amount": "99000", "offer_currency": "AED"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "OPTIMISTIC_LOCK_CONFLICT"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations/{{alpha}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"record_version": 2, "offer_amount": "0", "offer_currency": "AED"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "OFFER_AMOUNT_INVALID"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations/{{alpha}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"record_version": 2, "offer_amount": "10", "offer_currency": "dirham"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "OFFER_AMOUNT_INVALID"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations/{{alpha}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"record_version": 2, "offer_amount": "10"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations/{{alpha}}
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 2, "offer_amount": "10", "offer_currency": "AED"}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"record_version": 1, "offer_amount": "10", "offer_currency": "AED"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "INVITATION_NOT_FOUND"

# An invitation is not reached through another Package of the Tender.
PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{undated_pkg}}/invitations/{{alpha}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"record_version": 2, "offer_amount": "10", "offer_currency": "AED"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "INVITATION_NOT_FOUND"

# Status moves before the issue: a vendor cannot answer an enquiry not yet sent.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations/{{beta}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"record_version": 1, "status": "acknowledged"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "INVITATION_STATE_INVALID"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations/{{beta}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"record_version": 1, "status": "sleeping"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations/{{beta}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"record_version": 1, "status": "withdrawn"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

# The company withdraws an invitation it has not issued.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations/{{gamma}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"record_version": 1, "status": "withdrawn", "withdrawn_reason": "company_withdrew"}
HTTP 200
[Asserts]
jsonpath "$.status" == "withdrawn"
jsonpath "$.withdrawn_reason" == "company_withdrew"
jsonpath "$.record_version" == 2

# A replay of the same move answers a state refusal, and a stale version conflicts.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations/{{gamma}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"record_version": 1, "status": "withdrawn", "withdrawn_reason": "company_withdrew"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "INVITATION_STATE_INVALID"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations/{{beta}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"record_version": 9, "status": "withdrawn", "withdrawn_reason": "vendor_withdrew"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "OPTIMISTIC_LOCK_CONFLICT"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations/{{beta}}/status
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 1, "status": "withdrawn", "withdrawn_reason": "vendor_withdrew"}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations/{{newUuid}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"record_version": 1, "status": "withdrawn", "withdrawn_reason": "vendor_withdrew"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "INVITATION_NOT_FOUND"

# A withdrawn invitation takes no offer amount.
PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations/{{gamma}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"record_version": 2, "offer_amount": "10", "offer_currency": "AED"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "INVITATION_STATE_INVALID"

# An entry is removed before the Package is issued; a second removal finds nothing.
DELETE {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations/{{delta}}
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-departments: {{dept_bd}}:preparator
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

DELETE {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations/{{delta}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
HTTP 204

DELETE {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations/{{delta}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "INVITATION_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.items" count == 3

# The issue: refusals first. An offer due date is required; the Received Tender takes no issue.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{undated_pkg}}/invitations
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"vendor_id": "{{vendor_alpha}}"}
HTTP 201
[Captures]
undated_alpha: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{undated_pkg}}/issue
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"record_version": 1, "channel": "email", "sent_at": "{{newDate}}", "invitation_ids": ["{{undated_alpha}}"]}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "OFFER_DUE_DATE_REQUIRED"

# An invitation of another Package is not issuable.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/issue
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"record_version": 1, "channel": "email", "sent_at": "{{newDate}}", "invitation_ids": ["{{undated_alpha}}"]}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "SUBMISSION_REFERENCE_INVALID"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/issue
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"record_version": 1, "channel": "email", "sent_at": "{{newDate}}", "invitation_ids": []}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "PACKAGE_HAS_NO_BIDDERS"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/issue
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"record_version": 1, "channel": "carrier_pigeon", "sent_at": "{{newDate}}", "invitation_ids": ["{{alpha}}"]}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

# A withdrawn invitation, an unknown one and one of another Package are not issuable.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/issue
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"record_version": 1, "channel": "email", "sent_at": "{{newDate}}", "invitation_ids": ["{{gamma}}"]}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "SUBMISSION_REFERENCE_INVALID"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/issue
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"record_version": 1, "channel": "email", "sent_at": "{{newDate}}", "invitation_ids": ["{{newUuid}}"]}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "SUBMISSION_REFERENCE_INVALID"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/issue
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"record_version": 1, "channel": "email", "sent_at": "{{newDate}}", "invitation_ids": ["{{alpha}}"], "about_document_version_id": "{{newUuid}}"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "PACKAGE_STATE_INVALID"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/issue
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-departments: {{dept_eng}}:preparator
Idempotency-Key: {{newUuid}}
{"record_version": 1, "channel": "email", "sent_at": "{{newDate}}", "invitation_ids": ["{{alpha}}"]}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{newUuid}}/issue
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"record_version": 1, "channel": "email", "sent_at": "{{newDate}}", "invitation_ids": ["{{alpha}}"]}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "PACKAGE_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{received_id}}/packages/{{newUuid}}/issue
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"record_version": 1, "channel": "email", "sent_at": "{{newDate}}", "invitation_ids": ["{{alpha}}"]}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "SUBMISSION_NOT_ALLOWED_IN_STATE"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/issue
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"record_version": 1, "channel": "email", "sent_at": "{{newDate}}", "invitation_ids": ["{{alpha}}"]}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/issue
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"record_version": 9, "channel": "email", "sent_at": "{{newDate}}", "invitation_ids": ["{{alpha}}"]}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "OPTIMISTIC_LOCK_CONFLICT"

# The enquiry goes to two vendors: the record is sealed, the Package is issued
# and each invitation names the record. The same key answers the same record.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/issue
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: issue-{{tender_id}}
{"record_version": 1, "channel": "email", "sent_at": "{{received_at}}", "invitation_ids": ["{{alpha}}", "{{beta}}"]}
HTTP 201
[Asserts]
jsonpath "$.submission.kind" == "vendor_package"
jsonpath "$.submission.package_id" == "{{pkg}}"
jsonpath "$.package.id" == "{{pkg}}"
jsonpath "$.package.state" == "issued"
jsonpath "$.package.record_version" == 2
jsonpath "$.package.issues" count == 1
[Captures]
issue_id: jsonpath "$.submission.id"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/issue
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: issue-{{tender_id}}
{"record_version": 1, "channel": "email", "sent_at": "{{received_at}}", "invitation_ids": ["{{alpha}}", "{{beta}}"]}
HTTP 201
[Asserts]
jsonpath "$.submission.id" == "{{issue_id}}"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.state" == "issued"
jsonpath "$.issues" count == 1
jsonpath "$.issues[0].submission_id" == "{{issue_id}}"
jsonpath "$.issues[0].channel" == "email"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations?status=invited
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.items" count == 2
jsonpath "$.items[0].issued_submission_id" == "{{issue_id}}"

# A later issue passes on a client addendum or clarification: a document that
# is no document of the Tender is refused.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/issue
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"record_version": 2, "channel": "email", "sent_at": "{{received_at}}", "invitation_ids": ["{{alpha}}"], "about_document_version_id": "{{newUuid}}"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "SUBMISSION_REFERENCE_INVALID"

# An issued entry is not removable. After the issue the vendors answer.
DELETE {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations/{{alpha}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "INVITATION_NOT_REMOVABLE"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations/{{alpha}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"record_version": 3, "status": "acknowledged"}
HTTP 200
[Asserts]
jsonpath "$.status" == "acknowledged"
jsonpath "$.record_version" == 4

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations/{{beta}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"record_version": 2, "status": "declined"}
HTTP 200
[Asserts]
jsonpath "$.status" == "declined"

# The offer received needs an offer document of the Package and vendor.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations/{{alpha}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"record_version": 4, "status": "offer_received"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations/{{alpha}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"record_version": 4, "status": "offer_received", "document_version_id": "{{newUuid}}"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "DOCUMENT_REFERENCE_INVALID"

# A declined invitation takes no further answer.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations/{{beta}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
{"record_version": 3, "status": "acknowledged"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "INVITATION_STATE_INVALID"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.invited_count" == 3
jsonpath "$.responded_count" == 1
jsonpath "$.outstanding_count" == 1

# The vendor's history across Tenders, newest first.
GET {{base_url}}/api/v1/invitations?vendor_id={{vendor_alpha}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
HTTP 200
[Asserts]
jsonpath "$.items" count == 2
jsonpath "$.items[0].invitation_id" == "{{undated_alpha}}"
jsonpath "$.items[0].package_name" == "Undated works"
jsonpath "$.items[?(@.invitation_id == '{{alpha}}')].tender_id" == "{{tender_id}}"
jsonpath "$.items[?(@.invitation_id == '{{alpha}}')].tender_title" == "Invitations work"
jsonpath "$.items[?(@.invitation_id == '{{alpha}}')].package_id" == "{{pkg}}"
jsonpath "$.items[?(@.invitation_id == '{{alpha}}')].package_name" == "Civil works"
jsonpath "$.items[?(@.invitation_id == '{{alpha}}')].status" == "acknowledged"
jsonpath "$.items[?(@.invitation_id == '{{alpha}}')].offer_amount" == "125000.50"
jsonpath "$.items[?(@.invitation_id == '{{alpha}}')].offer_currency" == "AED"
jsonpath "$.next_cursor" == null

GET {{base_url}}/api/v1/invitations?vendor_id={{vendor_alpha}}&limit=1
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.items" count == 1

GET {{base_url}}/api/v1/invitations?vendor_id={{vendor_delta}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.items" count == 0

GET {{base_url}}/api/v1/invitations?vendor_id={{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "VENDOR_NOT_FOUND"

GET {{base_url}}/api/v1/invitations
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/invitations?vendor_id={{vendor_alpha}}&cursor=not-a-cursor
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "INVALID_CURSOR"

GET {{base_url}}/api/v1/invitations?vendor_id={{vendor_alpha}}
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"
