# Counterparty responses on a Tender in assessment: record, replay, correct,
# read and list, and the refusals of state, fields and references. An award
# needs a Submitted Tender, which needs an approved offer (sealing/submissions.hurl).
#
# GET  /api/v1/tenders/{tender_id}/counterparty-responses
# POST /api/v1/tenders/{tender_id}/counterparty-responses
# GET  /api/v1/tenders/{tender_id}/counterparty-responses/{response_id}
# POST /api/v1/tenders/{tender_id}/counterparty-responses/{response_id}/correction

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"title": "Sealing responses"}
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

GET {{base_url}}/api/v1/tenders/{{tender_id}}/counterparty-responses
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 0

# An award waits for a Submitted Tender.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/counterparty-responses
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"kind": "award", "received_at": "2026-12-03T10:00:00Z", "favourable": true, "award_kind": "letter_of_award", "awarded_on": "2026-12-03", "contract_value": "2500000.50", "currency": "AED"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "RESPONSE_NOT_ALLOWED_IN_STATE"

# An expression-of-interest reply carries no verdict.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/counterparty-responses
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"kind": "eoi_reply", "received_at": "2026-12-03T10:00:00Z", "favourable": true}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "RESPONSE_FIELDS_INVALID"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/counterparty-responses
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"kind": "eoi_reply", "received_at": "2026-12-03T10:00:00Z", "submission_id": "{{newUuid}}"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "SUBMISSION_REFERENCE_INVALID"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/counterparty-responses
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-tenant-roles: tender_member
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"kind": "eoi_reply", "received_at": "2026-12-03T10:00:00Z"}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/counterparty-responses
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"kind": "eoi_reply", "received_at": "2026-12-03T10:00:00Z", "extra": 1}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/counterparty-responses
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
{"kind": "eoi_reply", "received_at": "2026-12-03T10:00:00Z"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/counterparty-responses
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: eoi-{{tender_id}}
{"kind": "eoi_reply", "received_at": "2026-12-03T10:00:00Z", "counterparty_reason": "Strong references.", "notes": "Shortlisted."}
HTTP 201
[Captures]
response_id: jsonpath "$.id"
[Asserts]
jsonpath "$.kind" == "eoi_reply"
jsonpath "$.tender_id" == "{{tender_id}}"
jsonpath "$.recorded_by_user_id" == "{{admin_user}}"
jsonpath "$.counterparty_reason" == "Strong references."
jsonpath "$.notes" == "Shortlisted."
jsonpath "$.superseded" == false
jsonpath "$.received_at" == "2026-12-03T10:00:00Z"
jsonpath "$.workflow_completion" == "none"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/counterparty-responses
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: eoi-{{tender_id}}
{"kind": "eoi_reply", "received_at": "2026-12-03T10:00:00Z", "counterparty_reason": "Strong references.", "notes": "Shortlisted."}
HTTP 201
[Asserts]
jsonpath "$.id" == "{{response_id}}"

# A qualification result the profile maps to a receive node; the Tender runs no Stage, so nothing completes.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/counterparty-responses
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"kind": "qualification_result", "received_at": "2026-12-04T10:00:00Z", "favourable": true}
HTTP 201
[Asserts]
jsonpath "$.favourable" == true
jsonpath "$.workflow_completion" == "none"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/counterparty-responses/{{response_id}}/correction
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"received_at": "2026-12-03T11:00:00Z", "notes": "Shortlisted, time corrected."}
HTTP 201
[Captures]
corrected_id: jsonpath "$.id"
[Asserts]
jsonpath "$.supersedes_response_id" == "{{response_id}}"
jsonpath "$.kind" == "eoi_reply"
jsonpath "$.received_at" == "2026-12-03T11:00:00Z"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/counterparty-responses/{{response_id}}/correction
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"received_at": "2026-12-03T12:00:00Z"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "RESPONSE_ALREADY_SUPERSEDED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/counterparty-responses/{{corrected_id}}/correction
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"received_at": "2026-12-03T12:00:00Z", "favourable": false}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "SUPERSEDE_MISMATCH"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/counterparty-responses/{{newUuid}}/correction
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"received_at": "2026-12-03T12:00:00Z"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "RESPONSE_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/counterparty-responses/{{response_id}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.id" == "{{response_id}}"
jsonpath "$.superseded" == true

GET {{base_url}}/api/v1/tenders/{{tender_id}}/counterparty-responses/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "RESPONSE_NOT_FOUND"

# The list hides the superseded response unless asked.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/counterparty-responses?kind=eoi_reply
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].id" == "{{corrected_id}}"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/counterparty-responses?include_superseded=true
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 3

# Three responses on pages of two: the second page is the last.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/counterparty-responses?include_superseded=true&limit=2
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Captures]
next: jsonpath "$.next_cursor"
[Asserts]
jsonpath "$.items" count == 2
jsonpath "$.next_cursor" isString

GET {{base_url}}/api/v1/tenders/{{tender_id}}/counterparty-responses?include_superseded=true&limit=2&cursor={{next}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.next_cursor" == null

GET {{base_url}}/api/v1/tenders/{{tender_id}}/counterparty-responses?kind=award
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 0

GET {{base_url}}/api/v1/tenders/{{tender_id}}/counterparty-responses?kind=rumour
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/counterparty-responses
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/counterparty-responses
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"
