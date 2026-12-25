# Upload slots, the recording of uploaded files and the document list.
#
# POST /api/v1/tenders/{tender_id}/documents/upload-urls
# POST /api/v1/tenders/{tender_id}/documents/archive-upload-urls
# POST /api/v1/tenders/{tender_id}/documents
# GET  /api/v1/tenders/{tender_id}/documents

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Documents upload works"}
HTTP 201
[Captures]
tender_id: jsonpath "$.id"

# Two slots, one per file, each a presigned PUT with its required headers.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents/upload-urls
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"files": [
  {"client_file_id": "boq.pdf", "name": "boq.pdf", "size_bytes": 18, "media_type": "application/pdf", "sha256": "1e362d2d248c17c4de8767a56b7cb66de95d58605281c565ef29f8c5328b6bde"},
  {"client_file_id": "site.pdf", "name": "site.pdf", "size_bytes": 13, "media_type": "application/pdf", "sha256": "ec7b34e99a0e880cc71122b94ff1306575fcf4113dca188311313d46f1a09e3d"}
]}
HTTP 200
[Asserts]
jsonpath "$.slots" count == 2
jsonpath "$.slots[0].client_file_id" == "boq.pdf"
jsonpath "$.slots[0].duplicate_of_version_id" == null
jsonpath "$.slots[0].required_headers" exists
jsonpath "$.slots[0].expires_at" isIsoDate
[Captures]
boq_url: jsonpath "$.slots[0].put_url"
boq_upload: jsonpath "$.slots[0].upload_id"
site_url: jsonpath "$.slots[1].put_url"
site_upload: jsonpath "$.slots[1].upload_id"

PUT {{boq_url}}
X-Amz-Checksum-Sha256: HjYtLSSMF8Teh2ela3y2beldWGBSgcVl7yn4xTKLa94=
x-amz-tagging: recorded=false
`bill of quantities`
HTTP 200

PUT {{site_url}}
X-Amz-Checksum-Sha256: 7Hs06ZoOiAzHESK5T/EwZXX89BE9yhiDETE9RvGgnj0=
x-amz-tagging: recorded=false
`drawing sheet`
HTTP 200

# A file over the size limit gets no slot.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents/upload-urls
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"files": [{"client_file_id": "huge.pdf", "name": "huge.pdf", "size_bytes": 1099511627776, "media_type": "application/pdf", "sha256": "1e362d2d248c17c4de8767a56b7cb66de95d58605281c565ef29f8c5328b6bde"}]}
HTTP 413
[Asserts]
jsonpath "$.errorCode" == "UPLOAD_TOO_LARGE"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents/upload-urls
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"files": []}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

# The recording is a command: it needs a key.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"documents": [{"upload_id": "{{boq_upload}}", "name": "boq.pdf", "size_bytes": 18, "media_type": "application/pdf", "sha256": "1e362d2d248c17c4de8767a56b7cb66de95d58605281c565ef29f8c5328b6bde"}]}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: record-{{tender_id}}
{"documents": [
  {"upload_id": "{{boq_upload}}", "name": "boq.pdf", "size_bytes": 18, "media_type": "application/pdf", "sha256": "1e362d2d248c17c4de8767a56b7cb66de95d58605281c565ef29f8c5328b6bde"},
  {"upload_id": "{{site_upload}}", "name": "site.pdf", "size_bytes": 13, "media_type": "application/pdf", "sha256": "ec7b34e99a0e880cc71122b94ff1306575fcf4113dca188311313d46f1a09e3d", "document_role": "drawings"}
]}
HTTP 201
[Asserts]
jsonpath "$.versions" count == 2
jsonpath "$.versions[1].document_role" == "drawings"
jsonpath "$.versions[1].role_source" == "person"
jsonpath "$.versions[1].version_no" == 1
jsonpath "$.versions[1].ingest_state" == "received"
jsonpath "$.archive_expansion" not exists
[Captures]
site_version: jsonpath "$.versions[1].version_id"

# The same key answers the stored versions.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: record-{{tender_id}}
{"documents": [
  {"upload_id": "{{boq_upload}}", "name": "boq.pdf", "size_bytes": 18, "media_type": "application/pdf", "sha256": "1e362d2d248c17c4de8767a56b7cb66de95d58605281c565ef29f8c5328b6bde"},
  {"upload_id": "{{site_upload}}", "name": "site.pdf", "size_bytes": 13, "media_type": "application/pdf", "sha256": "ec7b34e99a0e880cc71122b94ff1306575fcf4113dca188311313d46f1a09e3d", "document_role": "drawings"}
]}
HTTP 201
[Asserts]
jsonpath "$.versions[1].version_id" == "{{site_version}}"

# A recording whose bytes never arrived is refused.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"documents": [{"upload_id": "{{newUuid}}", "name": "lost.pdf", "size_bytes": 18, "media_type": "application/pdf", "sha256": "1e362d2d248c17c4de8767a56b7cb66de95d58605281c565ef29f8c5328b6bde"}]}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "UPLOAD_OBJECT_MISSING"

# An archive names its own slot; its recording leaves the expansion pending.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents/archive-upload-urls
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"client_file_id": "bundle.zip", "name": "bundle.zip", "size_bytes": 9, "media_type": "application/zip", "sha256": "5b7a2754b389130e138d57ba83f1eae7f05a41c66becacfa2dd2060143ae66db"}
HTTP 200
[Asserts]
jsonpath "$.slots" count == 1
[Captures]
zip_url: jsonpath "$.slots[0].put_url"
zip_upload: jsonpath "$.slots[0].upload_id"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents/archive-upload-urls
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"client_file_id": "huge.zip", "name": "huge.zip", "size_bytes": 1099511627776, "media_type": "application/zip", "sha256": "5b7a2754b389130e138d57ba83f1eae7f05a41c66becacfa2dd2060143ae66db"}
HTTP 413
[Asserts]
jsonpath "$.errorCode" == "ARCHIVE_TOO_LARGE"

PUT {{zip_url}}
X-Amz-Checksum-Sha256: W3onVLOJEw4TjVe6g/Hq5/BaQcZr7Kz6LdIGAUOuZts=
x-amz-tagging: recorded=false
`zip bytes`
HTTP 200

POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"documents": [{"upload_id": "{{zip_upload}}", "kind": "archive", "name": "bundle.zip", "size_bytes": 9, "media_type": "application/zip", "sha256": "5b7a2754b389130e138d57ba83f1eae7f05a41c66becacfa2dd2060143ae66db"}]}
HTTP 201
[Asserts]
jsonpath "$.archive_expansion" == "pending"

# The current view, paged by a cursor, filtered by name, role and view.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/documents
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count >= 2

GET {{base_url}}/api/v1/tenders/{{tender_id}}/documents?limit=1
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

GET {{base_url}}/api/v1/tenders/{{tender_id}}/documents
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

GET {{base_url}}/api/v1/tenders/{{tender_id}}/documents?name=SITE
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].name" == "site.pdf"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/documents?document_role=drawings
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1

GET {{base_url}}/api/v1/tenders/{{tender_id}}/documents?view=quarantined
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 0

GET {{base_url}}/api/v1/tenders/{{tender_id}}/documents?view=archive
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/documents?limit=0
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/documents?cursor=@@
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "INVALID_CURSOR"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/documents
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# A person with no standing on the Tender sees no Tender.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/documents
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"
