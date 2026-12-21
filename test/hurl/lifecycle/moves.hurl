# State moves of a Tender: hold, resume, counterparty withdrawal, lapse,
# contract execution and rejection.
# POST /api/v1/tenders/{tender_id}/hold
# POST /api/v1/tenders/{tender_id}/resume
# POST /api/v1/tenders/{tender_id}/counterparty-withdrawal
# POST /api/v1/tenders/{tender_id}/lapse
# POST /api/v1/tenders/{tender_id}/contract-execution
# POST /api/v1/tenders/{tender_id}/rejection
#
# Lapse needs a lapse proposal from the deadline job and contract execution a
# won Tender; no route reaches either state, so both are covered by their
# refusals on an assessing Tender.

GET {{base_url}}/healthz
HTTP 200
[Captures]
hold_key: header "X-Request-Id"

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Substation"}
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

POST {{base_url}}/api/v1/tenders/{{tender_id}}/hold
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"reason": ""}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/hold
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"reason": "client asked"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/hold
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"reason": "client asked"}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/hold
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{hold_key}}
{"reason": "client asked", "at_counterparty_request": true}
HTTP 200
[Asserts]
jsonpath "$.tender.state" == "on_hold"
jsonpath "$.tender.held_from_state" == "assessing"
jsonpath "$.engine_calls_pending" == 0

POST {{base_url}}/api/v1/tenders/{{tender_id}}/hold
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{hold_key}}
{"reason": "client asked", "at_counterparty_request": true}
HTTP 200
[Asserts]
jsonpath "$.tender.state" == "on_hold"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/resume
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/resume
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"reason": "client is ready"}
HTTP 200
[Asserts]
jsonpath "$.tender.state" == "assessing"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/resume
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"reason": "again"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "TENDER_STATE_CONFLICT"

# Lapse with no proposal and contract execution before a win are refused.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/lapse
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"reason": ""}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/lapse
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"reason": "the offer period ended"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "LAPSE_NOT_PROPOSED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/contract-execution
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"executed_on": "01/12/2026"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/contract-execution
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"executed_on": "2026-12-01", "note": "signed"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "TENDER_STATE_CONFLICT"

# The counterparty withdraws: the Tender closes.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/counterparty-withdrawal
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"party": "   ", "reason": "budget cut"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/counterparty-withdrawal
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"party": "Client"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/counterparty-withdrawal
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"party": "Client", "reason": "budget cut", "reason_category": "budget"}
HTTP 200
[Asserts]
jsonpath "$.tender.state" == "withdrawn"
jsonpath "$.tender.terminal_at" != null

POST {{base_url}}/api/v1/tenders/{{tender_id}}/hold
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"reason": "too late"}
HTTP 409

# Rejection is a sealed decision and needs a fresh sign-in.
POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Out of scope"}
HTTP 201
[Captures]
reject_id: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{reject_id}}/rejection
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{stale_auth_time}}
Idempotency-Key: {{newUuid}}
{"rationale": "Not our trade."}
HTTP 401
[Asserts]
jsonpath "$.errorCode" == "FRESH_AUTHENTICATION_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{reject_id}}/rejection
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{reject_id}}/rejection
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"rationale": "x"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{newUuid}}/rejection
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"rationale": "Not our trade."}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{reject_id}}/rejection
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"rationale": "Not our trade.", "reason_category": "scope"}
HTTP 200
[Asserts]
jsonpath "$.state" == "rejected"
