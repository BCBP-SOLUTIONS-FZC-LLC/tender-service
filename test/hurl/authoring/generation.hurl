# Authoring: the Assistance stream, generation progress and Automation runs.
# The llm-generation stub streams one token and a verdict, starts a run, and
# answers every run as awaiting outline approval at outline version 1.
#
# POST /api/v1/tenders/{tender_id}/sections/{section_id}/generations
# GET  /api/v1/tenders/{tender_id}/generations/{generation_id}
# POST /api/v1/tenders/{tender_id}/deliverables/{deliverable_id}/automation-runs
# GET  /api/v1/tenders/{tender_id}/deliverables/{deliverable_id}/automation-runs
# POST /api/v1/tenders/{tender_id}/deliverables/{deliverable_id}/outline-release
# GET  /api/v1/tenders/{tender_id}/automation-runs/{run_id}
# POST /api/v1/tenders/{tender_id}/automation-runs/{run_id}/cancel

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"title": "Authoring generation"}
HTTP 201
[Captures]
tender: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender}}/acceptance
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{}
HTTP 200

PUT {{base_url}}/api/v1/tenders/{{tender}}/classification
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
{"regime": "public", "structure": "design_build"}
HTTP 200

POST {{base_url}}/api/v1/tenders/{{tender}}/workflows
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"workflow_id": "{{wf_published}}"}
HTTP 201

GET {{base_url}}/api/v1/tenders/{{tender}}/deliverables
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Captures]
deliverable: jsonpath "$.items[0].id"

GET {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}/sections
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Captures]
scope: jsonpath "$.items[0].id"

# The Assistance stream relays the generation's frames unchanged.
POST {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/generations
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
{"user_prompt": "Write the scope."}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/generations
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"user_prompt": "Write the scope."}
HTTP 200
[Asserts]
header "Content-Type" contains "text/event-stream"
header "Cache-Control" == "no-cache"
body contains "event: token"
body contains "event: verdict"
body contains "\"artefact_id\":\"art-1\""

POST {{base_url}}/api/v1/tenders/{{tender}}/sections/{{newUuid}}/generations
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"user_prompt": "Write."}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "SECTION_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{tender}}/sections/{{scope}}/generations
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-departments: {{dept_inactive}}:preparator
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"user_prompt": "Write."}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# Automation runs: the prepare step holder starts one; the same key replays it.
POST {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}/automation-runs
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b102
x-departments: {{dept_eng}}:reviewer
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"auto_release_outline": true}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "NOT_STEP_HOLDER"

POST {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}/automation-runs
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
{"auto_release_outline": true}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}/automation-runs
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
Idempotency-Key: run-{{tender}}
{"auto_release_outline": false, "recipients": [{"kind": "department", "id": "{{dept_eng}}"}]}
HTTP 201
[Asserts]
jsonpath "$.state" == "started"
jsonpath "$.deliverable_id" == "{{deliverable}}"
jsonpath "$.principal_id" == "0198c0a2-0000-7000-8000-0000000000e1"
jsonpath "$.started_by_subject_id" == "00000000-0000-4000-8000-00000000b101"
jsonpath "$.generation_id" isString
[Captures]
run: jsonpath "$.id"
generation: jsonpath "$.generation_id"
run_rv: jsonpath "$.record_version"

POST {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}/automation-runs
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
Idempotency-Key: run-{{tender}}
{"auto_release_outline": false, "recipients": [{"kind": "department", "id": "{{dept_eng}}"}]}
HTTP 201
[Asserts]
jsonpath "$.id" == "{{run}}"

POST {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}/automation-runs
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"auto_release_outline": false}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "AUTOMATION_RUN_LIVE"

GET {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}/automation-runs
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].id" == "{{run}}"

GET {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{newUuid}}/automation-runs
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "DELIVERABLE_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender}}/automation-runs/{{run}}
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.id" == "{{run}}"
jsonpath "$.state" == "started"

GET {{base_url}}/api/v1/tenders/{{tender}}/automation-runs/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "AUTOMATION_RUN_NOT_FOUND"

# The progress of a generation names its run.
GET {{base_url}}/api/v1/tenders/{{tender}}/generations/{{generation}}
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.automation_run_id" == "{{run}}"
jsonpath "$.generation_id" == "{{generation}}"
jsonpath "$.run_status" == "awaiting_outline_approval"
jsonpath "$.outline.version" == 1
jsonpath "$.sections_total" == 2

GET {{base_url}}/api/v1/tenders/{{tender}}/generations/no-such-generation
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "GENERATION_NOT_FOUND"

# The outline release is for a reviewer.
POST {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}/outline-release
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"outline_version": 1}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}/outline-release
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b102
x-departments: {{dept_eng}}:reviewer
x-auth-time: {{auth_time}}
{"outline_version": 1}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}/outline-release
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b102
x-departments: {{dept_eng}}:reviewer
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"outline_version": 1}
HTTP 200
[Asserts]
jsonpath "$.id" == "{{run}}"
jsonpath "$.state" == "outline_released"
jsonpath "$.outline_released_automatically" == false
jsonpath "$.outline_released_by_subject_id" == "00000000-0000-4000-8000-00000000b102"
jsonpath "$.outline_released_at" isString
[Captures]
run_rv: jsonpath "$.record_version"

# A cancellation ends the run.
POST {{base_url}}/api/v1/tenders/{{tender}}/automation-runs/{{run}}/cancel
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"record_version": 99}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "OPTIMISTIC_LOCK_CONFLICT"

POST {{base_url}}/api/v1/tenders/{{tender}}/automation-runs/{{run}}/cancel
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
{"record_version": {{run_rv}}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender}}/automation-runs/{{run}}/cancel
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"record_version": {{run_rv}}}
HTTP 200
[Asserts]
jsonpath "$.state" == "ended"
jsonpath "$.end_reason" == "cancelled"
jsonpath "$.ended_at" isString

POST {{base_url}}/api/v1/tenders/{{tender}}/automation-runs/{{newUuid}}/cancel
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"record_version": 1}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "AUTOMATION_RUN_NOT_FOUND"

# With no live run, an outline release finds none.
POST {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{deliverable}}/outline-release
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b102
x-departments: {{dept_eng}}:reviewer
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"outline_version": 1}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "AUTOMATION_RUN_NOT_FOUND"
