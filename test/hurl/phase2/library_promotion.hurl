# Library promotion: an approved content version becomes an approved answer in
# the Company Records content library (stubbed by test/stubs/company-records).
# Release phase 2: run.sh globs this folder, as DeployedPhase is 2.
#
# POST /api/v1/tenders/{tender_id}/sections/{section_id}/versions/{version_id}/library-promotion
#
# Tender A is unrestricted and open: the Tender Admin and a department approver
# promote, and the refusals of the route are read there. Tender B is restricted:
# an open one refuses promotion, a closed one is promoted by a Tender Admin with
# cleaned text, which the stub marks by answering version 7.
# The workflow stubs hand the authoring Steps to the Eng preparator b101 and the
# Eng reviewer b102 (test/stubs/workflow-execution/authoring-steps.json).

# ---- Tender A: approved content on an open, unrestricted Tender.
POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Library promotion A"}
HTTP 201
[Captures]
tender_a: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender_a}}/acceptance
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{}
HTTP 200

PUT {{base_url}}/api/v1/tenders/{{tender_a}}/classification
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"regime": "public", "structure": "design_build"}
HTTP 200

POST {{base_url}}/api/v1/tenders/{{tender_a}}/workflows
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"workflow_id": "{{wf_published}}"}
HTTP 201

GET {{base_url}}/api/v1/tenders/{{tender_a}}/deliverables
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Captures]
deliverable_a: jsonpath "$.items[0].id"

GET {{base_url}}/api/v1/tenders/{{tender_a}}/deliverables/{{deliverable_a}}/sections
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Captures]
scope_a: jsonpath "$.items[0].id"
method_a: jsonpath "$.items[1].id"

PUT {{base_url}}/api/v1/tenders/{{tender_a}}/sections/{{scope_a}}/draft
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
{"text": "Scope with liquidated damages.", "record_version": 0}
HTTP 200

POST {{base_url}}/api/v1/tenders/{{tender_a}}/sections/{{scope_a}}/versions
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"source": "draft", "section_record_version": 1, "draft_record_version": 1}
HTTP 201
[Captures]
version_a: jsonpath "$.content_version.id"

PUT {{base_url}}/api/v1/tenders/{{tender_a}}/sections/{{method_a}}/draft
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
{"text": "Method.", "record_version": 0}
HTTP 200

POST {{base_url}}/api/v1/tenders/{{tender_a}}/sections/{{method_a}}/versions
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"source": "draft", "section_record_version": 1, "draft_record_version": 1}
HTTP 201

# Nothing is approved yet, so the version is refused.
POST {{base_url}}/api/v1/tenders/{{tender_a}}/sections/{{scope_a}}/versions/{{version_a}}/library-promotion
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Scope answer", "owning_department_id": "{{dept_eng}}", "valid_until": "2030-01-01"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "CONTENT_NOT_APPROVED"

GET {{base_url}}/api/v1/tenders/{{tender_a}}/deliverables/{{deliverable_a}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Captures]
rv_a: jsonpath "$.record_version"

POST {{base_url}}/api/v1/tenders/{{tender_a}}/deliverables/{{deliverable_a}}/review-submission
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"record_version": {{rv_a}}}
HTTP 200

GET {{base_url}}/api/v1/tenders/{{tender_a}}/sections/{{scope_a}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Captures]
scope_rv_a: jsonpath "$.record_version"

POST {{base_url}}/api/v1/tenders/{{tender_a}}/sections/{{scope_a}}/reviews
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b102
x-departments: {{dept_eng}}:reviewer
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"tier": 2, "outcome": "approve", "content_version_id": "{{version_a}}", "section_record_version": {{scope_rv_a}}}
HTTP 200
[Asserts]
jsonpath "$.deliverable_state" == "approved"

# An unknown version and a version of another Section are not found.
POST {{base_url}}/api/v1/tenders/{{tender_a}}/sections/{{scope_a}}/versions/{{newUuid}}/library-promotion
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Scope answer", "owning_department_id": "{{dept_eng}}", "valid_until": "2030-01-01"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "CONTENT_VERSION_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{tender_a}}/sections/{{method_a}}/versions/{{version_a}}/library-promotion
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Scope answer", "owning_department_id": "{{dept_eng}}", "valid_until": "2030-01-01"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "CONTENT_VERSION_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{newUuid}}/sections/{{scope_a}}/versions/{{version_a}}/library-promotion
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Scope answer", "owning_department_id": "{{dept_eng}}", "valid_until": "2030-01-01"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# Request shape and role refusals.
POST {{base_url}}/api/v1/tenders/{{tender_a}}/sections/{{scope_a}}/versions/{{version_a}}/library-promotion
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"title": "Scope answer", "owning_department_id": "{{dept_eng}}", "valid_until": "2030-01-01"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender_a}}/sections/{{scope_a}}/versions/{{version_a}}/library-promotion
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "", "owning_department_id": "{{dept_eng}}", "valid_until": "2030-01-01"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_a}}/sections/{{scope_a}}/versions/{{version_a}}/library-promotion
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Scope answer", "owning_department_id": "{{dept_eng}}"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "LIBRARY_VALIDITY_REQUIRED"

# Text is refused on a Tender that is not a closed restricted one.
POST {{base_url}}/api/v1/tenders/{{tender_a}}/sections/{{scope_a}}/versions/{{version_a}}/library-promotion
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Scope answer", "owning_department_id": "{{dept_eng}}", "valid_until": "2030-01-01", "text": "Cleaned answer text for the library."}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

# A member who is neither an approver nor a Tender Admin, and an approver who
# names a department they do not approve for.
POST {{base_url}}/api/v1/tenders/{{tender_a}}/sections/{{scope_a}}/versions/{{version_a}}/library-promotion
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Scope answer", "owning_department_id": "{{dept_eng}}", "valid_until": "2030-01-01"}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/tenders/{{tender_a}}/sections/{{scope_a}}/versions/{{version_a}}/library-promotion
x-tenant-id: {{tenant}}
x-user-id: {{eng_approver}}
x-departments: {{dept_eng}}:approver
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Scope answer", "owning_department_id": "{{dept_fin}}", "valid_until": "2030-01-01"}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

# A Company Records Service that does not answer is a retryable refusal; it
# leaves the content version unpromoted.
POST {{base_url}}/api/v1/tenders/{{tender_a}}/sections/{{scope_a}}/versions/{{version_a}}/library-promotion
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "company-records-down", "owning_department_id": "{{dept_eng}}", "valid_until": "2030-01-01"}
HTTP 503
[Asserts]
jsonpath "$.errorCode" == "COMPANY_RECORDS_UNAVAILABLE"

# The department approver promotes; the library item comes from the stub.
POST {{base_url}}/api/v1/tenders/{{tender_a}}/sections/{{scope_a}}/versions/{{version_a}}/library-promotion
x-tenant-id: {{tenant}}
x-user-id: {{eng_approver}}
x-departments: {{dept_eng}}:approver
x-auth-time: {{newDate}}
Idempotency-Key: promote-{{version_a}}
{"title": "Scope answer", "owning_department_id": "{{dept_eng}}", "review_by": "2030-01-01"}
HTTP 201
[Asserts]
jsonpath "$.content_version_id" == "{{version_a}}"
jsonpath "$.item_id" == "0198c0a2-0000-7000-8000-0000000000e1"
jsonpath "$.library_item_version_id" == "0198c0a2-0000-7000-8000-0000000000e2"
jsonpath "$.version_no" == 1
jsonpath "$.promoted_at" isIsoDate

# The same key replays the stored 201; a new key for the same content version answers 200 with the same body.
POST {{base_url}}/api/v1/tenders/{{tender_a}}/sections/{{scope_a}}/versions/{{version_a}}/library-promotion
x-tenant-id: {{tenant}}
x-user-id: {{eng_approver}}
x-departments: {{dept_eng}}:approver
x-auth-time: {{newDate}}
Idempotency-Key: promote-{{version_a}}
{"title": "Scope answer", "owning_department_id": "{{dept_eng}}", "review_by": "2030-01-01"}
HTTP 201
[Asserts]
jsonpath "$.item_id" == "0198c0a2-0000-7000-8000-0000000000e1"
jsonpath "$.version_no" == 1

POST {{base_url}}/api/v1/tenders/{{tender_a}}/sections/{{scope_a}}/versions/{{version_a}}/library-promotion
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Scope answer again", "owning_department_id": "{{dept_eng}}", "valid_until": "2030-01-01"}
HTTP 200
[Asserts]
jsonpath "$.content_version_id" == "{{version_a}}"
jsonpath "$.item_id" == "0198c0a2-0000-7000-8000-0000000000e1"
jsonpath "$.library_item_version_id" == "0198c0a2-0000-7000-8000-0000000000e2"
jsonpath "$.version_no" == 1

# Another tenant has no such Tender.
POST {{base_url}}/api/v1/tenders/{{tender_a}}/sections/{{scope_a}}/versions/{{version_a}}/library-promotion
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Scope answer", "owning_department_id": "{{dept_eng}}", "valid_until": "2030-01-01"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# ---- Tender B: approved content, then restricted.
POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Library promotion B"}
HTTP 201
[Captures]
tender_b: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender_b}}/acceptance
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{}
HTTP 200

PUT {{base_url}}/api/v1/tenders/{{tender_b}}/classification
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"regime": "public", "structure": "design_build"}
HTTP 200

POST {{base_url}}/api/v1/tenders/{{tender_b}}/workflows
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"workflow_id": "{{wf_published}}"}
HTTP 201

GET {{base_url}}/api/v1/tenders/{{tender_b}}/deliverables
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Captures]
deliverable_b: jsonpath "$.items[0].id"

GET {{base_url}}/api/v1/tenders/{{tender_b}}/deliverables/{{deliverable_b}}/sections
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Captures]
scope_b: jsonpath "$.items[0].id"
method_b: jsonpath "$.items[1].id"

PUT {{base_url}}/api/v1/tenders/{{tender_b}}/sections/{{scope_b}}/draft
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
{"text": "Scope naming the client by name.", "record_version": 0}
HTTP 200

POST {{base_url}}/api/v1/tenders/{{tender_b}}/sections/{{scope_b}}/versions
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"source": "draft", "section_record_version": 1, "draft_record_version": 1}
HTTP 201
[Captures]
version_b: jsonpath "$.content_version.id"

PUT {{base_url}}/api/v1/tenders/{{tender_b}}/sections/{{method_b}}/draft
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
{"text": "Method.", "record_version": 0}
HTTP 200

POST {{base_url}}/api/v1/tenders/{{tender_b}}/sections/{{method_b}}/versions
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"source": "draft", "section_record_version": 1, "draft_record_version": 1}
HTTP 201

GET {{base_url}}/api/v1/tenders/{{tender_b}}/deliverables/{{deliverable_b}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Captures]
rv_b: jsonpath "$.record_version"

POST {{base_url}}/api/v1/tenders/{{tender_b}}/deliverables/{{deliverable_b}}/review-submission
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"record_version": {{rv_b}}}
HTTP 200

GET {{base_url}}/api/v1/tenders/{{tender_b}}/sections/{{scope_b}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Captures]
scope_rv_b: jsonpath "$.record_version"

POST {{base_url}}/api/v1/tenders/{{tender_b}}/sections/{{scope_b}}/reviews
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b102
x-departments: {{dept_eng}}:reviewer
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"tier": 2, "outcome": "approve", "content_version_id": "{{version_b}}", "section_record_version": {{scope_rv_b}}}
HTTP 200
[Asserts]
jsonpath "$.deliverable_state" == "approved"

PUT {{base_url}}/api/v1/tenders/{{tender_b}}/restriction
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"retained_grants": [{"user_id": "{{grant_approve_user}}", "access_level": "approve", "reason": "approves the answers"}]}
HTTP 200
[Asserts]
jsonpath "$.tender.restricted" == true

# An open restricted Tender refuses promotion, with or without text.
POST {{base_url}}/api/v1/tenders/{{tender_b}}/sections/{{scope_b}}/versions/{{version_b}}/library-promotion
x-tenant-id: {{tenant}}
x-user-id: {{grant_approve_user}}
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Restricted answer", "owning_department_id": "{{dept_eng}}", "valid_until": "2030-01-01"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "LIBRARY_PROMOTION_RESTRICTED"

POST {{base_url}}/api/v1/tenders/{{tender_b}}/sections/{{scope_b}}/versions/{{version_b}}/library-promotion
x-tenant-id: {{tenant}}
x-user-id: {{grant_approve_user}}
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Restricted answer", "owning_department_id": "{{dept_eng}}", "valid_until": "2030-01-01", "text": "Cleaned answer text for the library."}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "LIBRARY_PROMOTION_RESTRICTED"

# The counterparty withdraws, which closes the Tender.
POST {{base_url}}/api/v1/tenders/{{tender_b}}/counterparty-withdrawal
x-tenant-id: {{tenant}}
x-user-id: {{grant_approve_user}}
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"party": "The client", "reason": "The client withdrew the enquiry."}
HTTP 200
[Asserts]
jsonpath "$.tender.state" == "withdrawn"

# On a closed restricted Tender the text is required and only a Tender Admin promotes.
POST {{base_url}}/api/v1/tenders/{{tender_b}}/sections/{{scope_b}}/versions/{{version_b}}/library-promotion
x-tenant-id: {{tenant}}
x-user-id: {{grant_approve_user}}
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Restricted answer", "owning_department_id": "{{dept_eng}}", "valid_until": "2030-01-01"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_b}}/sections/{{scope_b}}/versions/{{version_b}}/library-promotion
x-tenant-id: {{tenant}}
x-user-id: {{grant_approve_user}}
x-departments: {{dept_eng}}:approver
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Restricted answer", "owning_department_id": "{{dept_eng}}", "valid_until": "2030-01-01", "text": "Cleaned answer text for the library."}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/tenders/{{tender_b}}/sections/{{scope_b}}/versions/{{version_b}}/library-promotion
x-tenant-id: {{tenant}}
x-user-id: {{grant_approve_user}}
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
Idempotency-Key: promote-{{version_b}}
{"title": "Restricted answer", "owning_department_id": "{{dept_eng}}", "valid_until": "2030-01-01", "text": "Cleaned answer text for the library."}
HTTP 201
[Asserts]
jsonpath "$.content_version_id" == "{{version_b}}"
jsonpath "$.item_id" == "0198c0a2-0000-7000-8000-0000000000e3"
jsonpath "$.library_item_version_id" == "0198c0a2-0000-7000-8000-0000000000e4"
jsonpath "$.version_no" == 7

POST {{base_url}}/api/v1/tenders/{{tender_b}}/sections/{{scope_b}}/versions/{{version_b}}/library-promotion
x-tenant-id: {{tenant}}
x-user-id: {{grant_approve_user}}
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Restricted answer", "owning_department_id": "{{dept_eng}}", "valid_until": "2030-01-01", "text": "Cleaned answer text for the library."}
HTTP 200
[Asserts]
jsonpath "$.library_item_version_id" == "0198c0a2-0000-7000-8000-0000000000e4"
jsonpath "$.version_no" == 7
