# Stages: workflow assignment, reads and cancel.
# POST /api/v1/tenders/{tender_id}/workflows
# GET /api/v1/tenders/{tender_id}/workflows
# GET /api/v1/tenders/{tender_id}/workflows/{stage_id}
# POST /api/v1/tenders/{tender_id}/workflows/{stage_id}/cancel

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"title": "Bridge works"}
HTTP 201
[Captures]
tender_id: jsonpath "$.id"

# A Tender with no Regime starts no Stage.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"workflow_id": "{{wf_published}}"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "CLASSIFICATION_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/acceptance
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{}
HTTP 200

POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"workflow_id": "{{wf_published}}"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "CLASSIFICATION_REQUIRED"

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
{}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
{"workflow_id": "{{wf_published}}"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"workflow_id": "{{wf_published}}"}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

# A workflow the tenant has not bound starts nothing.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"workflow_id": "{{wf_draft}}"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "WORKFLOW_NOT_BOUND"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"workflow_id": "{{wf_published}}"}
HTTP 201
[Captures]
stage_id: jsonpath "$.stage.id"
[Asserts]
jsonpath "$.engine_start" == "accepted"
jsonpath "$.stage.stage_type" == "bid_preparation"
jsonpath "$.stage.workflow_id" == "{{wf_published}}"
jsonpath "$.stage.workflow_instance_id" != null
jsonpath "$.stage.started_by_subject_id" == "{{admin_user}}"
jsonpath "$.stage.state" == "in_progress"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"workflow_id": "{{wf_published}}"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "STAGE_ALREADY_LIVE"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/workflows
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].id" == "{{stage_id}}"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/workflows?live=true&limit=1
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1

GET {{base_url}}/api/v1/tenders/{{tender_id}}/workflows?live=maybe
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/workflows?cursor=@@
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "INVALID_CURSOR"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/workflows
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{stage_id}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.id" == "{{stage_id}}"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "STAGE_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/not-a-uuid
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "STAGE_NOT_FOUND"

# Cancel: validation, key, unknown Stage, then once.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{stage_id}}/cancel
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{stage_id}}/cancel
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
{"reason": "wrong workflow"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{newUuid}}/cancel
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"reason": "gone"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "STAGE_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{stage_id}}/cancel
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"reason": "wrong workflow"}
HTTP 200
[Asserts]
jsonpath "$.state" == "cancelled"
jsonpath "$.ended_at" != null

POST {{base_url}}/api/v1/tenders/{{tender_id}}/workflows/{{stage_id}}/cancel
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"reason": "again"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "STAGE_ENDED"
