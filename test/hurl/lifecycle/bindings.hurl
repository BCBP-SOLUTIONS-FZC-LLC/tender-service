# Stage bindings, in the run's other tenant so the main tenant's binding
# stays for every other file.
# GET /api/v1/stage-bindings
# PUT /api/v1/stage-bindings/{workflow_id}
# DELETE /api/v1/stage-bindings/{workflow_id}

GET {{base_url}}/api/v1/stage-bindings
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 0

GET {{base_url}}/api/v1/stage-bindings
x-tenant-id: {{other_tenant}}
x-user-id: {{plain_user}}
x-auth-time: {{auth_time}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

PUT {{base_url}}/api/v1/stage-bindings/{{wf_published}}
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
{"stage_type": "bid_preparation"}
HTTP 200
[Asserts]
jsonpath "$.workflow_id" == "{{wf_published}}"
jsonpath "$.stage_type" == "bid_preparation"
jsonpath "$.per_package" == false

GET {{base_url}}/api/v1/stage-bindings
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].workflow_id" == "{{wf_published}}"

# A tenant binds one workflow per Stage type.
PUT {{base_url}}/api/v1/stage-bindings/{{wf_steps}}
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
{"stage_type": "bid_preparation"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "STAGE_BINDING_EXISTS"

PUT {{base_url}}/api/v1/stage-bindings/{{wf_published}}
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
{"per_package": true}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

PUT {{base_url}}/api/v1/stage-bindings/{{wf_published}}
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
{"stage_type": "nonsense"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

PUT {{base_url}}/api/v1/stage-bindings/{{wf_published}}
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
{"stage_type": "bid_preparation", "per_package": true}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "WORKFLOW_BINDING_INVALID"

PUT {{base_url}}/api/v1/stage-bindings/{{wf_draft}}
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
{"stage_type": "bid_preparation"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "WORKFLOW_NOT_PUBLISHED"

PUT {{base_url}}/api/v1/stage-bindings/{{newUuid}}
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
{"stage_type": "bid_preparation"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "WORKFLOW_NOT_FOUND"

PUT {{base_url}}/api/v1/stage-bindings/not-a-uuid
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
{"stage_type": "bid_preparation"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "WORKFLOW_NOT_FOUND"

PUT {{base_url}}/api/v1/stage-bindings/{{wf_published}}
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Content-Type: text/plain
`x`
HTTP 415
[Asserts]
jsonpath "$.errorCode" == "UNSUPPORTED_MEDIA_TYPE"

# A tender admin who is no tenant admin binds nothing.
PUT {{base_url}}/api/v1/stage-bindings/{{wf_published}}
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
{"stage_type": "bid_preparation"}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

DELETE {{base_url}}/api/v1/stage-bindings/{{wf_published}}
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{auth_time}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

DELETE {{base_url}}/api/v1/stage-bindings/{{wf_published}}
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 204

GET {{base_url}}/api/v1/stage-bindings
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 0

# Removing a binding that is gone, or a malformed id, is a success.
DELETE {{base_url}}/api/v1/stage-bindings/{{wf_published}}
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 204

DELETE {{base_url}}/api/v1/stage-bindings/not-a-uuid
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 204
