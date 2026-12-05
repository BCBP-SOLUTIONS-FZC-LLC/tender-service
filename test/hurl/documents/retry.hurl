# The quarantine retry. Ingestion quarantines a version by a DocumentQuarantined
# event on the llm-document queue; the retry returns it to received, keeps its
# failure count and asks ingestion to index it again.
#
# POST /api/v1/tenders/{tender_id}/documents/{document_id}/versions/{version_id}/retry

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"title": "Quarantine retry works"}
HTTP 201
[Captures]
tender_id: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents/upload-urls
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
{"files": [{"client_file_id": "sheet.pdf", "name": "sheet.pdf", "size_bytes": 9, "media_type": "application/pdf", "sha256": "9e17a1740064b46bca419f06916da2576fa030fbbb0b161afde5738acd1ccf6a"}]}
HTTP 200
[Captures]
put_url: jsonpath "$.slots[0].put_url"
upload_id: jsonpath "$.slots[0].upload_id"

PUT {{put_url}}
X-Amz-Checksum-Sha256: nhehdABktGvKQZ8GkW2iV2+gMPu7CxYa/eVzis0cz2o=
`sheet one`
HTTP 200

POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"documents": [{"upload_id": "{{upload_id}}", "name": "sheet.pdf", "size_bytes": 9, "media_type": "application/pdf", "sha256": "9e17a1740064b46bca419f06916da2576fa030fbbb0b161afde5738acd1ccf6a"}]}
HTTP 201
[Captures]
doc: jsonpath "$.versions[0].document_id"
version: jsonpath "$.versions[0].version_id"

# A version that is not quarantined has nothing to retry.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{doc}}/versions/{{version}}/retry
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Content-Type: application/json
Idempotency-Key: {{newUuid}}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "VERSION_NOT_QUARANTINED"

POST {{floci_url}}/000000000000/llm-document-tender-q
[FormParams]
Action: SendMessage
MessageBody: {"id":"{{newUuid}}","type":"DocumentQuarantined","source":"llm-ingestion","specversion":"1.0","tenant_id":"{{tenant}}","time":"{{auth_time}}","data":{"document_version_id":"{{version}}","reason":"parse_failed","stage":"parse","failure_count":2}}
HTTP 200

GET {{base_url}}/api/v1/tenders/{{tender_id}}/documents?view=quarantined
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
[Options]
retry: 30
retry-interval: 1000
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].version_id" == "{{version}}"
jsonpath "$.items[0].ingest_state" == "quarantined"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{doc}}/versions/{{version}}/retry
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Content-Type: application/json
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{doc}}/versions/{{version}}/retry
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Content-Type: application/json
Idempotency-Key: {{newUuid}}
HTTP 200
[Asserts]
jsonpath "$.ingest_state" == "received"
jsonpath "$.quarantine_reason" == null
jsonpath "$.ingest_failure_count" == 2

POST {{wiremock_url}}/__admin/requests/count
{"method": "POST", "url": "/ingestion/internal/reindex/{{version}}"}
HTTP 200
[Asserts]
jsonpath "$.count" == 1

# api/openapi.yaml declares no request body and no 415 for the retry, yet the
# handler reads a JSON body: a retry without a media type is refused. Recorded
# as a code and contract mismatch; the assertion pins today's answer.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{doc}}/versions/{{version}}/retry
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
HTTP 415
[Asserts]
jsonpath "$.errorCode" == "UNSUPPORTED_MEDIA_TYPE"
