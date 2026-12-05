# The compliance register: matrix items and contract-review deviations, their
# reads, edits, withdrawal and restore.
#
# GET   /api/v1/tenders/{tender_id}/compliance-items
# POST  /api/v1/tenders/{tender_id}/compliance-items
# GET   /api/v1/tenders/{tender_id}/compliance-items/{item_id}
# PATCH /api/v1/tenders/{tender_id}/compliance-items/{item_id}
# POST  /api/v1/tenders/{tender_id}/compliance-items/{item_id}/withdraw
# POST  /api/v1/tenders/{tender_id}/compliance-items/{item_id}/restore
#
# Callers: the Tender Admin; a Tender BD member (broad standing); a Contracts
# member who is also in Tender BD (standing plus the contract review); a
# Contracts-only member, who has no standing on a Tender none of whose
# Deliverables the department owns.

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"title": "Compliance register works"}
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

# A matrix item by Tender BD; the same key answers the same item.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
x-auth-time: {{auth_time}}
Idempotency-Key: matrix-{{tender_id}}
{"from_contract_review": false, "statement": "complies", "requirement": "Warranty of ten years"}
HTTP 201
[Asserts]
jsonpath "$.statement" == "complies"
jsonpath "$.requirement" == "Warranty of ten years"
jsonpath "$.recorded_by_user_id" == "{{bd_user}}"
jsonpath "$.tender_id" == "{{tender_id}}"
jsonpath "$.record_version" == 1
jsonpath "$.withdrawn_at" == null
[Captures]
matrix_id: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
x-auth-time: {{auth_time}}
Idempotency-Key: matrix-{{tender_id}}
{"from_contract_review": false, "statement": "complies", "requirement": "Warranty of ten years"}
HTTP 201
[Asserts]
jsonpath "$.id" == "{{matrix_id}}"

# A deviation from the contract review, by a Contracts member.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items
x-tenant-id: {{tenant}}
x-user-id: {{contracts_approver}}
x-departments: {{dept_bd}}:preparator,{{dept_contracts}}:preparator
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"from_contract_review": true, "statement": "deviates", "requirement": "Payment within 120 days", "field_key": "payment_days",
 "position_result": "beyond", "handling": "accept", "company_statement": "We ask for 60 days", "qualification_wording": "Payment within 60 days"}
HTTP 201
[Asserts]
jsonpath "$.from_contract_review" == true
jsonpath "$.field_key" == "payment_days"
jsonpath "$.qualification_wording" == "Payment within 60 days"
jsonpath "$.company_statement" == "We ask for 60 days"
[Captures]
deviation_id: jsonpath "$.id"
deviation_version: jsonpath "$.record_version"

# Refusals of the create.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"from_contract_review": true, "statement": "deviates", "requirement": "r"}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"from_contract_review": false, "statement": "complies", "requirement": "r", "position_result": "beyond"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "COMPLIANCE_FIELDS_INVALID"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
{"from_contract_review": false, "statement": "complies", "requirement": "Warranty"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"statement": "complies"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-departments: {{dept_contracts}}:preparator
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"from_contract_review": false, "statement": "complies", "requirement": "Warranty"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# The list pages by item id and filters by statement and origin.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 2
jsonpath "$.items[1].requirement" == "Payment within 120 days"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items?limit=1
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.next_cursor" isString
[Captures]
next: jsonpath "$.next_cursor"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
[Query]
limit: 1
cursor: {{next}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].id" == "{{deviation_id}}"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items?statement=deviates&from_contract_review=true
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1

GET {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items?statement=maybe
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items?cursor=@@
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "INVALID_CURSOR"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/compliance-items
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# One item.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items/{{matrix_id}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.id" == "{{matrix_id}}"
jsonpath "$.requirement" == "Warranty of ten years"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "COMPLIANCE_ITEM_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items/x
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "COMPLIANCE_ITEM_NOT_FOUND"

# The Contracts member edits the deviation; a null clears a field.
PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items/{{deviation_id}}
x-tenant-id: {{tenant}}
x-user-id: {{contracts_approver}}
x-departments: {{dept_bd}}:preparator,{{dept_contracts}}:preparator
x-auth-time: {{auth_time}}
{"record_version": {{deviation_version}}, "field_key": null, "statement": "clarifies", "handling": "accept",
 "requirement": "Payment within 90 days", "company_statement": "We accept 90 days"}
HTTP 200
[Asserts]
jsonpath "$.field_key" == null
jsonpath "$.statement" == "clarifies"
jsonpath "$.requirement" == "Payment within 90 days"
jsonpath "$.qualification_wording" == "Payment within 60 days"
jsonpath "$.record_version" > {{deviation_version}}
[Captures]
updated_version: jsonpath "$.record_version"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items/{{deviation_id}}
x-tenant-id: {{tenant}}
x-user-id: {{contracts_approver}}
x-departments: {{dept_bd}}:preparator,{{dept_contracts}}:preparator
x-auth-time: {{auth_time}}
{"record_version": {{deviation_version}}, "statement": "complies"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "OPTIMISTIC_LOCK_CONFLICT"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items/{{deviation_id}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
x-auth-time: {{auth_time}}
{"record_version": {{updated_version}}, "statement": "complies"}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
{"record_version": 1}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "COMPLIANCE_ITEM_NOT_FOUND"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items/{{deviation_id}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
{"statement": "complies"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

# Withdraw hides the item; restore brings it back; each refuses a second time.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items/{{deviation_id}}/withdraw
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
x-auth-time: {{auth_time}}
{"record_version": {{updated_version}}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items/{{deviation_id}}/withdraw
x-tenant-id: {{tenant}}
x-user-id: {{contracts_approver}}
x-departments: {{dept_bd}}:preparator,{{dept_contracts}}:preparator
x-auth-time: {{auth_time}}
{}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items/{{deviation_id}}/withdraw
x-tenant-id: {{tenant}}
x-user-id: {{contracts_approver}}
x-departments: {{dept_bd}}:preparator,{{dept_contracts}}:preparator
x-auth-time: {{auth_time}}
{"record_version": {{updated_version}}}
HTTP 200
[Asserts]
jsonpath "$.withdrawn_at" exists
jsonpath "$.withdrawn_by_user_id" == "{{contracts_approver}}"
[Captures]
withdrawn_version: jsonpath "$.record_version"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items/{{deviation_id}}/withdraw
x-tenant-id: {{tenant}}
x-user-id: {{contracts_approver}}
x-departments: {{dept_bd}}:preparator,{{dept_contracts}}:preparator
x-auth-time: {{auth_time}}
{"record_version": {{withdrawn_version}}}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "COMPLIANCE_ITEM_STATE_INVALID"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1

GET {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items?include_withdrawn=true
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 2

POST {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items/{{deviation_id}}/restore
x-tenant-id: {{tenant}}
x-user-id: {{contracts_approver}}
x-departments: {{dept_bd}}:preparator,{{dept_contracts}}:preparator
x-auth-time: {{auth_time}}
{"record_version": {{withdrawn_version}}}
HTTP 200
[Asserts]
jsonpath "$.withdrawn_at" == null
jsonpath "$.withdrawn_by_user_id" == null
[Captures]
restored_version: jsonpath "$.record_version"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items/{{deviation_id}}/restore
x-tenant-id: {{tenant}}
x-user-id: {{contracts_approver}}
x-departments: {{dept_bd}}:preparator,{{dept_contracts}}:preparator
x-auth-time: {{auth_time}}
{"record_version": {{restored_version}}}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "COMPLIANCE_ITEM_STATE_INVALID"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items/{{deviation_id}}/restore
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
x-auth-time: {{auth_time}}
{"record_version": {{restored_version}}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

# A closed Tender takes no new item.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/counterparty-withdrawal
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"party": "Client", "reason": "budget cut", "reason_category": "budget"}
HTTP 200

POST {{base_url}}/api/v1/tenders/{{tender_id}}/compliance-items
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"from_contract_review": false, "statement": "complies", "requirement": "Warranty"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "TENDER_CLOSED"
