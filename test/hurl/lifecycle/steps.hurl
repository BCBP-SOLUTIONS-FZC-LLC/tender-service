# Steps of a Stage: list, completion and assignee override. The steps tenant
# binds the workflow whose instances hold one open step, Ops/Check, held by
# the step holder; its task id is the instance id (test/stubs/workflow-execution).
# GET /api/v1/tenders/{tender_id}/workflows/{stage_id}/steps
# POST /api/v1/tenders/{tender_id}/workflows/{stage_id}/steps/{step_id}/completion
# POST /api/v1/tenders/{tender_id}/workflows/{stage_id}/steps/{step_id}/assignee-override

GET {{base_url}}/healthz
HTTP 200
[Captures]
complete_key: header "X-Request-Id"

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{steps_tenant}}
x-user-id: {{step_holder}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"title": "Bridge works"}
HTTP 201
[Captures]
tender_id: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/acceptance
x-tenant-id: {{steps_tenant}}
x-user-id: {{step_holder}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{}
HTTP 200

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/classification
x-tenant-id: {{steps_tenant}}
x-user-id: {{step_holder}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
{"regime": "public", "structure": "design_build"}
HTTP 200

POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows
x-tenant-id: {{steps_tenant}}
x-user-id: {{step_holder}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"workflow_id": "{{wf_steps}}"}
HTTP 201
[Captures]
stage_id: jsonpath "$.stage.id"
step_id: jsonpath "$.stage.workflow_instance_id"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{stage_id}}/steps
x-tenant-id: {{steps_tenant}}
x-user-id: {{step_holder}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].step_id" == "{{step_id}}"
jsonpath "$.items[0].node_key" == "Ops/Check"
jsonpath "$.items[0].assignee_user_ids[0]" == "{{step_holder}}"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{newUuid}}/steps
x-tenant-id: {{steps_tenant}}
x-user-id: {{step_holder}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "STAGE_NOT_FOUND"

# Completion: only the holder, with an outcome the profile lists, a version and a key.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{stage_id}}/steps/{{step_id}}/completion
x-tenant-id: {{steps_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"outcome": "done", "record_version": 4}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "NOT_STEP_HOLDER"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{stage_id}}/steps/{{step_id}}/completion
x-tenant-id: {{steps_tenant}}
x-user-id: {{step_holder}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"outcome": "maybe", "record_version": 4}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{stage_id}}/steps/{{step_id}}/completion
x-tenant-id: {{steps_tenant}}
x-user-id: {{step_holder}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"outcome": "done"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{stage_id}}/steps/{{step_id}}/completion
x-tenant-id: {{steps_tenant}}
x-user-id: {{step_holder}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
{"outcome": "done", "record_version": 4}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{stage_id}}/steps/not-a-uuid/completion
x-tenant-id: {{steps_tenant}}
x-user-id: {{step_holder}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"outcome": "done", "record_version": 4}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "STEP_NOT_FOUND"

# The engine still shows the task open after the stubbed completion, so the
# answer says completed is false; a replay of the key answers the same.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{stage_id}}/steps/{{step_id}}/completion
x-tenant-id: {{steps_tenant}}
x-user-id: {{step_holder}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{complete_key}}
{"outcome": "done", "result": {"note": "checked"}, "record_version": 4}
HTTP 200
[Asserts]
jsonpath "$.step.step_id" == "{{step_id}}"
jsonpath "$.completed" == false

POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{stage_id}}/steps/{{step_id}}/completion
x-tenant-id: {{steps_tenant}}
x-user-id: {{step_holder}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{complete_key}}
{"outcome": "done", "result": {"note": "checked"}, "record_version": 4}
HTTP 200
[Asserts]
jsonpath "$.step.step_id" == "{{step_id}}"

# Override hands the step to another user.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{stage_id}}/steps/{{step_id}}/assignee-override
x-tenant-id: {{steps_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"record_version": 4}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{stage_id}}/steps/{{step_id}}/assignee-override
x-tenant-id: {{steps_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
{"new_user_id": "{{plain_user}}", "record_version": 4}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{stage_id}}/steps/{{newUuid}}/assignee-override
x-tenant-id: {{steps_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"new_user_id": "{{plain_user}}", "record_version": 4}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "STEP_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{stage_id}}/steps/{{step_id}}/assignee-override
x-tenant-id: {{steps_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"new_user_id": "{{plain_user}}", "reason": "on leave", "record_version": 4}
HTTP 200
[Asserts]
jsonpath "$.step_id" == "{{step_id}}"
jsonpath "$.previous_user_id" == "{{step_holder}}"
jsonpath "$.new_user_id" == "{{plain_user}}"
