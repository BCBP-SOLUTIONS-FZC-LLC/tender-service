# Authoring: the clarification register. Company questions are raised by a
# member of the raising department; a counterparty item is recorded Issued by
# a Tender Admin. A clarification Submission record issues a drafted question.
#
# GET    /api/v1/tenders/{tender_id}/clarifications
# POST   /api/v1/tenders/{tender_id}/clarifications
# GET    /api/v1/tenders/{tender_id}/clarifications/export
# GET    /api/v1/tenders/{tender_id}/clarifications/{clarification_id}
# PATCH  /api/v1/tenders/{tender_id}/clarifications/{clarification_id}
# DELETE /api/v1/tenders/{tender_id}/clarifications/{clarification_id}
# POST   /api/v1/tenders/{tender_id}/clarifications/{clarification_id}/acceptance
# POST   /api/v1/tenders/{tender_id}/clarifications/{clarification_id}/follow-up
# POST   /api/v1/tenders/{tender_id}/clarifications/{clarification_id}/issue
# POST   /api/v1/tenders/{tender_id}/clarifications/{clarification_id}/response

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Authoring clarifications"}
HTTP 201
[Captures]
tender: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender}}/acceptance
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{}
HTTP 200

PUT {{base_url}}/api/v1/tenders/{{tender}}/classification
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"regime": "public", "structure": "design_build"}
HTTP 200

POST {{base_url}}/api/v1/tenders/{{tender}}/workflows
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"workflow_id": "{{wf_published}}"}
HTTP 201

# A company question needs its department; a counterparty item has none.
POST {{base_url}}/api/v1/tenders/{{tender}}/clarifications
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"kind": "company_question", "question": "Q?"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "CLARIFICATION_DIRECTION_INVALID"

POST {{base_url}}/api/v1/tenders/{{tender}}/clarifications
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"kind": "counterparty_item", "question": "Bulletin", "raised_by_department_id": "{{dept_eng}}"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "CLARIFICATION_DIRECTION_INVALID"

POST {{base_url}}/api/v1/tenders/{{tender}}/clarifications
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"kind": "company_question", "question": "Not my department.", "raised_by_department_id": "{{dept_eng}}"}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/tenders/{{tender}}/clarifications
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
{"kind": "company_question", "question": "Q?", "raised_by_department_id": "{{dept_eng}}"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender}}/clarifications
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"kind": "company_question", "question": "Which damages rate applies?", "raised_by_department_id": "{{dept_eng}}", "reference": "ITT 4.2"}
HTTP 201
[Asserts]
jsonpath "$.state" == "drafted"
jsonpath "$.question" == "Which damages rate applies?"
jsonpath "$.reference" == "ITT 4.2"
jsonpath "$.from_counterparty" == false
jsonpath "$.raised_by_department_id" == "{{dept_eng}}"
[Captures]
q1: jsonpath "$.id"
q1_rv: jsonpath "$.record_version"

POST {{base_url}}/api/v1/tenders/{{tender}}/clarifications
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"kind": "company_question", "question": "Is the site visit mandatory?", "raised_by_department_id": "{{dept_eng}}", "confidential": true}
HTTP 201
[Asserts]
jsonpath "$.confidential" == true
[Captures]
q2: jsonpath "$.id"
q2_rv: jsonpath "$.record_version"

POST {{base_url}}/api/v1/tenders/{{tender}}/clarifications
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"kind": "company_question", "question": "Which programme format?", "raised_by_department_id": "{{dept_eng}}"}
HTTP 201
[Captures]
q3: jsonpath "$.id"
q3_rv: jsonpath "$.record_version"

POST {{base_url}}/api/v1/tenders/{{tender}}/clarifications
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"kind": "counterparty_item", "question": "Bulletin 1."}
HTTP 201
[Asserts]
jsonpath "$.state" == "issued"
jsonpath "$.from_counterparty" == true
[Captures]
bulletin: jsonpath "$.id"
bulletin_rv: jsonpath "$.record_version"

# Lists, filters and reads.
GET {{base_url}}/api/v1/tenders/{{tender}}/clarifications
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 4

GET {{base_url}}/api/v1/tenders/{{tender}}/clarifications?from_counterparty=true
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].id" == "{{bulletin}}"

GET {{base_url}}/api/v1/tenders/{{tender}}/clarifications?limit=2
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 2
jsonpath "$.next_cursor" isString

GET {{base_url}}/api/v1/tenders/{{tender}}/clarifications?state=lost
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/clarifications
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender}}/clarifications/{{q1}}
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.id" == "{{q1}}"
jsonpath "$.chain" count == 1
jsonpath "$.chain[0].state" == "drafted"

GET {{base_url}}/api/v1/tenders/{{tender}}/clarifications/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "CLARIFICATION_NOT_FOUND"

# An edit of a drafted question.
PATCH {{base_url}}/api/v1/tenders/{{tender}}/clarifications/{{q1}}
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
{"record_version": {{q1_rv}}, "question": "Which liquidated damages rate applies?", "confidential": false, "reference": "ITT 4.3"}
HTTP 200
[Asserts]
jsonpath "$.question" == "Which liquidated damages rate applies?"
jsonpath "$.reference" == "ITT 4.3"
[Captures]
q1_rv: jsonpath "$.record_version"

PATCH {{base_url}}/api/v1/tenders/{{tender}}/clarifications/{{q1}}
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
{"record_version": {{q1_rv}}, "impact": "price"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "CLARIFICATION_STATE_CONFLICT"

PATCH {{base_url}}/api/v1/tenders/{{tender}}/clarifications/{{q1}}
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
{"record_version": 99, "question": "Stale."}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "OPTIMISTIC_LOCK_CONFLICT"

# Issue: a clarification Submission record issues q1; the issue route adds q3 to it.
POST {{base_url}}/api/v1/tenders/{{tender}}/clarifications/{{q3}}/issue
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"submission_id": "{{newUuid}}", "record_version": {{q3_rv}}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "SUBMISSION_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{tender}}/submissions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"kind": "clarification", "channel": "email", "sent_at": "{{newDate}}", "clarification_item_ids": ["{{q1}}"]}
HTTP 201
[Captures]
submission: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender}}/clarifications/{{q3}}/issue
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"submission_id": "{{submission}}", "record_version": {{q3_rv}}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/tenders/{{tender}}/clarifications/{{q3}}/issue
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"submission_id": "{{submission}}", "record_version": {{q3_rv}}}
HTTP 200
[Asserts]
jsonpath "$.state" == "issued"
jsonpath "$.issued_in_submission_id" == "{{submission}}"
jsonpath "$.issued_at" isString

DELETE {{base_url}}/api/v1/tenders/{{tender}}/clarifications/{{q3}}?record_version=2
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "CLARIFICATION_NOT_DISCARDABLE"

GET {{base_url}}/api/v1/tenders/{{tender}}/clarifications/{{q1}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.state" == "issued"
[Captures]
q1_rv: jsonpath "$.record_version"

# A response, then a follow-up round.
POST {{base_url}}/api/v1/tenders/{{tender}}/clarifications/{{bulletin}}/response
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"response": "No.", "record_version": {{bulletin_rv}}}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "CLARIFICATION_STATE_CONFLICT"

POST {{base_url}}/api/v1/tenders/{{tender}}/clarifications/{{q1}}/response
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"response": "Clause 8.7.", "impact": "none", "record_version": {{q1_rv}}, "responded_at": "2026-05-01T10:00:00Z"}
HTTP 200
[Asserts]
jsonpath "$.state" == "responded"
jsonpath "$.response" == "Clause 8.7."
jsonpath "$.impact" == "none"
jsonpath "$.responded_at" == "2026-05-01T10:00:00Z"
[Captures]
q1_rv: jsonpath "$.record_version"

POST {{base_url}}/api/v1/tenders/{{tender}}/clarifications/{{q1}}/follow-up
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"question": "Is the cap 10%?", "raised_by_department_id": "{{dept_eng}}", "record_version": {{q1_rv}}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/tenders/{{tender}}/clarifications/{{q1}}/follow-up
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"question": "Is the cap 10%?", "raised_by_department_id": "{{dept_eng}}", "record_version": {{q1_rv}}}
HTTP 201
[Captures]
q1_follow_up: jsonpath "$.follow_up.id"
[Asserts]
jsonpath "$.previous.state" == "followed_up"
jsonpath "$.follow_up.state" == "drafted"
jsonpath "$.follow_up.parent_item_id" == "{{q1}}"
jsonpath "$.follow_up.chain" not exists

GET {{base_url}}/api/v1/tenders/{{tender}}/clarifications/{{q1_follow_up}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
HTTP 200
[Asserts]
jsonpath "$.chain" count == 2

POST {{base_url}}/api/v1/tenders/{{tender}}/clarifications/{{newUuid}}/follow-up
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"question": "Q?", "raised_by_department_id": "{{dept_eng}}", "record_version": 1}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "CLARIFICATION_NOT_FOUND"

# A counterparty item is accepted with a note. The Idempotency-Key is optional
# (LLD §5.2.3.6.8): an acceptance without one reaches the state check.
POST {{base_url}}/api/v1/tenders/{{tender}}/clarifications/{{q2}}/acceptance
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"record_version": {{q2_rv}}}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "CLARIFICATION_STATE_CONFLICT"

POST {{base_url}}/api/v1/tenders/{{tender}}/clarifications/{{q2}}/acceptance
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"record_version": {{q2_rv}}}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "CLARIFICATION_STATE_CONFLICT"

POST {{base_url}}/api/v1/tenders/{{tender}}/clarifications/{{bulletin}}/acceptance
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"note": "Programme updated.", "record_version": {{bulletin_rv}}}
HTTP 200
[Asserts]
jsonpath "$.state" == "accepted"
jsonpath "$.acceptance_note" == "Programme updated."
jsonpath "$.accepted_at" isString

# The client's copy of the Register, whole and for one round.
GET {{base_url}}/api/v1/tenders/{{tender}}/clarifications/export
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
Content-Type: application/vnd.openxmlformats-officedocument.spreadsheetml.sheet
Content-Disposition: attachment; filename="clarification-register.xlsx"
[Asserts]
bytes startsWith hex,504b0304;

GET {{base_url}}/api/v1/tenders/{{tender}}/clarifications/export?round=1
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
Content-Disposition: attachment; filename="clarification-register-round-1.xlsx"

GET {{base_url}}/api/v1/tenders/{{tender}}/clarifications/export?vendor_id={{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 400
[Asserts]
jsonpath "$.validationErrors[0].field" == "package_id"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/clarifications/export
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 404

# A drafted item is discarded under its record version.
DELETE {{base_url}}/api/v1/tenders/{{tender}}/clarifications/{{q2}}?record_version=99
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "OPTIMISTIC_LOCK_CONFLICT"

DELETE {{base_url}}/api/v1/tenders/{{tender}}/clarifications/{{q2}}
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

DELETE {{base_url}}/api/v1/tenders/{{tender}}/clarifications/{{q2}}?record_version={{q2_rv}}
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
HTTP 204

GET {{base_url}}/api/v1/tenders/{{tender}}/clarifications/{{q2}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "CLARIFICATION_NOT_FOUND"
