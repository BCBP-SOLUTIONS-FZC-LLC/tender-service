# The addendum decision. A version is flagged as a possible addendum when an
# extraction it triggered moves the submission deadline; the extraction
# completions arrive as ExtractionCompleted events on the llm-generation queue
# (stub results in test/stubs/llm-generation/documents-kti.json).
#
# POST /api/v1/tenders/{tender_id}/documents/{document_id}/versions/{version_id}/materiality

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Addendum decision works"}
HTTP 201
[Captures]
tender_id: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/acceptance
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{}
HTTP 200

# Three documents: the invitation, an addendum and a covering letter.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents/upload-urls
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"files": [
  {"client_file_id": "itt.pdf", "name": "itt.pdf", "size_bytes": 20, "media_type": "application/pdf", "sha256": "17fbe4378e6e46fa7e147f1cc45a58fd68b999c515bbad1fbe394c23d95d0dce"},
  {"client_file_id": "addendum.pdf", "name": "addendum.pdf", "size_bytes": 12, "media_type": "application/pdf", "sha256": "fb37c622323e194001e4803876049d73e1060a0177138a0d7b7315beee9dd980"},
  {"client_file_id": "letter.pdf", "name": "letter.pdf", "size_bytes": 9, "media_type": "application/pdf", "sha256": "9e17a1740064b46bca419f06916da2576fa030fbbb0b161afde5738acd1ccf6a"}
]}
HTTP 200
[Captures]
itt_url: jsonpath "$.slots[0].put_url"
itt_upload: jsonpath "$.slots[0].upload_id"
add_url: jsonpath "$.slots[1].put_url"
add_upload: jsonpath "$.slots[1].upload_id"
letter_url: jsonpath "$.slots[2].put_url"
letter_upload: jsonpath "$.slots[2].upload_id"

PUT {{itt_url}}
X-Amz-Checksum-Sha256: F/vkN45uRvp+FH8cxFpY/Wi5mcUVu60fvjlMI9ldDc4=
x-amz-tagging: recorded=false
`invitation to tender`
HTTP 200

PUT {{add_url}}
X-Amz-Checksum-Sha256: +zfGIjI+GUAB5IA4dgSdc+EGCgF3E4oNe3MVvu6d2YA=
x-amz-tagging: recorded=false
`site drawing`
HTTP 200

PUT {{letter_url}}
X-Amz-Checksum-Sha256: nhehdABktGvKQZ8GkW2iV2+gMPu7CxYa/eVzis0cz2o=
x-amz-tagging: recorded=false
`sheet one`
HTTP 200

POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"documents": [
  {"upload_id": "{{itt_upload}}", "name": "itt.pdf", "size_bytes": 20, "media_type": "application/pdf", "sha256": "17fbe4378e6e46fa7e147f1cc45a58fd68b999c515bbad1fbe394c23d95d0dce"},
  {"upload_id": "{{add_upload}}", "name": "addendum.pdf", "size_bytes": 12, "media_type": "application/pdf", "sha256": "fb37c622323e194001e4803876049d73e1060a0177138a0d7b7315beee9dd980"},
  {"upload_id": "{{letter_upload}}", "name": "letter.pdf", "size_bytes": 9, "media_type": "application/pdf", "sha256": "9e17a1740064b46bca419f06916da2576fa030fbbb0b161afde5738acd1ccf6a"}
]}
HTTP 201
[Captures]
itt_doc: jsonpath "$.versions[0].document_id"
itt_version: jsonpath "$.versions[0].version_id"
add_doc: jsonpath "$.versions[1].document_id"
add_version: jsonpath "$.versions[1].version_id"
letter_doc: jsonpath "$.versions[2].document_id"
letter_version: jsonpath "$.versions[2].version_id"

# A first extraction sets the deadline to 15 January 2031.
POST {{floci_url}}/000000000000/llm-generation-tender-q
[FormParams]
Action: SendMessage
MessageBody: {"id":"{{newUuid}}","type":"ExtractionCompleted","source":"llm-generation","specversion":"1.0","tenant_id":"{{tenant}}","time":"{{event_time}}","data":{"tender_id":"{{tender_id}}","artefact_id":"0198c0a2-0000-7000-8000-00000000ab01","artefact_version_id":"{{itt_version}}","generation_id":"0198c0a2-0000-7000-8000-00000000ab03","schema_version":"v7","evidence_tier":"B","trigger_document_version_id":"{{itt_version}}","recipients":[]}}
HTTP 200

GET {{base_url}}/api/v1/tenders/{{tender_id}}/key-information
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
[Options]
retry: 30
retry-interval: 1000
HTTP 200
[Asserts]
jsonpath "$.version_no" == 1

# Ingestion indexes the addendum; the indexing asks for an extraction, which the
# worker's extraction loop sends with the addendum as its trigger version.
POST {{floci_url}}/000000000000/llm-document-tender-q
[FormParams]
Action: SendMessage
MessageBody: {"id":"{{newUuid}}","type":"DocumentIndexed","source":"llm-ingestion","specversion":"1.0","tenant_id":"{{tenant}}","time":"{{event_time}}","data":{"document_version_id":"{{add_version}}","role_version":1}}
HTTP 200

POST {{wiremock_url}}/__admin/requests/count
[Options]
retry: 60
retry-interval: 1000
{"method": "POST", "url": "/llm-generation/api/v1/extractions/async", "bodyPatterns": [{"matchesJsonPath": "$[?(@.trigger_document_version_id == '{{add_version}}')]"}]}
HTTP 200
[Asserts]
jsonpath "$.count" >= 1

# The extraction it triggered moves the deadline to 1 February 2031 and flags it.
POST {{floci_url}}/000000000000/llm-generation-tender-q
[FormParams]
Action: SendMessage
MessageBody: {"id":"{{newUuid}}","type":"ExtractionCompleted","source":"llm-generation","specversion":"1.0","tenant_id":"{{tenant}}","time":"{{event_time}}","data":{"tender_id":"{{tender_id}}","artefact_id":"0198c0a2-0000-7000-8000-00000000ab04","artefact_version_id":"{{add_version}}","generation_id":"0198c0a2-0000-7000-8000-00000000ab03","schema_version":"v7","evidence_tier":"B","trigger_document_version_id":"{{add_version}}","recipients":[]}}
HTTP 200

GET {{base_url}}/api/v1/tenders/{{tender_id}}/documents?addendum_pending=true
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
[Options]
retry: 30
retry-interval: 1000
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].version_id" == "{{add_version}}"

# The decision is the Tender Admin's, for a pending version, with a key.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{add_doc}}/versions/{{add_version}}/materiality
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"material": false}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{letter_doc}}/versions/{{letter_version}}/materiality
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"material": false}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "ADDENDUM_NOT_PENDING"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{add_doc}}/versions/{{add_version}}/materiality
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{add_doc}}/versions/{{add_version}}/materiality
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"material": false}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

# A dismissal records material false and starts no Stage.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{add_doc}}/versions/{{add_version}}/materiality
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"material": false}
HTTP 200
[Asserts]
jsonpath "$.version.addendum_material" == false
jsonpath "$.stage_id" == null

POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{add_doc}}/versions/{{add_version}}/materiality
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"material": true}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "ADDENDUM_ALREADY_DECIDED"

POST {{base_url}}/api/v1/tenders/{{newUuid}}/documents/{{add_doc}}/versions/{{add_version}}/materiality
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"material": false}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"
