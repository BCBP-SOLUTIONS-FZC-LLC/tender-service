# Tenant-level documents: upload slots, the recording of uploaded files and the
# mesh-only read the Company Records Service makes of one version.
# Release phase 2: run.sh globs this folder, as DeployedPhase is 2.
#
# POST /api/v1/tenant-documents/upload-urls
# POST /api/v1/tenant-documents
# GET  /api/v1/internal/tenants/{tenant_id}/document-versions/{version_id}
#
# The Company Records caller identity is not a run.sh variable, so its header is written out.
#
# Callers: the Tenant Admin; a department approver; a plain member. The bytes
# are made for this file, so no other file of the run holds a live version with
# the same hash in the tenant.

# Two slots, one per purpose, each a presigned PUT.
POST {{base_url}}/api/v1/tenant-documents/upload-urls
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"files": [
  {"client_file_id": "answer.pdf", "name": "answer.pdf", "size_bytes": 21, "media_type": "application/pdf", "sha256": "2e340e31c841f03dd92a672783f7398ea645d929b0d41e2ca8a4b174002c7ab5"},
  {"client_file_id": "prequal.pdf", "name": "prequal.pdf", "size_bytes": 28, "media_type": "application/pdf", "sha256": "2db51005db75f150c601055964edb0d489fd757c7bdcf1352fef49387717c3f7"}
]}
HTTP 200
[Asserts]
jsonpath "$.slots" count == 2
jsonpath "$.slots[0].client_file_id" == "answer.pdf"
jsonpath "$.slots[0].duplicate_of_version_id" == null
jsonpath "$.slots[0].required_headers" exists
jsonpath "$.slots[0].expires_at" isIsoDate
[Captures]
answer_url: jsonpath "$.slots[0].put_url"
answer_upload: jsonpath "$.slots[0].upload_id"
prequal_url: jsonpath "$.slots[1].put_url"
prequal_upload: jsonpath "$.slots[1].upload_id"

PUT {{answer_url}}
X-Amz-Checksum-Sha256: LjQOMchB8D3ZKmcng/c5jqZF2Smw1B4sqKSxdAAserU=
x-amz-tagging: recorded=false
`library answer source`
HTTP 200

PUT {{prequal_url}}
X-Amz-Checksum-Sha256: LbUQBdt18VDGAQVZZO2w1In9dXx73PE1L+9JOHcXw/c=
x-amz-tagging: recorded=false
`vendor prequalification pack`
HTTP 200

# A department approver may ask for slots too.
POST {{base_url}}/api/v1/tenant-documents/upload-urls
x-tenant-id: {{tenant}}
x-user-id: {{eng_approver}}
x-departments: {{dept_eng}}:approver
x-auth-time: {{newDate}}
{"files": [{"client_file_id": "other.pdf", "name": "other.pdf", "size_bytes": 5, "media_type": "application/pdf", "sha256": "2e340e31c841f03dd92a672783f7398ea645d929b0d41e2ca8a4b174002c7ab5"}]}
HTTP 200
[Asserts]
jsonpath "$.slots" count == 1

# Slot refusals: role, size, empty batch, too many files, bad hash.
POST {{base_url}}/api/v1/tenant-documents/upload-urls
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-auth-time: {{newDate}}
{"files": [{"client_file_id": "a.pdf", "name": "a.pdf", "size_bytes": 5, "media_type": "application/pdf", "sha256": "2e340e31c841f03dd92a672783f7398ea645d929b0d41e2ca8a4b174002c7ab5"}]}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/tenant-documents/upload-urls
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"files": [{"client_file_id": "huge.pdf", "name": "huge.pdf", "size_bytes": 1099511627776, "media_type": "application/pdf", "sha256": "2e340e31c841f03dd92a672783f7398ea645d929b0d41e2ca8a4b174002c7ab5"}]}
HTTP 413
[Asserts]
jsonpath "$.errorCode" == "UPLOAD_TOO_LARGE"

POST {{base_url}}/api/v1/tenant-documents/upload-urls
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"files": []}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenant-documents/upload-urls
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"files": [{"client_file_id": "a.pdf", "name": "a.pdf", "size_bytes": 5, "media_type": "application/pdf", "sha256": "xyz"}]}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

# The recording is a command: it needs a key and a role.
POST {{base_url}}/api/v1/tenant-documents
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"items": [{"upload_id": "{{answer_upload}}", "name": "answer.pdf", "size_bytes": 21, "media_type": "application/pdf", "sha256": "2e340e31c841f03dd92a672783f7398ea645d929b0d41e2ca8a4b174002c7ab5", "purpose": "library_item"}]}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenant-documents
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"items": [{"upload_id": "{{answer_upload}}", "name": "answer.pdf", "size_bytes": 21, "media_type": "application/pdf", "sha256": "2e340e31c841f03dd92a672783f7398ea645d929b0d41e2ca8a4b174002c7ab5", "purpose": "library_item"}]}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/tenant-documents
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"items": []}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenant-documents
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"items": [{"upload_id": "{{answer_upload}}", "name": "answer.pdf", "size_bytes": 21, "media_type": "application/pdf", "sha256": "2e340e31c841f03dd92a672783f7398ea645d929b0d41e2ca8a4b174002c7ab5", "purpose": "tender_document"}]}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

# Bytes that never arrived, and bytes that differ from the hash named.
POST {{base_url}}/api/v1/tenant-documents
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"items": [{"upload_id": "{{newUuid}}", "name": "lost.pdf", "size_bytes": 21, "media_type": "application/pdf", "sha256": "2e340e31c841f03dd92a672783f7398ea645d929b0d41e2ca8a4b174002c7ab5", "purpose": "library_item"}]}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "UPLOAD_OBJECT_MISSING"

POST {{base_url}}/api/v1/tenant-documents
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"items": [{"upload_id": "{{answer_upload}}", "name": "answer.pdf", "size_bytes": 21, "media_type": "application/pdf", "sha256": "2db51005db75f150c601055964edb0d489fd757c7bdcf1352fef49387717c3f7", "purpose": "library_item"}]}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "UPLOAD_HASH_MISMATCH"

# Both files are recorded with their purposes; the same key answers the same versions.
POST {{base_url}}/api/v1/tenant-documents
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: record-{{answer_upload}}
{"items": [
  {"upload_id": "{{answer_upload}}", "name": "answer.pdf", "size_bytes": 21, "media_type": "application/pdf", "sha256": "2e340e31c841f03dd92a672783f7398ea645d929b0d41e2ca8a4b174002c7ab5", "purpose": "library_item"},
  {"upload_id": "{{prequal_upload}}", "name": "prequal.pdf", "size_bytes": 28, "media_type": "application/pdf", "sha256": "2db51005db75f150c601055964edb0d489fd757c7bdcf1352fef49387717c3f7", "purpose": "vendor_prequalification"}
]}
HTTP 201
[Asserts]
jsonpath "$.items" count == 2
jsonpath "$.items[0].id" == "{{answer_upload}}"
jsonpath "$.items[0].tenant_purpose" == "library_item"
jsonpath "$.items[0].duplicate_of_version_id" == null
jsonpath "$.items[1].id" == "{{prequal_upload}}"
jsonpath "$.items[1].tenant_purpose" == "vendor_prequalification"

POST {{base_url}}/api/v1/tenant-documents
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: record-{{answer_upload}}
{"items": [
  {"upload_id": "{{answer_upload}}", "name": "answer.pdf", "size_bytes": 21, "media_type": "application/pdf", "sha256": "2e340e31c841f03dd92a672783f7398ea645d929b0d41e2ca8a4b174002c7ab5", "purpose": "library_item"},
  {"upload_id": "{{prequal_upload}}", "name": "prequal.pdf", "size_bytes": 28, "media_type": "application/pdf", "sha256": "2db51005db75f150c601055964edb0d489fd757c7bdcf1352fef49387717c3f7", "purpose": "vendor_prequalification"}
]}
HTTP 201
[Asserts]
jsonpath "$.items[0].id" == "{{answer_upload}}"

POST {{base_url}}/api/v1/tenant-documents
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: record-{{answer_upload}}
{"items": [{"upload_id": "{{answer_upload}}", "name": "renamed.pdf", "size_bytes": 21, "media_type": "application/pdf", "sha256": "2e340e31c841f03dd92a672783f7398ea645d929b0d41e2ca8a4b174002c7ab5", "purpose": "library_item"}]}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REUSED"

# A live version with the same bytes is named by a new slot.
POST {{base_url}}/api/v1/tenant-documents/upload-urls
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"files": [{"client_file_id": "again.pdf", "name": "again.pdf", "size_bytes": 21, "media_type": "application/pdf", "sha256": "2e340e31c841f03dd92a672783f7398ea645d929b0d41e2ca8a4b174002c7ab5"}]}
HTTP 200
[Asserts]
jsonpath "$.slots[0].duplicate_of_version_id" == "{{answer_upload}}"

# The Company Records Service reads one version: the recorded fields, no
# Tender, and no cache.
GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/document-versions/{{answer_upload}}
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/company-records
HTTP 200
[Asserts]
jsonpath "$.id" == "{{answer_upload}}"
jsonpath "$.tenant_purpose" == "library_item"
jsonpath "$.name" == "answer.pdf"
jsonpath "$.media_type" == "application/pdf"
jsonpath "$.size_bytes" == 21
jsonpath "$.content_hash" == "2e340e31c841f03dd92a672783f7398ea645d929b0d41e2ca8a4b174002c7ab5"
jsonpath "$.ingest_state" == "received"
jsonpath "$.deleted" == false
jsonpath "$.received_at" isIsoDate

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/document-versions/{{prequal_upload}}
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/company-records
HTTP 200
[Asserts]
jsonpath "$.tenant_purpose" == "vendor_prequalification"

# An unknown version, a version of another tenant, and a malformed id.
GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/document-versions/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/company-records
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "DOCUMENT_NOT_FOUND"

GET {{base_url}}/api/v1/internal/tenants/{{other_tenant}}/document-versions/{{answer_upload}}
x-tenant-id: {{other_tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/company-records
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "DOCUMENT_NOT_FOUND"

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/document-versions/not-a-uuid
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/company-records
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "DOCUMENT_NOT_FOUND"

# Another workload, no certificate, a missing role and a path tenant that differs.
GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/document-versions/{{answer_upload}}
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: {{xfcc_operator}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "CALLER_NOT_ADMITTED"

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/document-versions/{{answer_upload}}
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "CALLER_NOT_ADMITTED"

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/document-versions/{{answer_upload}}
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: tender_admin
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/company-records
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

GET {{base_url}}/api/v1/internal/tenants/{{other_tenant}}/document-versions/{{answer_upload}}
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: By=spiffe://tender/tender-service;URI=spiffe://tender-app/company-records
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "TENANT_PATH_MISMATCH"
