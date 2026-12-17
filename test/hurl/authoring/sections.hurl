# Authoring: Deliverable and Section reads, drafts, submission, review submission,
# comments and the tier 2 approval, on one staged Tender. The stubs give the
# authoring preparator b101 the prepare step Eng/Prep and the reviewer b102 the
# review step Eng/Review of every instance (test/stubs/workflow-execution/authoring-steps.json).
#
# GET    /api/v1/tenders/{tender_id}/deliverables
# GET    /api/v1/tenders/{tender_id}/deliverables/{deliverable_id}
# GET    /api/v1/tenders/{tender_id}/deliverables/{deliverable_id}/sections
# GET    /api/v1/tenders/{tender_id}/sections/{section_id}
# GET    /api/v1/tenders/{tender_id}/sections/{section_id}/draft
# PUT    /api/v1/tenders/{tender_id}/sections/{section_id}/draft
# DELETE /api/v1/tenders/{tender_id}/sections/{section_id}/draft
# POST   /api/v1/tenders/{tender_id}/sections/{section_id}/versions
# GET    /api/v1/tenders/{tender_id}/sections/{section_id}/versions
# GET    /api/v1/tenders/{tender_id}/sections/{section_id}/versions/{version_id}
# POST   /api/v1/tenders/{tender_id}/deliverables/{deliverable_id}/review-submission
# GET    /api/v1/tenders/{tender_id}/sections/{section_id}/comments
# POST   /api/v1/tenders/{tender_id}/sections/{section_id}/comments
# PATCH  /api/v1/tenders/{tender_id}/sections/{section_id}/comments/{comment_id}
# POST   /api/v1/tenders/{tender_id}/sections/{section_id}/reviews
# GET    /api/v1/deliverable-work-items
# PATCH  /api/v1/tenders/{tender_id}/deliverables/{deliverable_id}

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Authoring sections"}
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
[Captures]
stage: jsonpath "$.stage.id"

# Deliverable reads.
GET {{base_url}}/api/v1/tenders/{{tender}}/deliverables
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].deliverable_key" == "offer"
jsonpath "$.items[0].owning_department_id" == "{{dept_eng}}"
jsonpath "$.items[0].section_counts.not_started" == 2
[Captures]
deliverable: jsonpath "$.items[0].id"

GET {{base_url}}/api/v1/tenders/{{tender}}/deliverables?state=approved&stage_id={{stage}}&department_id={{dept_eng}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 0

GET {{base_url}}/api/v1/tenders/{{tender}}/deliverables?cursor=@@
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "INVALID_CURSOR"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/deliverables
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.id" == "{{deliverable}}"
jsonpath "$.state" == "not_started"
jsonpath "$.evidence_grade" == "NOT_COMPUTED"

GET {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "DELIVERABLE_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}/sections?limit=1
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].title" == "Scope"
jsonpath "$.next_cursor" isString
[Captures]
scope: jsonpath "$.items[0].id"
next: jsonpath "$.next_cursor"

GET {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}/sections
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
[Query]
limit: 1
cursor: {{next}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].title" == "Method"
[Captures]
method: jsonpath "$.items[0].id"

GET {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{newUuid}}/sections
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "DELIVERABLE_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.state" == "not_started"
jsonpath "$.outcomes" count == 0
[Captures]
scope_rv: jsonpath "$.record_version"

GET {{base_url}}/api/v1/tenders/{{tender}}/sections/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "SECTION_NOT_FOUND"

# A person of no working department does not see the Tender.
GET {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-departments: {{dept_inactive}}:approver
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# Drafts: the prepare step holder saves, reads and deletes under the record version.
GET {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/draft
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "DRAFT_NOT_FOUND"

PUT {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/draft
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
{"text": "First thoughts.", "record_version": 0}
HTTP 200
[Asserts]
header "Cache-Control" == "no-store"
jsonpath "$.text" == "First thoughts."
jsonpath "$.record_version" == 1
jsonpath "$.section_state" == "not_started"

PUT {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/draft
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
{"text": "Again from zero.", "record_version": 0}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "OPTIMISTIC_LOCK_CONFLICT"

# A reviewer holds no prepare step.
PUT {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/draft
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b102
x-departments: {{dept_eng}}:reviewer
x-auth-time: {{newDate}}
{"text": "Not mine.", "record_version": 1}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "NOT_STEP_HOLDER"

GET {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/draft
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.text" == "First thoughts."

DELETE {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/draft
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

DELETE {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/draft?record_version=7
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "OPTIMISTIC_LOCK_CONFLICT"

DELETE {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/draft?record_version=1
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
HTTP 204

PUT {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/draft
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
{"text": "Scope of works, with liquidated damages.", "record_version": 0}
HTTP 200
[Captures]
draft_rv: jsonpath "$.record_version"

# Submission records the draft as a version; the same key replays it.
POST {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/versions
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
{"source": "draft", "section_record_version": {{scope_rv}}, "draft_record_version": {{draft_rv}}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/versions
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b102
x-departments: {{dept_eng}}:reviewer
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"source": "draft", "section_record_version": {{scope_rv}}, "draft_record_version": {{draft_rv}}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "NOT_STEP_HOLDER"

POST {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/versions
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"source": "generation", "section_record_version": {{scope_rv}}, "generation_id": "assist-unknown"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "GENERATION_VERSION_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/versions
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: submit-{{tender}}
{"source": "draft", "section_record_version": {{scope_rv}}, "draft_record_version": {{draft_rv}}}
HTTP 201
[Asserts]
jsonpath "$.content_version.version_no" == 1
jsonpath "$.content_version.author_subject_id" == "00000000-0000-4000-8000-00000000b101"
jsonpath "$.section_state" == "in_review"
jsonpath "$.tier_reached" == 1
jsonpath "$.deliverable_state" == "in_preparation"
[Captures]
scope_version: jsonpath "$.content_version.id"

POST {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/versions
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: submit-{{tender}}
{"source": "draft", "section_record_version": {{scope_rv}}, "draft_record_version": {{draft_rv}}}
HTTP 201
[Asserts]
jsonpath "$.content_version.id" == "{{scope_version}}"

GET {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/draft
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "DRAFT_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/versions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].id" == "{{scope_version}}"

GET {{base_url}}/api/v1/tenders/{{tender}}/sections/{{newUuid}}/versions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "SECTION_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/versions/{{scope_version}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
header "Cache-Control" == "no-store"
jsonpath "$.content" == "Scope of works, with liquidated damages."

GET {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/versions/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "CONTENT_VERSION_NOT_FOUND"

# The method Section, then the review submission of the Deliverable.
PUT {{base_url}}/api/v1/tenders/{{tender}}/sections/{{method}}/draft
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
{"text": "Method.", "record_version": 0}
HTTP 200

POST {{base_url}}/api/v1/tenders/{{tender}}/sections/{{method}}/versions
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"source": "draft", "section_record_version": 1, "draft_record_version": 1}
HTTP 201

GET {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.state" == "in_preparation"
[Captures]
deliverable_rv: jsonpath "$.record_version"

POST {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}/review-submission
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b102
x-departments: {{dept_eng}}:reviewer
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"record_version": {{deliverable_rv}}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "NOT_STEP_HOLDER"

POST {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}/review-submission
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"record_version": 99}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "OPTIMISTIC_LOCK_CONFLICT"

POST {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}/review-submission
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"record_version": {{deliverable_rv}}}
HTTP 200
[Asserts]
jsonpath "$.state" == "in_review"
jsonpath "$.artifact_id" == null

POST {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{newUuid}}/review-submission
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"record_version": 1}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "DELIVERABLE_NOT_FOUND"

# Comments: a reviewer's comment on a passage, the preparator's reply, a resolution.
POST {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/comments
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b102
x-departments: {{dept_eng}}:reviewer
x-auth-time: {{newDate}}
{"body": "x"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/comments
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b102
x-departments: {{dept_eng}}:reviewer
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"body": "Name the bridge.", "quoted_passage": "Scope", "passage_position": {"start": 0, "end": 5}, "content_version_id": "{{scope_version}}"}
HTTP 201
[Asserts]
jsonpath "$.body" == "Name the bridge."
jsonpath "$.passage_position.end" == 5
jsonpath "$.author_subject_id" == "00000000-0000-4000-8000-00000000b102"
jsonpath "$.system_authored" == false
jsonpath "$.resolved_at" == null
[Captures]
comment: jsonpath "$.id"
comment_rv: jsonpath "$.record_version"

POST {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/comments
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"body": "Done.", "parent_comment_id": "{{comment}}"}
HTTP 201
[Asserts]
jsonpath "$.parent_comment_id" == "{{comment}}"

POST {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/comments
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b102
x-departments: {{dept_eng}}:reviewer
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"body": "x", "parent_comment_id": "{{newUuid}}"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "COMMENT_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/comments
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 2
jsonpath "$.items[*].body" contains "Name the bridge."
jsonpath "$.items[*].body" contains "Done."

GET {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/comments?content_version_id={{scope_version}}&resolved=false
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 2

GET {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/comments?resolved=maybe
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/tenders/{{tender}}/sections/{{newUuid}}/comments
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "SECTION_NOT_FOUND"

PATCH {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/comments/{{comment}}
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-departments: {{dept_inactive}}:approver
x-auth-time: {{newDate}}
{"resolved": true, "record_version": {{comment_rv}}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

PATCH {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/comments/{{comment}}
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b102
x-departments: {{dept_eng}}:reviewer
x-auth-time: {{newDate}}
{"resolved": true, "record_version": {{comment_rv}}}
HTTP 200
[Asserts]
jsonpath "$.resolved_at" isString
jsonpath "$.resolved_by_subject_id" == "00000000-0000-4000-8000-00000000b102"
[Captures]
resolved_rv: jsonpath "$.record_version"

PATCH {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/comments/{{comment}}
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b102
x-departments: {{dept_eng}}:reviewer
x-auth-time: {{newDate}}
{"resolved": true, "record_version": {{resolved_rv}}}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "COMMENT_STATE_CONFLICT"

PATCH {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/comments/{{comment}}
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b102
x-departments: {{dept_eng}}:reviewer
x-auth-time: {{newDate}}
{"resolved": false, "record_version": {{comment_rv}}}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "OPTIMISTIC_LOCK_CONFLICT"

PATCH {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/comments/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b102
x-departments: {{dept_eng}}:reviewer
x-auth-time: {{newDate}}
{"resolved": true, "record_version": 1}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "COMMENT_NOT_FOUND"

# The tier 2 review: the author may not approve their own work.
GET {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.state" == "in_review"
jsonpath "$.current_version.id" == "{{scope_version}}"
[Captures]
scope_rv: jsonpath "$.record_version"

POST {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/reviews
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"tier": 2, "outcome": "approve", "content_version_id": "{{scope_version}}", "section_record_version": {{scope_rv}}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "NOT_STEP_HOLDER"

POST {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/reviews
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b102
x-departments: {{dept_eng}}:reviewer
x-auth-time: {{newDate}}
{"tier": 2, "outcome": "approve", "content_version_id": "{{scope_version}}", "section_record_version": {{scope_rv}}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/reviews
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b102
x-departments: {{dept_eng}}:reviewer
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"tier": 2, "outcome": "approve", "content_version_id": "{{scope_version}}", "section_record_version": {{scope_rv}}}
HTTP 200
[Asserts]
jsonpath "$.step_action" == "completed"
jsonpath "$.deliverable_state" == "approved"
jsonpath "$.outcomes[0].approved" == true
jsonpath "$.outcomes[0].tier" == 2
jsonpath "$.sections[0].state" == "approved"

GET {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.state" == "approved"
jsonpath "$.outcomes" count == 1

# The work list reads the caller's open steps from the engine.
GET {{base_url}}/api/v1/deliverable-work-items?step=prepare
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.source" == "engine"
jsonpath "$.items" isCollection

GET {{base_url}}/api/v1/deliverable-work-items?step=audit
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

# The owner and due date of the whole document. Org & Membership knows the member (test/peers/tenant.sql).
GET {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.state" == "approved"
jsonpath "$.owner_user_id" == null
jsonpath "$.overdue" == false
[Captures]
assign_rv: jsonpath "$.record_version"

PATCH {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
{"owner_user_id": "{{dept_member}}", "record_version": {{assign_rv}}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

PATCH {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"owner_user_id": "{{plain_user}}", "record_version": {{assign_rv}}}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "DELIVERABLE_OWNER_INELIGIBLE"

PATCH {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"record_version": {{assign_rv}}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

PATCH {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"owner_user_id": "{{dept_member}}", "due_at": "2020-01-31T12:00:00Z", "record_version": {{assign_rv}}}
HTTP 200
[Asserts]
jsonpath "$.owner_user_id" == "{{dept_member}}"
jsonpath "$.due_at" == "2020-01-31T12:00:00Z"
# An approved Deliverable is never overdue.
jsonpath "$.overdue" == false

PATCH {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"due_at": null, "record_version": {{assign_rv}}}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "OPTIMISTIC_LOCK_CONFLICT"

GET {{base_url}}/api/v1/tenders/{{tender}}/deliverables?owner_user_id={{dept_member}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
