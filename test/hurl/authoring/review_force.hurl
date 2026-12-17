# Authoring: gaps, Tender Admin force-back, reopen, abandon and profile moves,
# and a reviewer's return. The authoring admin b100 and reviewer b102 read the
# instance with Eng/Prep live, so a force-back or return lands on the prepare
# step (test/stubs/workflow-execution/authoring-steps.json).
#
# GET  /api/v1/tenders/{tender_id}/gaps
# POST /api/v1/tenders/{tender_id}/gaps/{gap_id}/resolution
# POST /api/v1/tenders/{tender_id}/deliverables/{deliverable_id}/force-back
# POST /api/v1/tenders/{tender_id}/deliverables/{deliverable_id}/reopen
# POST /api/v1/tenders/{tender_id}/deliverables/{deliverable_id}/abandon
# PUT  /api/v1/tenders/{tender_id}/deliverables/{deliverable_id}/profile-version
# POST /api/v1/tenders/{tender_id}/sections/{section_id}/reviews

# Tender A: both Sections submitted, the Deliverable in review. "Scope." names
# no liquidated damages, so the submission raises a required-fact gap.
POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Authoring force"}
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

GET {{base_url}}/api/v1/tenders/{{tender}}/deliverables
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Captures]
deliverable: jsonpath "$.items[0].id"

GET {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}/sections
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Captures]
scope: jsonpath "$.items[0].id"
method: jsonpath "$.items[1].id"

PUT {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/draft
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
{"text": "Scope.", "record_version": 0}
HTTP 200

POST {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/versions
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"source": "draft", "section_record_version": 1, "draft_record_version": 1}
HTTP 201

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
[Captures]
rv: jsonpath "$.record_version"

POST {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}/review-submission
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"record_version": {{rv}}}
HTTP 200
[Asserts]
jsonpath "$.state" == "in_review"
[Captures]
rv: jsonpath "$.record_version"

# Gaps.
GET {{base_url}}/api/v1/tenders/{{tender}}/gaps?open_only=true&state=open&source=required_fact&section_id={{scope}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].subject_key" == "liquidated_damages"
jsonpath "$.items[0].state" == "open"
jsonpath "$.items[0].description" == "The Section does not state the fact liquidated_damages."
[Captures]
gap: jsonpath "$.items[0].id"
gap_rv: jsonpath "$.items[0].record_version"

GET {{base_url}}/api/v1/tenders/{{tender}}/gaps?source=required_document
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 0

GET {{base_url}}/api/v1/tenders/{{tender}}/gaps?state=ajar
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/gaps
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{tender}}/gaps/{{gap}}/resolution
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"action": "accepted", "assumption": "The damages clause follows the client's standard form.", "record_version": {{gap_rv}}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/tenders/{{tender}}/gaps/{{gap}}/resolution
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b102
x-departments: {{dept_eng}}:reviewer
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"action": "accepted", "record_version": {{gap_rv}}}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "GAP_ASSUMPTION_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender}}/gaps/{{gap}}/resolution
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"action": "reopen", "record_version": {{gap_rv}}}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "GAP_STATE_CONFLICT"

# The Idempotency-Key is optional (LLD §5.2.3.5.2): a resolution without one
# reaches the domain rules.
POST {{base_url}}/api/v1/tenders/{{tender}}/gaps/{{gap}}/resolution
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b102
x-departments: {{dept_eng}}:reviewer
x-auth-time: {{newDate}}
{"action": "accepted", "record_version": {{gap_rv}}}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "GAP_ASSUMPTION_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender}}/gaps/{{newUuid}}/resolution
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b102
x-departments: {{dept_eng}}:reviewer
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"action": "not_in_scope", "record_version": 1}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "GAP_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{tender}}/gaps/{{gap}}/resolution
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b102
x-departments: {{dept_eng}}:reviewer
x-auth-time: {{newDate}}
Idempotency-Key: gap-{{gap}}
{"action": "accepted", "assumption": "The damages clause follows the client's standard form.", "record_version": {{gap_rv}}}
HTTP 200
[Asserts]
jsonpath "$.state" == "closed"
jsonpath "$.resolution" == "accepted"
jsonpath "$.closed_by_subject_id" == "00000000-0000-4000-8000-00000000b102"
jsonpath "$.closed_at" isString
[Captures]
closed_rv: jsonpath "$.record_version"

POST {{base_url}}/api/v1/tenders/{{tender}}/gaps/{{gap}}/resolution
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b102
x-departments: {{dept_eng}}:reviewer
x-auth-time: {{newDate}}
Idempotency-Key: gap-{{gap}}
{"action": "accepted", "assumption": "The damages clause follows the client's standard form.", "record_version": {{gap_rv}}}
HTTP 200
[Asserts]
jsonpath "$.record_version" == {{closed_rv}}

# Reopen takes an approved Deliverable only; force-back is for a Tender Admin.
POST {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}/reopen
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b100
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"reason": "Reopen.", "record_version": {{rv}}}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "DELIVERABLE_STATE_CONFLICT"

POST {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}/force-back
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"reason": "Wrong.", "record_version": {{rv}}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

# The review step is live until the engine takes the force-back; after it the
# instance shows the prepare step.
POST {{wiremock_url}}/__admin/mappings
{
  "priority": 1,
  "scenarioName": "force-back {{stage}}",
  "requiredScenarioState": "Started",
  "request": {
    "method": "GET",
    "urlPath": "/workflow-execution/api/v1/instances/{{stage}}",
    "headers": { "x-user-id": { "equalTo": "00000000-0000-4000-8000-00000000b100" } }
  },
  "response": {
    "status": 200,
    "headers": { "Content-Type": "application/json" },
    "jsonBody": {
      "id": "{{stage}}", "status": "RUNNING", "record_version": 1,
      "tasks": [ { "id": "{{stage}}", "workflow_instance_id": "{{stage}}", "node_key": "Eng/Review", "status": "READY", "record_version": 1 } ]
    }
  }
}
HTTP 201

POST {{wiremock_url}}/__admin/mappings
{
  "priority": 1,
  "scenarioName": "force-back {{stage}}",
  "newScenarioState": "applied",
  "request": { "method": "POST", "urlPath": "/workflow-execution/api/v1/instances/{{stage}}/force-back" },
  "response": { "status": 202 }
}
HTTP 201

POST {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}/force-back
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b100
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"reason": "Scope was wrong.", "record_version": {{rv}}}
HTTP 200
[Asserts]
jsonpath "$.state" == "in_preparation"
jsonpath "$.section_moves" count == 2
jsonpath "$.section_moves[*].to_state" contains "drafting"
[Captures]
rv: jsonpath "$.record_version"

POST {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}/force-back
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b100
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"reason": "Again.", "record_version": {{rv}}}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "DELIVERABLE_STATE_CONFLICT"

# Profile moves: the profile service knows v7 only.
PUT {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}/profile-version
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"profile_version": "v7", "reason": "Same.", "record_version": {{rv}}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

PUT {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}/profile-version
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"profile_version": "v7", "reason": "Same version.", "record_version": {{rv}}}
HTTP 200
[Asserts]
jsonpath "$.deliverable.profile_version" == "v7"

PUT {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}/profile-version
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"profile_version": "v9", "reason": "Newer.", "record_version": {{rv}}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "PROFILE_VERSION_NOT_FOUND"

PUT {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}/profile-version
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"profile_version": "v6", "reason": "Older.", "record_version": {{rv}}}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "PROFILE_VERSION_NOT_NEWER"

# Abandon: the instance holds no live node of the Deliverable for this admin, so nothing is forced forward.
POST {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}/abandon
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"reason": "Not needed.", "record_version": {{rv}}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}/abandon
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"reason": "Not needed.", "record_version": {{rv}}}
HTTP 200
[Asserts]
jsonpath "$.state" == "abandoned"
jsonpath "$.artifact_voided" == false
[Captures]
rv: jsonpath "$.record_version"

GET {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.state" == "abandoned"

POST {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}/abandon
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"reason": "Again.", "record_version": {{rv}}}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "DELIVERABLE_ABANDONED"

# Tender B: a return sends the scope back, the resubmitted scope is approved,
# and the approved Deliverable is reopened.
POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Authoring return"}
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
[Captures]
stage_b: jsonpath "$.stage.id"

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
{"text": "Scope with liquidated damages.", "record_version": 0}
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
scope_rv: jsonpath "$.record_version"

# A second Section named in a return must be in review too.
POST {{base_url}}/api/v1/tenders/{{tender_b}}/sections/{{scope_b}}/reviews
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b102
x-departments: {{dept_eng}}:reviewer
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"tier": 2, "outcome": "return", "content_version_id": "{{version_b}}", "section_record_version": {{scope_rv}}, "comments": [{"body": "Add the programme."}], "additional_returns": [{"section_id": "{{method_b}}", "content_version_id": "{{newUuid}}", "comments": [{"body": "Method too."}]}]}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "SECTION_STATE_CONFLICT"

POST {{base_url}}/api/v1/tenders/{{tender_b}}/sections/{{scope_b}}/reviews
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b102
x-departments: {{dept_eng}}:reviewer
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"tier": 2, "outcome": "return", "content_version_id": "{{version_b}}", "section_record_version": {{scope_rv}}, "comments": [{"body": "Add the programme.", "quoted_passage": "Scope"}]}
HTTP 200
[Asserts]
jsonpath "$.step_action" == "deferred"
jsonpath "$.deliverable_state" == "in_preparation"
jsonpath "$.sections[0].state" == "drafting"
jsonpath "$.outcomes[0].approved" == false
jsonpath "$.outcomes[0].return_target_node_key" == "Eng/Prep"

GET {{base_url}}/api/v1/tenders/{{tender_b}}/sections/{{scope_b}}/comments
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items[*].body" contains "Add the programme."

GET {{base_url}}/api/v1/tenders/{{tender_b}}/sections/{{scope_b}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Captures]
scope_rv: jsonpath "$.record_version"

PUT {{base_url}}/api/v1/tenders/{{tender_b}}/sections/{{scope_b}}/draft
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
{"text": "Scope with liquidated damages and the programme.", "record_version": 0}
HTTP 200
[Captures]
draft_rv: jsonpath "$.record_version"

POST {{base_url}}/api/v1/tenders/{{tender_b}}/sections/{{scope_b}}/versions
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"source": "draft", "section_record_version": {{scope_rv}}, "draft_record_version": {{draft_rv}}}
HTTP 201
[Captures]
version_b: jsonpath "$.content_version.id"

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
[Asserts]
jsonpath "$.state" == "in_review"

GET {{base_url}}/api/v1/tenders/{{tender_b}}/sections/{{scope_b}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Captures]
scope_rv: jsonpath "$.record_version"

POST {{base_url}}/api/v1/tenders/{{tender_b}}/sections/{{scope_b}}/reviews
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b102
x-departments: {{dept_eng}}:reviewer
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"tier": 2, "outcome": "approve", "content_version_id": "{{version_b}}", "section_record_version": {{scope_rv}}}
HTTP 200
[Asserts]
jsonpath "$.deliverable_state" == "approved"

GET {{base_url}}/api/v1/tenders/{{tender_b}}/deliverables/{{deliverable_b}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Captures]
rv_b: jsonpath "$.record_version"

POST {{base_url}}/api/v1/tenders/{{tender_b}}/deliverables/{{deliverable_b}}/reopen
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"reason": "Client changed the scope.", "record_version": {{rv_b}}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

# The approved Deliverable's steps are behind the workflow until the engine takes
# the reopen; after it the instance shows the prepare step.
POST {{wiremock_url}}/__admin/mappings
{
  "priority": 1,
  "scenarioName": "reopen {{stage_b}}",
  "requiredScenarioState": "Started",
  "request": {
    "method": "GET",
    "urlPath": "/workflow-execution/api/v1/instances/{{stage_b}}",
    "headers": { "x-user-id": { "equalTo": "00000000-0000-4000-8000-00000000b100" } }
  },
  "response": {
    "status": 200,
    "headers": { "Content-Type": "application/json" },
    "jsonBody": {
      "id": "{{stage_b}}", "status": "RUNNING", "record_version": 1,
      "tasks": [ { "id": "{{stage_b}}", "workflow_instance_id": "{{stage_b}}", "node_key": "Ops/Check", "status": "READY", "record_version": 1 } ]
    }
  }
}
HTTP 201

POST {{wiremock_url}}/__admin/mappings
{
  "priority": 1,
  "scenarioName": "reopen {{stage_b}}",
  "newScenarioState": "applied",
  "request": { "method": "POST", "urlPath": "/workflow-execution/api/v1/instances/{{stage_b}}/force-back" },
  "response": { "status": 202 }
}
HTTP 201

POST {{base_url}}/api/v1/tenders/{{tender_b}}/deliverables/{{deliverable_b}}/reopen
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b100
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"reason": "Client changed the scope.", "record_version": {{rv_b}}}
HTTP 200
[Asserts]
jsonpath "$.state" == "in_preparation"
jsonpath "$.section_moves[*].to_state" contains "drafting"
