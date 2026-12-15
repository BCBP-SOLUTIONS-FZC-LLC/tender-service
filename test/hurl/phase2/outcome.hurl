# The outcome record of a Tender: written when the Tender reaches Won or a
# closed state, read through one route.
# Release phase 2: run.sh globs this folder, as DeployedPhase is 2.
#
# A Tender rejected at intake is the closed Tender the blackbox stack can
# reach; the Won and Contracted records follow a submitted offer, which the
# stack does not reach, so those finals are covered by the database suite.
#
# GET /api/v1/tenders/{tender_id}/outcome
#
# Callers: the Tender Admin; a Tender/BD member; a person with no standing.

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Outcome work", "estimated_value": "250000", "estimated_value_currency": "AED"}
HTTP 201
[Captures]
tender_id: jsonpath "$.id"

# A Tender that has not closed has no outcome record.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/outcome
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "OUTCOME_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/rejection
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"rationale": "Not our trade."}
HTTP 200

# The rejection wrote the record in the same transaction.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/outcome
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.id" isString
jsonpath "$.tender_id" == "{{tender_id}}"
jsonpath "$.final_state" == "rejected"
jsonpath "$.closed_on" isString
jsonpath "$.estimated_value" == "250000.00"
jsonpath "$.currency" == "AED"
jsonpath "$.awarded_value" not exists
jsonpath "$.competitors" count == 0
jsonpath "$.record_version" >= 1
jsonpath "$.restricted" not exists
jsonpath "$.chain_seq" not exists

GET {{base_url}}/api/v1/tenders/{{tender_id}}/outcome
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
HTTP 200
[Asserts]
jsonpath "$.final_state" == "rejected"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/outcome
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/outcome
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# A Tender of another tenant is not found.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/outcome
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"
