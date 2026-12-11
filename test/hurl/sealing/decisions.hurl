# Decisions: take, read, list, approve to the seal, cancel, and the approver's
# work list. The profile's bid rule names one slot, an Engineering reviewer.
#
# GET  /api/v1/tenders/{tender_id}/decisions
# POST /api/v1/tenders/{tender_id}/decisions
# GET  /api/v1/tenders/{tender_id}/decisions/{decision_id}
# POST /api/v1/tenders/{tender_id}/decisions/{decision_id}/cancel
# POST /api/v1/tenders/{tender_id}/decisions/{decision_id}/approvals
# GET  /api/v1/decisions/waiting-on-me
# GET  /api/v1/decisions/waiting-on-me/count

# An accepted Tender, in assessment.
POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Sealing decisions", "estimated_value": "1000000", "estimated_value_currency": "AED"}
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

GET {{base_url}}/api/v1/tenders/{{tender_id}}/decisions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 0

# Taking a decision needs a fresh sign-in.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/decisions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{stale_auth_time}}
Idempotency-Key: {{newUuid}}
{"kind": "bid", "outcome": "bid", "rationale": "Strong fit with our pipeline."}
HTTP 401
[Asserts]
jsonpath "$.errorCode" == "FRESH_AUTHENTICATION_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/decisions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"kind": "bid", "outcome": "bid", "rationale": "Strong fit with our pipeline."}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/decisions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"kind": "bid", "outcome": "bid", "rationale": "Strong fit.", "extra": 1}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

# Only a Tender Admin takes a decision.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/decisions
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"kind": "bid", "outcome": "bid", "rationale": "Strong fit with our pipeline."}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/decisions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: take-{{tender_id}}
{"kind": "bid", "outcome": "bid", "rationale": "Strong fit with our pipeline."}
HTTP 201
[Captures]
decision_id: jsonpath "$.id"
slot_id: jsonpath "$.slots[0].id"
[Asserts]
jsonpath "$.kind" == "bid"
jsonpath "$.state" == "awaiting_approval"
jsonpath "$.accountable_user_id" == "{{admin_user}}"
jsonpath "$.canonical_hash" == null
jsonpath "$.record_version" == 1
jsonpath "$.slots" count == 1
jsonpath "$.slots[0].department_id" == "{{dept_eng}}"
jsonpath "$.slots[0].role_level" == "reviewer"
jsonpath "$.slots[0].warnings" count == 0

# The same key answers the same decision; another bid decision while this one waits is refused.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/decisions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: take-{{tender_id}}
{"kind": "bid", "outcome": "bid", "rationale": "Strong fit with our pipeline."}
HTTP 201
[Asserts]
jsonpath "$.id" == "{{decision_id}}"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/decisions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: take-{{tender_id}}
{"kind": "bid", "outcome": "bid", "rationale": "Another rationale."}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REUSED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/decisions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"kind": "bid", "outcome": "bid", "rationale": "Again."}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "DECISION_ALREADY_TAKEN"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/decisions/{{decision_id}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.id" == "{{decision_id}}"
jsonpath "$.record_version" == 1

GET {{base_url}}/api/v1/tenders/{{tender_id}}/decisions/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "DECISION_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/decisions?kind=bid&state=awaiting_approval
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].id" == "{{decision_id}}"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/decisions?state=sealed
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 0

GET {{base_url}}/api/v1/tenders/{{tender_id}}/decisions?cursor=@@
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "INVALID_CURSOR"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/decisions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# The Engineering reviewer sees the open slot and the count. Tender BD gives the
# approver standing on a Tender that has no Engineering work yet.
GET {{base_url}}/api/v1/decisions/waiting-on-me
x-tenant-id: {{tenant}}
x-user-id: {{eng_approver}}
x-departments: {{dept_eng}}:reviewer,{{dept_bd}}:preparator
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items[?(@.decision_id == '{{decision_id}}')].slot_id" == "{{slot_id}}"
jsonpath "$.items[?(@.decision_id == '{{decision_id}}')].approve_path" == "/api/v1/tenders/{{tender_id}}/decisions/{{decision_id}}/approvals"
jsonpath "$.items[?(@.decision_id == '{{decision_id}}')].tender_title" == "Sealing decisions"
jsonpath "$.next_cursor" == null

# A page is one grant batch of at most 50 pairs.
GET {{base_url}}/api/v1/decisions/waiting-on-me?limit=51
x-tenant-id: {{tenant}}
x-user-id: {{eng_approver}}
x-departments: {{dept_eng}}:reviewer,{{dept_bd}}:preparator
x-auth-time: {{newDate}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/decisions/waiting-on-me/count
x-tenant-id: {{tenant}}
x-user-id: {{eng_approver}}
x-departments: {{dept_eng}}:reviewer,{{dept_bd}}:preparator
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.waiting" >= 1

# A preparator matches no reviewer slot.
GET {{base_url}}/api/v1/decisions/waiting-on-me/count
x-tenant-id: {{tenant}}
x-user-id: {{eng_preparator}}
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.waiting" == 0

GET {{base_url}}/api/v1/decisions/waiting-on-me?limit=0
x-tenant-id: {{tenant}}
x-user-id: {{eng_approver}}
x-departments: {{dept_eng}}:reviewer
x-auth-time: {{newDate}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/decisions/waiting-on-me
x-tenant-id: {{tenant}}
x-auth-time: {{newDate}}
HTTP 401
[Asserts]
jsonpath "$.errorCode" == "IDENTITY_MISSING"

# Approval: a fresh sign-in, a body with the record version, a matching slot.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/decisions/{{decision_id}}/approvals
x-tenant-id: {{tenant}}
x-user-id: {{eng_approver}}
x-departments: {{dept_eng}}:reviewer,{{dept_bd}}:preparator
x-auth-time: {{stale_auth_time}}
Idempotency-Key: {{newUuid}}
{"record_version": 1}
HTTP 401
[Asserts]
jsonpath "$.errorCode" == "FRESH_AUTHENTICATION_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/decisions/{{decision_id}}/approvals
x-tenant-id: {{tenant}}
x-user-id: {{eng_approver}}
x-departments: {{dept_eng}}:reviewer,{{dept_bd}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/decisions/{{decision_id}}/approvals
x-tenant-id: {{tenant}}
x-user-id: {{eng_preparator}}
x-departments: {{dept_eng}}:preparator,{{dept_bd}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"record_version": 1}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "NOT_AN_APPROVER"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/decisions/{{decision_id}}/approvals
x-tenant-id: {{tenant}}
x-user-id: {{eng_approver}}
x-departments: {{dept_eng}}:reviewer,{{dept_bd}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"record_version": 9}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "OPTIMISTIC_LOCK_CONFLICT"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/decisions/{{newUuid}}/approvals
x-tenant-id: {{tenant}}
x-user-id: {{eng_approver}}
x-departments: {{dept_eng}}:reviewer,{{dept_bd}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"record_version": 1}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "DECISION_NOT_FOUND"

# The last approval seals the decision with the tenant's sealing key and a timestamp.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/decisions/{{decision_id}}/approvals
x-tenant-id: {{tenant}}
x-user-id: {{eng_approver}}
x-departments: {{dept_eng}}:reviewer,{{dept_bd}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: approve-{{decision_id}}
{"record_version": 1}
HTTP 200
[Asserts]
jsonpath "$.state" == "sealed"
jsonpath "$.canonical_hash" matches /^[0-9a-f]{64}$/
jsonpath "$.seal_key_version" >= 1
jsonpath "$.sealed_at" != null
jsonpath "$.slots[0].approved_by_user_id" == "{{eng_approver}}"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/decisions/{{decision_id}}/approvals
x-tenant-id: {{tenant}}
x-user-id: {{eng_approver}}
x-departments: {{dept_eng}}:reviewer,{{dept_bd}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: approve-{{decision_id}}
{"record_version": 1}
HTTP 200
[Asserts]
jsonpath "$.state" == "sealed"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/decisions/{{decision_id}}/approvals
x-tenant-id: {{tenant}}
x-user-id: {{eng_approver}}
x-departments: {{dept_eng}}:reviewer,{{dept_bd}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"record_version": 2}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "DECISION_NOT_AWAITING_APPROVAL"

# A sealed bid decision moves the Tender to Active and waits for no one.
GET {{base_url}}/api/v1/tenders/{{tender_id}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.state" == "active"

GET {{base_url}}/api/v1/decisions/waiting-on-me
x-tenant-id: {{tenant}}
x-user-id: {{eng_approver}}
x-departments: {{dept_eng}}:reviewer,{{dept_bd}}:preparator
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items[?(@.decision_id == '{{decision_id}}')]" not exists

GET {{base_url}}/api/v1/tenders/{{tender_id}}/decisions?state=sealed
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1

# Cancellation, on a second Tender.
POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Sealing cancellation", "estimated_value": "1000000", "estimated_value_currency": "AED"}
HTTP 201
[Captures]
second_id: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{second_id}}/acceptance
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{}
HTTP 200

POST {{base_url}}/api/v1/tenders/{{second_id}}/decisions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"kind": "bid", "outcome": "bid", "rationale": "Worth a try."}
HTTP 201
[Captures]
cancel_id: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{second_id}}/decisions/{{cancel_id}}/cancel
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"record_version": 1}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "NOT_DECISION_AUTHOR"

POST {{base_url}}/api/v1/tenders/{{second_id}}/decisions/{{cancel_id}}/cancel
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{second_id}}/decisions/{{cancel_id}}/cancel
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"record_version": 99}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "OPTIMISTIC_LOCK_CONFLICT"

POST {{base_url}}/api/v1/tenders/{{second_id}}/decisions/{{cancel_id}}/cancel
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"record_version": 1}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{second_id}}/decisions/{{cancel_id}}/cancel
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: cancel-{{cancel_id}}
{"record_version": 1}
HTTP 200
[Captures]
cancelled_at: jsonpath "$.cancelled_at"
[Asserts]
jsonpath "$.state" == "cancelled"
jsonpath "$.cancel_reason" == "withdrawn_by_author"
jsonpath "$.cancelled_by_user_id" == "{{admin_user}}"
jsonpath "$.slots" count == 1

POST {{base_url}}/api/v1/tenders/{{second_id}}/decisions/{{cancel_id}}/cancel
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: cancel-{{cancel_id}}
{"record_version": 1}
HTTP 200
[Asserts]
jsonpath "$.cancelled_at" == "{{cancelled_at}}"

POST {{base_url}}/api/v1/tenders/{{second_id}}/decisions/{{cancel_id}}/cancel
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"record_version": 2}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "DECISION_NOT_AWAITING_APPROVAL"

POST {{base_url}}/api/v1/tenders/{{newUuid}}/decisions/{{cancel_id}}/cancel
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"record_version": 1}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# A cancelled decision is taken again as a new one, and the page of one names the next.
POST {{base_url}}/api/v1/tenders/{{second_id}}/decisions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"kind": "bid", "outcome": "bid", "rationale": "Second try."}
HTTP 201
[Asserts]
jsonpath "$.id" != "{{cancel_id}}"

GET {{base_url}}/api/v1/tenders/{{second_id}}/decisions?limit=1
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Captures]
next: jsonpath "$.next_cursor"
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.next_cursor" isString

GET {{base_url}}/api/v1/tenders/{{second_id}}/decisions?limit=1&cursor={{next}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.next_cursor" == null
