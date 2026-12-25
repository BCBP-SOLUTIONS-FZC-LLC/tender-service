# Pricing hand-offs: creation, list, detail, status and the priced result.
# Release phase 2: run.sh globs this folder, as DeployedPhase is 2.
#
# A hand-off needs a bill of quantities document and a Key Tender Information
# version. The extraction completion arrives as an ExtractionCompleted event on
# the llm-generation queue; the worker reads its result from the WireMock stub
# test/stubs/llm-generation/documents-kti.json, which answers for the version
# id the event names (here the Tender id).
#
# The priced result names a native-file Deliverable that a Procurement or
# engineering workflow creates through a participation answer, and the
# blackbox stack reaches none, so the result route is covered here by its
# refusals; the end-to-end and database suites cover its main path.
#
# GET  /api/v1/tenders/{tender_id}/pricing-handoffs
# POST /api/v1/tenders/{tender_id}/pricing-handoffs
# GET  /api/v1/tenders/{tender_id}/pricing-handoffs/{handoff_id}
# GET  /api/v1/tenders/{tender_id}/pricing-handoffs/status
# PUT  /api/v1/tenders/{tender_id}/pricing-handoffs/{handoff_id}/result
#
# Callers: a Tender/BD member (bd_user); the Tender Admin; a Tenant Admin who
# is neither (standing, no role); a person with no standing.

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Pricing work"}
HTTP 201
[Captures]
tender_id: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents/upload-urls
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"files": [
  {"client_file_id": "boq.pdf", "name": "boq.pdf", "size_bytes": 12, "media_type": "application/pdf", "sha256": "fb37c622323e194001e4803876049d73e1060a0177138a0d7b7315beee9dd980"},
  {"client_file_id": "resources.pdf", "name": "resources.pdf", "size_bytes": 20, "media_type": "application/pdf", "sha256": "17fbe4378e6e46fa7e147f1cc45a58fd68b999c515bbad1fbe394c23d95d0dce"}
]}
HTTP 200
[Captures]
boq_url: jsonpath "$.slots[0].put_url"
boq_upload: jsonpath "$.slots[0].upload_id"
res_url: jsonpath "$.slots[1].put_url"
res_upload: jsonpath "$.slots[1].upload_id"

PUT {{boq_url}}
X-Amz-Checksum-Sha256: +zfGIjI+GUAB5IA4dgSdc+EGCgF3E4oNe3MVvu6d2YA=
x-amz-tagging: recorded=false
`site drawing`
HTTP 200

PUT {{res_url}}
X-Amz-Checksum-Sha256: F/vkN45uRvp+FH8cxFpY/Wi5mcUVu60fvjlMI9ldDc4=
x-amz-tagging: recorded=false
`invitation to tender`
HTTP 200

POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"documents": [
  {"upload_id": "{{boq_upload}}", "name": "boq.pdf", "size_bytes": 12, "media_type": "application/pdf", "sha256": "fb37c622323e194001e4803876049d73e1060a0177138a0d7b7315beee9dd980"},
  {"upload_id": "{{res_upload}}", "name": "resources.pdf", "size_bytes": 20, "media_type": "application/pdf", "sha256": "17fbe4378e6e46fa7e147f1cc45a58fd68b999c515bbad1fbe394c23d95d0dce"}
]}
HTTP 201
[Captures]
boq_doc: jsonpath "$.versions[0].document_id"
boq_version: jsonpath "$.versions[0].version_id"
res_doc: jsonpath "$.versions[1].document_id"
res_version: jsonpath "$.versions[1].version_id"

# The hand-off takes only files that are scanned clean (LLD §7.2.22 step 18).
GET {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{boq_doc}}/versions/{{boq_version}}/content
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
[Options]
retry: 60
retry-interval: 1000
HTTP 200

GET {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{res_doc}}/versions/{{res_version}}/content
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
[Options]
retry: 60
retry-interval: 1000
HTTP 200

# A Tender with no hand-off has none to list and nothing stale.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.items" count == 0
jsonpath "$.next_cursor" == null

GET {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs/status
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.has_handoff" == false
jsonpath "$.stale" == false
jsonpath "$.items" count == 0
jsonpath "$.price_decision_resting_on_superseded_prices" == false

# Without Key Tender Information the pricing input is missing.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"boq_document_version_id": "{{boq_version}}"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "PRICING_INPUT_MISSING"

# The extraction completes and the worker records version 1.
POST {{floci_url}}/000000000000/llm-generation-tender-q
[FormParams]
Action: SendMessage
MessageBody: {"id":"{{newUuid}}","type":"ExtractionCompleted","source":"llm-generation","specversion":"1.0","tenant_id":"{{tenant}}","time":"{{event_time}}","data":{"tender_id":"{{tender_id}}","artefact_id":"0198c0a2-0000-7000-8000-00000000ab01","artefact_version_id":"{{tender_id}}","generation_id":"0198c0a2-0000-7000-8000-00000000ab03","schema_version":"v7","evidence_tier":"B","recipients":[]}}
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

# Refusals of a creation: no role, no standing, no Tender, a missing or unknown
# bill of quantities, a missing key.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-tenant-roles: tenant_admin
Idempotency-Key: {{newUuid}}
{"boq_document_version_id": "{{boq_version}}"}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
Idempotency-Key: {{newUuid}}
{"boq_document_version_id": "{{boq_version}}"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{newUuid}}/pricing-handoffs
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
Idempotency-Key: {{newUuid}}
{"boq_document_version_id": "{{boq_version}}"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"boq_document_version_id": "{{newUuid}}"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "DOCUMENT_REFERENCE_INVALID"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"boq_document_version_id": "{{boq_version}}", "resource_estimate_document_version_id": "{{newUuid}}"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "DOCUMENT_REFERENCE_INVALID"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"boq_document_version_id": "{{boq_version}}"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

# The hand-off: the package is stored and the record is sent. A replay of the key answers the same record.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: handoff-{{tender_id}}
{"boq_document_version_id": "{{boq_version}}", "resource_estimate_document_version_id": "{{res_version}}"}
HTTP 201
[Asserts]
jsonpath "$.tender_id" == "{{tender_id}}"
jsonpath "$.state" == "sent"
jsonpath "$.sent_by_user_id" == "{{bd_user}}"
jsonpath "$.sent_at" isString
jsonpath "$.kti_version_id" isString
jsonpath "$.vendor_prices" count == 0
jsonpath "$.bundle_hash" matches "^[0-9a-f]{64}$"
jsonpath "$.returned_at" not exists
jsonpath "$.record_version" == 1
[Captures]
first_id: jsonpath "$.id"
first_hash: jsonpath "$.bundle_hash"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: handoff-{{tender_id}}
{"boq_document_version_id": "{{boq_version}}", "resource_estimate_document_version_id": "{{res_version}}"}
HTTP 201
[Asserts]
jsonpath "$.id" == "{{first_id}}"
jsonpath "$.bundle_hash" == "{{first_hash}}"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: handoff-{{tender_id}}
{"boq_document_version_id": "{{boq_version}}"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REUSED"

# A hand-off sent in error is replaced by a new one, and the latest is the live one.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
Idempotency-Key: {{newUuid}}
{"boq_document_version_id": "{{boq_version}}"}
HTTP 201
[Captures]
second_id: jsonpath "$.id"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.items" count == 2
jsonpath "$.items[0].id" == "{{second_id}}"
jsonpath "$.items[1].id" == "{{first_id}}"
jsonpath "$.next_cursor" == null

GET {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs?limit=1
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.next_cursor" isString
[Captures]
next: jsonpath "$.next_cursor"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs?limit=1&cursor={{next}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].id" == "{{first_id}}"
jsonpath "$.next_cursor" == null

GET {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs?cursor=not-a-cursor
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "INVALID_CURSOR"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/pricing-handoffs
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# The detail names the service's content route of the package.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs/{{first_id}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.id" == "{{first_id}}"
jsonpath "$.state" == "sent"
jsonpath "$.bundle_hash" == "{{first_hash}}"
jsonpath "$.bundle_download_url" == "/api/v1/tenders/{{tender_id}}/pricing-handoffs/{{first_id}}/content"

# The package is streamed decrypted by the service.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs/{{first_id}}/content
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
Content-Type: application/zip
Content-Disposition: attachment; filename="pricing-{{first_id}}.zip"
[Asserts]
bytes startsWith hex,504b0304;

GET {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs/{{newUuid}}/content
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "PRICING_HANDOFF_NOT_FOUND"

# Another tenant has no standing on the Tender.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs/{{first_id}}/content
x-tenant-id: {{newUuid}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "PRICING_HANDOFF_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/pricing-handoffs/{{first_id}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs/{{first_id}}
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# The status names the live hand-off. No Package has a selected vendor, so nothing is stale.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs/status
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.has_handoff" == true
jsonpath "$.stale" == false
jsonpath "$.latest_handoff_id" == "{{second_id}}"
jsonpath "$.items" count == 0
jsonpath "$.price_decision_resting_on_superseded_prices" == false

GET {{base_url}}/api/v1/tenders/{{newUuid}}/pricing-handoffs/status
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs/status
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# The priced result: a Deliverable that is not a native-file Deliverable of the Tender is refused.
PUT {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs/{{first_id}}/result
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 1, "priced_deliverable_id": "{{newUuid}}", "direct_cost": "1000.00", "indirect_cost": "200.00", "risk_cost": "50.00", "currency": "AED"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "PRICED_DELIVERABLE_INVALID"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs/{{first_id}}/result
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 7, "priced_deliverable_id": "{{newUuid}}", "direct_cost": "1000.00", "indirect_cost": "200.00", "risk_cost": "50.00", "currency": "AED"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "OPTIMISTIC_LOCK_CONFLICT"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs/{{first_id}}/result
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"priced_deliverable_id": "{{newUuid}}", "direct_cost": "1000.00", "indirect_cost": "200.00", "risk_cost": "50.00", "currency": "AED"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs/{{first_id}}/result
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 1, "priced_deliverable_id": "{{newUuid}}", "direct_cost": "-5.00", "indirect_cost": "200.00", "risk_cost": "50.00", "currency": "AED"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs/{{first_id}}/result
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 1, "priced_deliverable_id": "{{newUuid}}", "direct_cost": "1000.00", "indirect_cost": "200.00", "risk_cost": "50.00", "currency": "dirham"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs/{{first_id}}/result
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-tenant-roles: tenant_admin
{"record_version": 1, "priced_deliverable_id": "{{newUuid}}", "direct_cost": "1000.00", "indirect_cost": "200.00", "risk_cost": "50.00", "currency": "AED"}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/pricing-handoffs/{{newUuid}}/result
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 1, "priced_deliverable_id": "{{newUuid}}", "direct_cost": "1000.00", "indirect_cost": "200.00", "risk_cost": "50.00", "currency": "AED"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "PRICING_HANDOFF_NOT_FOUND"

PUT {{base_url}}/api/v1/tenders/{{newUuid}}/pricing-handoffs/{{first_id}}/result
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 1, "priced_deliverable_id": "{{newUuid}}", "direct_cost": "1000.00", "indirect_cost": "200.00", "risk_cost": "50.00", "currency": "AED"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# A closed Tender takes no new hand-off.
POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Pricing closed"}
HTTP 201
[Captures]
closed_id: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{closed_id}}/rejection
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"rationale": "Not our trade."}
HTTP 200

POST {{base_url}}/api/v1/tenders/{{closed_id}}/pricing-handoffs
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"boq_document_version_id": "{{boq_version}}"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "TENDER_CLOSED"
