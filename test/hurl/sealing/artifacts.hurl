# Artifacts and the Deliverable approval. A render needs a Deliverable awaiting
# approval, which needs an approve-tier node in the workflow; the stub workflow
# has none, and a seal also needs the approver's signature image over HTTPS and
# the tenant's sealing certificate chain, which the stack does not hold. The
# routes are covered on a fresh Deliverable: the list and the checks on their
# main path, the render, approval and artifact reads by their refusals.
#
# GET  /api/v1/tenders/{tender_id}/deliverables/{deliverable_id}/artifacts
# POST /api/v1/tenders/{tender_id}/deliverables/{deliverable_id}/artifacts
# POST /api/v1/tenders/{tender_id}/deliverables/{deliverable_id}/approval
# GET  /api/v1/tenders/{tender_id}/deliverables/{deliverable_id}/approval-checks
# GET  /api/v1/tenders/{tender_id}/artifacts/{artifact_id}
# GET  /api/v1/tenders/{tender_id}/artifacts/{artifact_id}/content

# A Tender with a started bid-preparation Stage and its offer Deliverable.
POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"title": "Sealing artifacts"}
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

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/classification
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
{"regime": "public", "structure": "design_build"}
HTTP 200

POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"workflow_id": "{{wf_published}}"}
HTTP 201

GET {{base_url}}/api/v1/tenders/{{tender_id}}/deliverables
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Captures]
deliverable_id: jsonpath "$.items[0].id"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/deliverables/{{deliverable_id}}/artifacts
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 0
jsonpath "$.next_cursor" == null

GET {{base_url}}/api/v1/tenders/{{tender_id}}/deliverables/{{deliverable_id}}/artifacts?state=voided
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 0

GET {{base_url}}/api/v1/tenders/{{tender_id}}/deliverables/{{deliverable_id}}/artifacts?state=lost
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/deliverables/{{newUuid}}/artifacts
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "DELIVERABLE_NOT_FOUND"

# The render.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/deliverables/{{deliverable_id}}/artifacts
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/deliverables/{{deliverable_id}}/artifacts
x-tenant-id: {{tenant}}
x-user-id: {{eng_preparator}}
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/deliverables/{{deliverable_id}}/artifacts
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "DELIVERABLE_NOT_AWAITING_APPROVAL"

# The checks before an approval.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/deliverables/{{deliverable_id}}/approval-checks
x-tenant-id: {{tenant}}
x-user-id: {{eng_approver}}
x-departments: {{dept_eng}}:approver
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.artifact_id" == null
jsonpath "$.rendered_hash" == null
jsonpath "$.is_compiled_offer" == false
jsonpath "$.price_decision_required" == false
jsonpath "$.outstanding_returnables" count == 0
jsonpath "$.expired_citations" count == 0

GET {{base_url}}/api/v1/tenders/{{tender_id}}/deliverables/{{deliverable_id}}/approval-checks
x-tenant-id: {{tenant}}
x-user-id: {{eng_preparator}}
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/deliverables/{{newUuid}}/approval-checks
x-tenant-id: {{tenant}}
x-user-id: {{eng_approver}}
x-departments: {{dept_eng}}:approver
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "DELIVERABLE_NOT_FOUND"

# The approval: a fresh sign-in, the artifact and its hash, a Deliverable awaiting approval.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/deliverables/{{deliverable_id}}/approval
x-tenant-id: {{tenant}}
x-user-id: {{eng_approver}}
x-departments: {{dept_eng}}:approver
x-auth-time: {{stale_auth_time}}
Idempotency-Key: {{newUuid}}
{"artifact_id": "{{newUuid}}", "rendered_hash": "0000000000000000000000000000000000000000000000000000000000000000", "outcome": "approved"}
HTTP 401
[Asserts]
jsonpath "$.errorCode" == "FRESH_AUTHENTICATION_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/deliverables/{{deliverable_id}}/approval
x-tenant-id: {{tenant}}
x-user-id: {{eng_approver}}
x-departments: {{dept_eng}}:approver
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"artifact_id": "{{newUuid}}"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/deliverables/{{deliverable_id}}/approval
x-tenant-id: {{tenant}}
x-user-id: {{eng_approver}}
x-departments: {{dept_eng}}:approver
x-auth-time: {{auth_time}}
{"artifact_id": "{{newUuid}}", "rendered_hash": "0000000000000000000000000000000000000000000000000000000000000000", "outcome": "approved"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

# The approver tier is checked before the caller's level (LLD §7.4.13 steps 2 and 3).
POST {{base_url}}/api/v1/tenders/{{tender_id}}/deliverables/{{deliverable_id}}/approval
x-tenant-id: {{tenant}}
x-user-id: {{eng_preparator}}
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"artifact_id": "{{newUuid}}", "rendered_hash": "0000000000000000000000000000000000000000000000000000000000000000", "outcome": "approved"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "DELIVERABLE_NOT_AWAITING_APPROVAL"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/deliverables/{{newUuid}}/approval
x-tenant-id: {{tenant}}
x-user-id: {{eng_approver}}
x-departments: {{dept_eng}}:approver
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"artifact_id": "{{newUuid}}", "rendered_hash": "0000000000000000000000000000000000000000000000000000000000000000", "outcome": "approved"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "DELIVERABLE_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/deliverables/{{deliverable_id}}/approval
x-tenant-id: {{tenant}}
x-user-id: {{eng_approver}}
x-departments: {{dept_eng}}:approver
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"artifact_id": "{{newUuid}}", "rendered_hash": "0000000000000000000000000000000000000000000000000000000000000000", "outcome": "approved"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "DELIVERABLE_NOT_AWAITING_APPROVAL"

# No artifact exists to read.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/artifacts/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "ARTIFACT_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/artifacts/{{newUuid}}/content
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "ARTIFACT_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/artifacts/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"
