# The joint-venture partners of a Tender: list, creation, update and removal.
# Release phase 2: run.sh does not glob this folder until DeployedPhase is 2.
#
# GET    /api/v1/tenders/{tender_id}/partners
# POST   /api/v1/tenders/{tender_id}/partners
# PATCH  /api/v1/tenders/{tender_id}/partners/{partner_id}
# DELETE /api/v1/tenders/{tender_id}/partners/{partner_id}?entry_version=
#
# Callers: the Tender Admin; a Tender BD member; a member with no standing on the Tender.

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Partners work"}
HTTP 201
[Captures]
tender_id: jsonpath "$.id"

# A Tender with no partner lists none and the whole share is the company's.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/partners
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.partners" count == 0
jsonpath "$.company_share_pct" == 100

# The lead partner; the same key answers the same entry.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/partners
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: lead-{{tender_id}}
{"organisation": "Acme Civil LLC", "share_pct": 40, "lead": true, "contact_name": "Sam Partner"}
HTTP 201
[Asserts]
jsonpath "$.organisation" == "Acme Civil LLC"
jsonpath "$.lead" == true
jsonpath "$.entry_version" == 1
jsonpath "$.contributions" count == 0
jsonpath "$.removed_at" not exists
[Captures]
lead_id: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/partners
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: lead-{{tender_id}}
{"organisation": "Acme Civil LLC", "share_pct": 40, "lead": true, "contact_name": "Sam Partner"}
HTTP 201
[Asserts]
jsonpath "$.id" == {{lead_id}}

# The same key with another body is a reused key.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/partners
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: lead-{{tender_id}}
{"organisation": "Other", "share_pct": 5, "lead": false}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REUSED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/partners
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: member-{{tender_id}}
{"organisation": "Beta Marine WLL", "share_pct": 30.5, "lead": false}
HTTP 201
[Captures]
member_id: jsonpath "$.id"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/partners
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.partners" count == 2
jsonpath "$.company_share_pct" == 29.5

# A second lead and a total above 100 percent are rule violations.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/partners
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
Idempotency-Key: {{newUuid}}
{"organisation": "Second lead", "share_pct": 5, "lead": true}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "PARTNER_RULE_VIOLATED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/partners
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
Idempotency-Key: {{newUuid}}
{"organisation": "Too much", "share_pct": 30, "lead": false}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "PARTNER_RULE_VIOLATED"

# An update takes the entry version.
PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/partners/{{member_id}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"entry_version": 1, "share_pct": 35}
HTTP 200
[Asserts]
jsonpath "$.share_pct" == 35
jsonpath "$.entry_version" == 2

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/partners/{{member_id}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"entry_version": 1, "share_pct": 20}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "OPTIMISTIC_LOCK_CONFLICT"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/partners/{{member_id}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"share_pct": 20}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/partners/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"entry_version": 1, "share_pct": 20}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "PARTNER_NOT_FOUND"

# A removal keeps the entry; a second one is refused.
DELETE {{base_url}}/api/v1/tenders/{{tender_id}}/partners/{{member_id}}?entry_version=2
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
HTTP 200
[Asserts]
jsonpath "$.removed_by_user_id" == "{{bd_user}}"
jsonpath "$.removed_at" exists
jsonpath "$.entry_version" == 3

DELETE {{base_url}}/api/v1/tenders/{{tender_id}}/partners/{{member_id}}?entry_version=3
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "PARTNER_REMOVED"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/partners/{{member_id}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"entry_version": 3, "lead": false}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "PARTNER_REMOVED"

DELETE {{base_url}}/api/v1/tenders/{{tender_id}}/partners/{{lead_id}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

DELETE {{base_url}}/api/v1/tenders/{{tender_id}}/partners/{{lead_id}}?entry_version=7
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "OPTIMISTIC_LOCK_CONFLICT"

# The removed entry is listed and its share is the company's again.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/partners
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.partners" count == 2
jsonpath "$.partners[1].removed_at" exists
jsonpath "$.company_share_pct" == 60

# Request shape refusals.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/partners
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
{"organisation": "No key", "share_pct": 1, "lead": false}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/partners
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
Idempotency-Key: {{newUuid}}
{"organisation": "Bad share", "share_pct": 101, "lead": false}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

# A caller with no standing on the Tender.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/partners
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-departments: {{dept_contracts}}:preparator
Idempotency-Key: {{newUuid}}
{"organisation": "Outsider", "share_pct": 1, "lead": false}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/partners
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"
