# Key Tender Information: the extraction request, the version an extraction
# completion records, its reads, a person's change to a field, and the
# returnables. The completion arrives as an ExtractionCompleted event sent to
# the llm-generation queue on Floci; the worker records it, reading the result
# from the WireMock stub test/stubs/llm-generation/documents-kti.json.
#
# POST  /api/v1/tenders/{tender_id}/extractions
# GET   /api/v1/tenders/{tender_id}/key-information
# GET   /api/v1/tenders/{tender_id}/key-information/versions
# PATCH /api/v1/tenders/{tender_id}/key-information/fields/{field_key}
# GET   /api/v1/tenders/{tender_id}/returnables
# PUT   /api/v1/tenders/{tender_id}/returnables/{field_key}/mark

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"title": "Key information works"}
HTTP 201
[Captures]
tender_id: jsonpath "$.id"

# Before any extraction the Tender has no Key Tender Information.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/key-information
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "KEY_INFORMATION_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/returnables
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "KEY_INFORMATION_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/key-information/versions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 0

# A request for an extraction is accepted and due at once; a second joins it.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/extractions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Content-Type: application/json
Idempotency-Key: {{newUuid}}
HTTP 202
[Asserts]
jsonpath "$.tender_id" == "{{tender_id}}"
jsonpath "$.due_at" isIsoDate
[Captures]
due_at: jsonpath "$.due_at"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/extractions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Content-Type: application/json
Idempotency-Key: {{newUuid}}
HTTP 202
[Asserts]
jsonpath "$.due_at" == "{{due_at}}"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/extractions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-auth-time: {{auth_time}}
Content-Type: application/json
Idempotency-Key: {{newUuid}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/extractions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Content-Type: application/json
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{newUuid}}/extractions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Content-Type: application/json
Idempotency-Key: {{newUuid}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# The extraction completes.
POST {{floci_url}}/000000000000/llm-generation-tender-q
[FormParams]
Action: SendMessage
MessageBody: {"id":"{{newUuid}}","type":"ExtractionCompleted","source":"llm-generation","specversion":"1.0","tenant_id":"{{tenant}}","time":"{{auth_time}}","data":{"tender_id":"{{tender_id}}","artefact_id":"0198c0a2-0000-7000-8000-00000000ab01","artefact_version_id":"{{tender_id}}","generation_id":"0198c0a2-0000-7000-8000-00000000ab03","schema_version":"v7","evidence_tier":"B","recipients":[]}}
HTTP 200

# The worker records version 1.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/key-information
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
[Options]
retry: 30
retry-interval: 1000
HTTP 200
[Asserts]
jsonpath "$.version_no" == 1
jsonpath "$.is_latest" == true
jsonpath "$.evidence_grade" == "B"
jsonpath "$.fields[?(@.field_key == 'closing_date')].outcome" == "found"
jsonpath "$.fields[?(@.field_key == 'closing_date')].group" == "dates"
jsonpath "$.fields[?(@.field_key == 'payment_days')].outcome" == "no_supporting_evidence"

# A second extraction records version 2 with a changed deadline extract.
POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"title": "Key information second artefact version"}
HTTP 201
[Captures]
second_ref: jsonpath "$.id"

POST {{floci_url}}/000000000000/llm-generation-tender-q
[FormParams]
Action: SendMessage
MessageBody: {"id":"{{newUuid}}","type":"ExtractionCompleted","source":"llm-generation","specversion":"1.0","tenant_id":"{{tenant}}","time":"{{auth_time}}","data":{"tender_id":"{{tender_id}}","artefact_id":"0198c0a2-0000-7000-8000-00000000ab01","artefact_version_id":"{{second_ref}}","generation_id":"0198c0a2-0000-7000-8000-00000000ab03","schema_version":"v7","evidence_tier":"B","recipients":[]}}
HTTP 200

GET {{base_url}}/api/v1/tenders/{{tender_id}}/key-information/versions?limit=1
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
jsonpath "$.items[0].version_no" == 2
jsonpath "$.next_cursor" isString
[Captures]
next: jsonpath "$.next_cursor"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/key-information/versions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
[Query]
limit: 1
cursor: {{next}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].version_no" == 1

GET {{base_url}}/api/v1/tenders/{{tender_id}}/key-information/versions?cursor=@@
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "INVALID_CURSOR"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/key-information/versions?limit=0
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/key-information/versions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# Reads of a named version, a field and a group.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/key-information?version_no=1&field_key=closing_date&compare=false
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.version_no" == 1
jsonpath "$.is_latest" == false
jsonpath "$.fields" count == 1
jsonpath "$.changed_field_keys" not exists

GET {{base_url}}/api/v1/tenders/{{tender_id}}/key-information?compare=true&group=commercial
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.version_no" == 2
jsonpath "$.fields" count == 2
jsonpath "$.changed_field_keys" exists

GET {{base_url}}/api/v1/tenders/{{tender_id}}/key-information?version_no=0
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/key-information?compare=maybe
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

# A person confirms the deadline, then chooses an extract; a stale revision,
# an unknown field and a superseded version are refused.
PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/key-information/fields/closing_date
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
{"kti_version_no": 2, "field_revision": 0, "change": "confirm", "note": "checked against the invitation letter"}
HTTP 200
[Asserts]
jsonpath "$.field_key" == "closing_date"
jsonpath "$.verification" == "verified"
jsonpath "$.field_revision" == 1
jsonpath "$.verified_by" == "{{admin_user}}"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/key-information/fields/closing_date
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
{"kti_version_no": 2, "field_revision": 0, "change": "confirm"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "KEY_FIELD_REVISION_CONFLICT"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/key-information/fields/closing_date
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
{"kti_version_no": 2, "field_revision": 1, "change": "choose_extract", "extract_id": "c2"}
HTTP 200
[Asserts]
jsonpath "$.chosen_extract_id" == "c2"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/key-information/fields/missing
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
{"kti_version_no": 2, "field_revision": 0, "change": "confirm"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "KEY_FIELD_NOT_FOUND"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/key-information/fields/liquidated_damages
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
{"kti_version_no": 1, "field_revision": 0, "change": "confirm"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "KEY_VERSION_SUPERSEDED"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/key-information/fields/closing_date
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
{"change": "erase"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

# The returnables of the latest version: bid_bond is the profile schema's one
# field of the returnables group, outstanding until someone marks it.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/returnables
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.kti_version_no" == 2
jsonpath "$.items" count == 1
jsonpath "$.items[0].field_key" == "bid_bond"
jsonpath "$.items[0].status" == "outstanding"
jsonpath "$.outstanding_count" == 1
[Captures]
bond_revision: jsonpath "$.items[0].field_revision"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/returnables/bid_bond/mark
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
x-auth-time: {{auth_time}}
{"kti_version_no": 2, "field_revision": {{bond_revision}}, "status": "supplied"}
HTTP 200
[Asserts]
jsonpath "$.field_key" == "bid_bond"
jsonpath "$.status" == "supplied"
jsonpath "$.marked_by" == "{{bd_user}}"

# The revision moved, so a mark that names the old one is refused.
PUT {{base_url}}/api/v1/tenders/{{tender_id}}/returnables/bid_bond/mark
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
{"kti_version_no": 2, "field_revision": {{bond_revision}}, "status": "outstanding"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "KEY_FIELD_REVISION_CONFLICT"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/returnables/bid_bond/mark
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-auth-time: {{auth_time}}
{"kti_version_no": 2, "field_revision": 1, "status": "outstanding"}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/returnables
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items[0].status" == "supplied"
jsonpath "$.outstanding_count" == 0

GET {{base_url}}/api/v1/tenders/{{newUuid}}/returnables
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/returnables/closing_date/mark
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
{"kti_version_no": 2, "field_revision": 2, "status": "supplied"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "RETURNABLE_NOT_FOUND"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/returnables/closing_date/mark
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
{"kti_version_no": 2, "field_revision": 2, "status": "lost"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

PUT {{base_url}}/api/v1/tenders/{{newUuid}}/returnables/bid_bond/mark
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
{"kti_version_no": 1, "field_revision": 0, "status": "supplied"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# api/openapi.yaml declares no request body and no 415 for an extraction
# request, yet the handler reads a JSON body: a request without a media type is
# refused. Recorded as a code and contract mismatch; the assertion pins today's
# answer.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/extractions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
HTTP 415
[Asserts]
jsonpath "$.errorCode" == "UNSUPPORTED_MEDIA_TYPE"
