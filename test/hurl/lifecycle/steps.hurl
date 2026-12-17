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
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Bridge works"}
HTTP 201
[Captures]
tender_id: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/acceptance
x-tenant-id: {{steps_tenant}}
x-user-id: {{step_holder}}
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{}
HTTP 200

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/classification
x-tenant-id: {{steps_tenant}}
x-user-id: {{step_holder}}
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
{"regime": "public", "structure": "design_build"}
HTTP 200

POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows
x-tenant-id: {{steps_tenant}}
x-user-id: {{step_holder}}
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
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
x-auth-time: {{newDate}}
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
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "STAGE_NOT_FOUND"

# Completion: only the holder, with an outcome the profile lists, a version and a key.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{stage_id}}/steps/{{step_id}}/completion
x-tenant-id: {{steps_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"outcome": "done", "record_version": 4}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "NOT_STEP_HOLDER"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{stage_id}}/steps/{{step_id}}/completion
x-tenant-id: {{steps_tenant}}
x-user-id: {{step_holder}}
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"outcome": "maybe", "record_version": 4}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{stage_id}}/steps/{{step_id}}/completion
x-tenant-id: {{steps_tenant}}
x-user-id: {{step_holder}}
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"outcome": "done"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{stage_id}}/steps/{{step_id}}/completion
x-tenant-id: {{steps_tenant}}
x-user-id: {{step_holder}}
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
{"outcome": "done", "record_version": 4}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{stage_id}}/steps/not-a-uuid/completion
x-tenant-id: {{steps_tenant}}
x-user-id: {{step_holder}}
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"outcome": "done", "record_version": 4}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "STEP_NOT_FOUND"

# The engine shows the task completed once it has taken the completion, through
# two mappings this file adds to WireMock for its own task and removes after the
# replay. A replay of the key answers the same.
POST {{wiremock_url}}/__admin/mappings
{
  "priority": 1,
  "scenarioName": "complete {{step_id}}",
  "newScenarioState": "applied",
  "request": { "method": "POST", "urlPath": "/workflow-execution/api/v1/tasks/{{step_id}}/complete" },
  "response": { "status": 202 }
}
HTTP 201
[Captures]
complete_mapping: jsonpath "$.id"

POST {{wiremock_url}}/__admin/mappings
{
  "priority": 1,
  "scenarioName": "complete {{step_id}}",
  "requiredScenarioState": "applied",
  "request": { "method": "GET", "urlPath": "/workflow-execution/api/v1/tasks/{{step_id}}" },
  "response": {
    "status": 200,
    "headers": { "Content-Type": "application/json" },
    "jsonBody": {
      "id": "{{step_id}}", "workflow_instance_id": "{{step_id}}", "node_key": "Ops/Check", "status": "COMPLETED", "record_version": 5, "due_at": null,
      "assignments": [ { "user_id": "{{step_holder}}", "is_active": true, "completed_at": "2026-01-01T00:00:00Z" } ]
    }
  }
}
HTTP 201
[Captures]
completed_mapping: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{stage_id}}/steps/{{step_id}}/completion
x-tenant-id: {{steps_tenant}}
x-user-id: {{step_holder}}
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{complete_key}}
{"outcome": "done", "result": {"note": "checked"}, "record_version": 4}
HTTP 200
[Asserts]
jsonpath "$.step.step_id" == "{{step_id}}"
jsonpath "$.completed" == true

POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{stage_id}}/steps/{{step_id}}/completion
x-tenant-id: {{steps_tenant}}
x-user-id: {{step_holder}}
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{complete_key}}
{"outcome": "done", "result": {"note": "checked"}, "record_version": 4}
HTTP 200
[Asserts]
jsonpath "$.step.step_id" == "{{step_id}}"
jsonpath "$.completed" == true

DELETE {{wiremock_url}}/__admin/mappings/{{complete_mapping}}
HTTP 200

DELETE {{wiremock_url}}/__admin/mappings/{{completed_mapping}}
HTTP 200

# Override hands the step, open again without the mappings, to another user.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{stage_id}}/steps/{{step_id}}/assignee-override
x-tenant-id: {{steps_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"record_version": 4}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{stage_id}}/steps/{{step_id}}/assignee-override
x-tenant-id: {{steps_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
{"new_user_id": "{{plain_user}}", "record_version": 4}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{stage_id}}/steps/{{newUuid}}/assignee-override
x-tenant-id: {{steps_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"new_user_id": "{{plain_user}}", "record_version": 4}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "STEP_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{stage_id}}/steps/{{step_id}}/assignee-override
x-tenant-id: {{steps_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"new_user_id": "{{plain_user}}", "reason": "on leave", "record_version": 4}
HTTP 200
[Asserts]
jsonpath "$.step_id" == "{{step_id}}"
jsonpath "$.previous_user_id" == "{{step_holder}}"
jsonpath "$.new_user_id" == "{{plain_user}}"
