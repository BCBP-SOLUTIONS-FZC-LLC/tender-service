# Authoring: the participation question of the "hse" Deliverable and the
# native-file Deliverable its yes creates. The stubs give the Finance
# participant b103 the participation step Fin/Ask of every instance. The file
# goes to MinIO through the presigned PUT.
#
# GET  /api/v1/tenders/{tender_id}/participation-questions
# POST /api/v1/tenders/{tender_id}/participation-questions/{question_id}/answer
# POST /api/v1/tenders/{tender_id}/deliverables/{deliverable_id}/file-upload-urls
# PUT  /api/v1/tenders/{tender_id}/deliverables/{deliverable_id}/file
# GET  /api/v1/tenders/{tender_id}/sections/{section_id}/versions/{version_id}

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Authoring participation"}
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
offer: jsonpath "$.items[0].id"

GET {{base_url}}/api/v1/tenders/{{tender}}/participation-questions?state=open&stage_id={{stage}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].title" == "HSE plan"
jsonpath "$.items[0].deliverable_key" == "hse"
jsonpath "$.items[0].department_id" == "{{dept_fin}}"
jsonpath "$.items[0].state" == "open"
[Captures]
question: jsonpath "$.items[0].id"
question_rv: jsonpath "$.items[0].record_version"

GET {{base_url}}/api/v1/tenders/{{tender}}/participation-questions?state=yes
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 0

GET {{base_url}}/api/v1/tenders/{{tender}}/participation-questions?state=maybe
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/participation-questions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# A person who sees no open participation step for the question cannot answer it.
POST {{base_url}}/api/v1/tenders/{{tender}}/participation-questions/{{question}}/answer
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"input_required": true, "record_version": {{question_rv}}}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "STEP_NOT_OPEN"

POST {{base_url}}/api/v1/tenders/{{tender}}/participation-questions/{{question}}/answer
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b103
x-departments: {{dept_fin}}:preparator
x-auth-time: {{newDate}}
{"input_required": true, "record_version": {{question_rv}}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender}}/participation-questions/{{question}}/answer
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b103
x-departments: {{dept_fin}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"input_required": true, "record_version": 99}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "OPTIMISTIC_LOCK_CONFLICT"

POST {{base_url}}/api/v1/tenders/{{tender}}/participation-questions/{{newUuid}}/answer
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b103
x-departments: {{dept_fin}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"input_required": true, "record_version": 1}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "PARTICIPATION_QUESTION_NOT_FOUND"

# The engine shows the participation step completed to the system caller once it
# has taken the completion. The instance and its task carry the Stage id.
POST {{wiremock_url}}/__admin/mappings
{
  "priority": 1,
  "scenarioName": "participation {{stage}}",
  "newScenarioState": "applied",
  "request": { "method": "POST", "urlPath": "/workflow-execution/api/v1/tasks/{{stage}}/complete" },
  "response": { "status": 202 }
}
HTTP 201

POST {{wiremock_url}}/__admin/mappings
{
  "priority": 1,
  "scenarioName": "participation {{stage}}",
  "requiredScenarioState": "applied",
  "request": { "method": "GET", "urlPath": "/workflow-execution/api/v1/internal/tasks/{{stage}}" },
  "response": {
    "status": 200,
    "headers": { "Content-Type": "application/json" },
    "jsonBody": {
      "id": "{{stage}}", "workflow_instance_id": "{{stage}}", "node_key": "Fin/Ask", "status": "COMPLETED", "record_version": 5, "due_at": null,
      "assignments": [ { "user_id": "00000000-0000-4000-8000-00000000b103", "is_active": true, "completed_at": "2026-01-01T00:00:00Z" } ]
    }
  }
}
HTTP 201

POST {{base_url}}/api/v1/tenders/{{tender}}/participation-questions/{{question}}/answer
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b103
x-departments: {{dept_fin}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: answer-{{question}}
{"input_required": true, "record_version": {{question_rv}}}
HTTP 200
[Asserts]
jsonpath "$.state" == "yes"
jsonpath "$.deliverable_id" isString
jsonpath "$.answered_by_user_id" == "00000000-0000-4000-8000-00000000b103"
jsonpath "$.step_completion" == "completed"
[Captures]
hse: jsonpath "$.deliverable_id"
answered_rv: jsonpath "$.record_version"

POST {{base_url}}/api/v1/tenders/{{tender}}/participation-questions/{{question}}/answer
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b103
x-departments: {{dept_fin}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: answer-{{question}}
{"input_required": true, "record_version": {{question_rv}}}
HTTP 200
[Asserts]
jsonpath "$.id" == "{{question}}"

POST {{base_url}}/api/v1/tenders/{{tender}}/participation-questions/{{question}}/answer
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b103
x-departments: {{dept_fin}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"input_required": false, "record_version": {{answered_rv}}}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "PARTICIPATION_ALREADY_ANSWERED"

GET {{base_url}}/api/v1/tenders/{{tender}}/participation-questions?state=yes
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1

# The yes created the native-file Deliverable "hse".
GET {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{hse}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.deliverable_key" == "hse"
jsonpath "$.native_file" == true
jsonpath "$.state" == "not_started"

GET {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{hse}}/sections
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Captures]
hse_section: jsonpath "$.items[0].id"

# A Deliverable whose Sections declare tiers takes no file.
POST {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{offer}}/file-upload-urls
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"file_name": "bond.pdf", "media_type": "application/pdf", "size_bytes": 13, "sha256": "acd2cbd054e82578b6fc14cefb02e67a253f5e6e9f95707bc498d0f7b33b69f3"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "FILE_UPLOAD_NOT_ALLOWED"

# Only the owning department files the native file.
POST {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{hse}}/file-upload-urls
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b101
x-departments: {{dept_eng}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"file_name": "bond.pdf", "media_type": "application/pdf", "size_bytes": 13, "sha256": "acd2cbd054e82578b6fc14cefb02e67a253f5e6e9f95707bc498d0f7b33b69f3"}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{hse}}/file-upload-urls
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b103
x-departments: {{dept_fin}}:preparator
x-auth-time: {{newDate}}
{"file_name": "bond.pdf", "media_type": "application/pdf", "size_bytes": 13, "sha256": "acd2cbd054e82578b6fc14cefb02e67a253f5e6e9f95707bc498d0f7b33b69f3"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{newUuid}}/file-upload-urls
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b103
x-departments: {{dept_fin}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"file_name": "bond.pdf", "media_type": "application/pdf", "size_bytes": 13, "sha256": "acd2cbd054e82578b6fc14cefb02e67a253f5e6e9f95707bc498d0f7b33b69f3"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "DELIVERABLE_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{hse}}/file-upload-urls
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b103
x-departments: {{dept_fin}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: upload-{{hse}}
{"file_name": "bond.pdf", "media_type": "application/pdf", "size_bytes": 13, "sha256": "acd2cbd054e82578b6fc14cefb02e67a253f5e6e9f95707bc498d0f7b33b69f3"}
HTTP 201
[Asserts]
header "Cache-Control" == "no-store"
jsonpath "$.method" == "PUT"
jsonpath "$.url" contains "/staging/tenants/{{tenant}}/"
jsonpath "$.max_bytes" > 0
jsonpath "$.expires_at" isString
[Captures]
upload: jsonpath "$.upload_id"
upload_url: jsonpath "$.url"
checksum: jsonpath "$.headers['X-Amz-Checksum-Sha256']"

POST {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{hse}}/file-upload-urls
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b103
x-departments: {{dept_fin}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: upload-{{hse}}
{"file_name": "bond.pdf", "media_type": "application/pdf", "size_bytes": 13, "sha256": "acd2cbd054e82578b6fc14cefb02e67a253f5e6e9f95707bc498d0f7b33b69f3"}
HTTP 201
[Asserts]
jsonpath "$.upload_id" == "{{upload}}"

# Nothing is in the object store yet.
PUT {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{hse}}/file
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b103
x-departments: {{dept_fin}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"upload_id": "{{upload}}", "sha256": "acd2cbd054e82578b6fc14cefb02e67a253f5e6e9f95707bc498d0f7b33b69f3", "section_record_version": 1}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "UPLOAD_NOT_FOUND"

PUT {{upload_url}}
X-Amz-Checksum-Sha256: {{checksum}}
x-amz-tagging: recorded=false
`%PDF bid bond`
HTTP 200

PUT {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{hse}}/file
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b103
x-departments: {{dept_fin}}:preparator
x-auth-time: {{newDate}}
{"upload_id": "{{upload}}", "sha256": "acd2cbd054e82578b6fc14cefb02e67a253f5e6e9f95707bc498d0f7b33b69f3", "section_record_version": 1}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

PUT {{base_url}}/api/v1/tenders/{{tender}}/deliverables/{{hse}}/file
x-tenant-id: {{tenant}}
x-user-id: 00000000-0000-4000-8000-00000000b103
x-departments: {{dept_fin}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"upload_id": "{{upload}}", "sha256": "acd2cbd054e82578b6fc14cefb02e67a253f5e6e9f95707bc498d0f7b33b69f3", "section_record_version": 1}
HTTP 201
[Asserts]
jsonpath "$.file_name" == "bond.pdf"
jsonpath "$.media_type" == "application/pdf"
jsonpath "$.content_hash" == "acd2cbd054e82578b6fc14cefb02e67a253f5e6e9f95707bc498d0f7b33b69f3"
jsonpath "$.section_state" == "drafting"
jsonpath "$.scan_state" == "pending"
jsonpath "$.version_no" == 1
[Captures]
file_version: jsonpath "$.id"

# The file is read once it is scanned clean and encrypted; until then both routes answer 409 DOCUMENT_SCAN_PENDING.
GET {{base_url}}/api/v1/tenders/{{tender}}/sections/{{hse_section}}/versions/{{file_version}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
[Options]
retry: 60
retry-interval: 1000
HTTP 200
[Asserts]
jsonpath "$.scan_state" == "clean"
jsonpath "$.download_url" == "/api/v1/tenders/{{tender}}/sections/{{hse_section}}/versions/{{file_version}}/content"
jsonpath "$.expires_at" == null
jsonpath "$.content" == null

GET {{base_url}}/api/v1/tenders/{{tender}}/sections/{{hse_section}}/versions/{{file_version}}/content
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
header "Content-Type" == "application/pdf"
header "Content-Disposition" == "attachment; filename=bond.pdf"
body == "%PDF bid bond"

GET {{base_url}}/api/v1/tenders/{{tender}}/sections/{{hse_section}}/versions/{{newUuid}}/content
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "CONTENT_VERSION_NOT_FOUND"
