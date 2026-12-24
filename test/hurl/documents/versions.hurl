# Document versions: their list and content, role correction, deletion, restore, move to another Tender and immediate purge.
#
# GET    /api/v1/tenders/{tender_id}/documents/{document_id}/versions
# GET    /api/v1/tenders/{tender_id}/documents/{document_id}/versions/{version_id}/content
# PUT    /api/v1/tenders/{tender_id}/documents/{document_id}/versions/{version_id}/role
# DELETE /api/v1/tenders/{tender_id}/documents/{document_id}/versions/{version_id}
# POST   /api/v1/tenders/{tender_id}/documents/{document_id}/versions/{version_id}/restore
# POST   /api/v1/tenders/{tender_id}/documents/{document_id}/versions/{version_id}/move
# POST   /api/v1/documents/{document_id}/versions/{version_id}/purge

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Document versions works"}
HTTP 201
[Captures]
tender_id: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Document move target"}
HTTP 201
[Captures]
target_tender: jsonpath "$.id"

# First issue of the plan.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents/upload-urls
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"files": [{"client_file_id": "plan.pdf", "name": "plan.pdf", "size_bytes": 17, "media_type": "application/pdf", "sha256": "9de1e46408fd7120437ee4466b2f1520894adaaafa9d40415a8e723edb9c7483"}]}
HTTP 200
[Captures]
put_url: jsonpath "$.slots[0].put_url"
upload_id: jsonpath "$.slots[0].upload_id"

PUT {{put_url}}
X-Amz-Checksum-Sha256: neHkZAj9cSBDfuRGay8VIIlK2qr6nUBBWo5yPtucdIM=
x-amz-tagging: recorded=false
`plan, first issue`
HTTP 200

POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"documents": [{"upload_id": "{{upload_id}}", "name": "plan.pdf", "size_bytes": 17, "media_type": "application/pdf", "sha256": "9de1e46408fd7120437ee4466b2f1520894adaaafa9d40415a8e723edb9c7483"}]}
HTTP 201
[Captures]
doc: jsonpath "$.versions[0].document_id"
first: jsonpath "$.versions[0].version_id"
role_version: jsonpath "$.versions[0].role_version"

# Second issue replaces the first in the same Document.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents/upload-urls
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"files": [{"client_file_id": "plan-b.pdf", "name": "plan-b.pdf", "size_bytes": 18, "media_type": "application/pdf", "sha256": "8d341bda6c7246cb3c79bc9ddd50122e79f2a17746bb0551b4a5f278f0966c07"}]}
HTTP 200
[Captures]
put_url: jsonpath "$.slots[0].put_url"
upload_id: jsonpath "$.slots[0].upload_id"

PUT {{put_url}}
X-Amz-Checksum-Sha256: jTQb2mxyRss8ebyd3VASLnnyoXdGuwVRtKXyePCWbAc=
x-amz-tagging: recorded=false
`plan, second issue`
HTTP 200

POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"documents": [{"upload_id": "{{upload_id}}", "name": "plan-b.pdf", "size_bytes": 18, "media_type": "application/pdf", "sha256": "8d341bda6c7246cb3c79bc9ddd50122e79f2a17746bb0551b4a5f278f0966c07", "replaces_document_id": "{{doc}}"}]}
HTTP 201
[Asserts]
jsonpath "$.versions[0].version_no" == 2
jsonpath "$.versions[0].document_id" == "{{doc}}"
[Captures]
second: jsonpath "$.versions[0].version_id"

# The versions of the Document, paged.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{doc}}/versions?limit=1
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.next_cursor" isString
[Captures]
next: jsonpath "$.next_cursor"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{doc}}/versions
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

GET {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{doc}}/versions?cursor=@@
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "INVALID_CURSOR"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/documents/nope/versions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "DOCUMENT_NOT_FOUND"

# The bytes of the first issue as an attachment, once the file is scanned clean
# and encrypted. Until then the route answers 409 DOCUMENT_SCAN_PENDING.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{doc}}/versions/{{first}}/content
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
[Options]
retry: 60
retry-interval: 1000
HTTP 200
[Asserts]
header "Content-Type" == "application/pdf"
header "Content-Disposition" == "attachment; filename=plan.pdf"
body == "plan, first issue"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{doc}}/versions/{{newUuid}}/content
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "DOCUMENT_VERSION_NOT_FOUND"

# A role correction names the role number it read.
PUT {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{doc}}/versions/{{first}}/role
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"document_role": "drawings", "expected_role_version": {{role_version}}}
HTTP 200
[Asserts]
jsonpath "$.document_role" == "drawings"
jsonpath "$.role_source" == "person"
jsonpath "$.role_reindex_pending" == true
[Captures]
role_version_2: jsonpath "$.role_version"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{doc}}/versions/{{first}}/role
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"document_role": "specification", "expected_role_version": {{role_version}}}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "ROLE_VERSION_CONFLICT"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{doc}}/versions/{{first}}/role
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"document_role": "nonsense", "expected_role_version": {{role_version_2}}}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "ROLE_NOT_IN_TAXONOMY"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{doc}}/versions/{{first}}/role
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"document_role": "drawings"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

# Deletion, its replay, and its refusals.
DELETE {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{doc}}/versions/{{first}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: delete-{{first}}
HTTP 200
[Asserts]
jsonpath "$.deleted_at" exists
jsonpath "$.deleted_reason" == "person"
[Captures]
deleted_at: jsonpath "$.deleted_at"

DELETE {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{doc}}/versions/{{first}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: delete-{{first}}
HTTP 200
[Asserts]
jsonpath "$.deleted_at" == "{{deleted_at}}"

DELETE {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{doc}}/versions/{{first}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"reason": ""}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

DELETE {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{doc}}/versions/{{first}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/documents?view=deleted
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].version_id" == "{{first}}"

DELETE {{base_url}}/api/v1/tenders/{{newUuid}}/documents/{{doc}}/versions/{{first}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# Restore brings the version back.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{doc}}/versions/{{first}}/restore
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
HTTP 200
[Asserts]
jsonpath "$.deleted_at" == null

POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{doc}}/versions/{{first}}/restore
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{newUuid}}/documents/{{doc}}/versions/{{first}}/restore
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# A move deletes the source as moved and files a new Document on the target.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{doc}}/versions/{{second}}/move
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"reason": "no target"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{doc}}/versions/{{second}}/move
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"target_tender_id": "{{tender_id}}"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "MOVE_TARGET_INVALID"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{doc}}/versions/{{second}}/move
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: move-{{second}}
{"target_tender_id": "{{target_tender}}", "reason": "filed on the wrong Tender"}
HTTP 200
[Asserts]
jsonpath "$.source.deleted_reason" == "moved"
jsonpath "$.target.document_id" != "{{doc}}"
jsonpath "$.target.name" == "plan-b.pdf"
[Captures]
moved_doc: jsonpath "$.target.document_id"
moved_version: jsonpath "$.target.version_id"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{doc}}/versions/{{second}}/move
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: move-{{second}}
{"target_tender_id": "{{target_tender}}", "reason": "filed on the wrong Tender"}
HTTP 200
[Asserts]
jsonpath "$.target.version_id" == "{{moved_version}}"

# An immediate purge is the Tenant Admin's, and only for a version no Tender
# holds; a version a Tender holds is refused. A purgeable version arrives by
# mail intake only (phase 3), so the main path is not reachable here.
POST {{base_url}}/api/v1/documents/{{moved_doc}}/versions/{{moved_version}}/purge
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/documents/{{moved_doc}}/versions/{{moved_version}}/purge
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "PURGE_NOT_ALLOWED"

POST {{base_url}}/api/v1/documents/{{moved_doc}}/versions/{{moved_version}}/purge
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tenant_admin
x-auth-time: {{newDate}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/documents/{{moved_doc}}/versions/{{moved_version}}/purge
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"reason": ""}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/documents/{{newUuid}}/versions/{{newUuid}}/purge
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "DOCUMENT_VERSION_NOT_FOUND"
