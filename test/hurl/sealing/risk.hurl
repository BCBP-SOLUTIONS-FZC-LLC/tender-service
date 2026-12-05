# Risk Profile. A version is computed from Key Tender Information, which only
# an extraction completion writes: first the refusals of a Tender with no key
# information, then the version an ExtractionCompleted event leads to.
#
# GET  /api/v1/tenders/{tender_id}/risk-profile
# GET  /api/v1/tenders/{tender_id}/risk-profile/versions
# POST /api/v1/tenders/{tender_id}/risk-profile/recompute

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"title": "Sealing risk"}
HTTP 201
[Captures]
tender_id: jsonpath "$.id"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "RISK_PROFILE_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile?version=1
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "RISK_PROFILE_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile?version=x
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/risk-profile
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile/versions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 0

GET {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile/versions?cursor=@@
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "INVALID_CURSOR"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/risk-profile/versions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# A person with no standing sees no Tender.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile/versions
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# The recompute takes no body; one that sends a body of another media type is
# refused.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile/recompute
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
Content-Type: text/plain
```
recompute
```
HTTP 415
[Asserts]
jsonpath "$.errorCode" == "UNSUPPORTED_MEDIA_TYPE"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile/recompute
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Content-Type: application/json
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile/recompute
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{"force": true}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile/recompute
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
Content-Type: application/json
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "NO_KEY_INFORMATION"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile/recompute
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "NO_KEY_INFORMATION"

POST {{base_url}}/api/v1/tenders/{{newUuid}}/risk-profile/recompute
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
{}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# An extraction completion gives the Tender Key Tender Information with both
# risk fields found (test/stubs/llm-generation/sealing-risk.json); the worker
# records it, and a recompute computes version 1. The artefact version id is
# the Tender id, unique per run. The Tender is not in assessment, so only a
# person's recompute computes a version.
POST {{floci_url}}/000000000000/llm-generation-tender-q
[FormParams]
Action: SendMessage
MessageBody: {"id":"{{newUuid}}","type":"ExtractionCompleted","source":"llm-generation","specversion":"1.0","tenant_id":"{{tenant}}","time":"{{auth_time}}","data":{"tender_id":"{{tender_id}}","artefact_id":"0198c0a2-0000-7000-8000-00000000ab07","artefact_version_id":"{{tender_id}}","generation_id":"0198c0a2-0000-7000-8000-00000000ab08","schema_version":"v7","evidence_tier":"B","recipients":[]}}
HTTP 200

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
jsonpath "$.fields[?(@.field_key == 'payment_days')].outcome" == "found"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile/recompute
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
Content-Type: application/json
HTTP 200
[Asserts]
jsonpath "$.recomputed" == true
jsonpath "$.risk_profile.version_no" == 1
jsonpath "$.risk_profile.rule_version" == "r1"
jsonpath "$.risk_profile.factors" count == 2
[Captures]
risk_version: jsonpath "$.risk_profile.version_no"
risk_profile_id: jsonpath "$.risk_profile.id"

# The inputs did not change, so a second recompute answers the same version.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile/recompute
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
Content-Type: application/json
HTTP 200
[Asserts]
jsonpath "$.recomputed" == false
jsonpath "$.risk_profile.version_no" == {{risk_version}}

GET {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.version_no" == {{risk_version}}

GET {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile/versions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.next_cursor" == null

# A second extraction with shorter payment terms (artefact ab09 of
# test/stubs/llm-generation/sealing-risk.json) gives Key Tender Information
# version 2; the inputs changed, so a recompute computes Risk Profile version 2.
# The artefact version id is the id of Risk Profile version 1, unique per run
# and distinct from the first extraction's.
POST {{floci_url}}/000000000000/llm-generation-tender-q
[FormParams]
Action: SendMessage
MessageBody: {"id":"{{newUuid}}","type":"ExtractionCompleted","source":"llm-generation","specversion":"1.0","tenant_id":"{{tenant}}","time":"{{auth_time}}","data":{"tender_id":"{{tender_id}}","artefact_id":"0198c0a2-0000-7000-8000-00000000ab09","artefact_version_id":"{{risk_profile_id}}","generation_id":"0198c0a2-0000-7000-8000-00000000ab0a","schema_version":"v7","evidence_tier":"B","recipients":[]}}
HTTP 200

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
jsonpath "$.version_no" == 2

POST {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile/recompute
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
Content-Type: application/json
HTTP 200
[Asserts]
jsonpath "$.recomputed" == true
jsonpath "$.risk_profile.version_no" == 2

# A named version answers that version, not the latest.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile?version={{risk_version}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.version_no" == {{risk_version}}
jsonpath "$.version_no" == 1

GET {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile?version=2
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.version_no" == 2

GET {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.version_no" == 2

GET {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile/versions?limit=1
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Captures]
next: jsonpath "$.next_cursor"
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].version_no" == 2
jsonpath "$.next_cursor" isString

GET {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile/versions?limit=1&cursor={{next}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].version_no" == 1
jsonpath "$.next_cursor" == null

# A person without the Tender/BD role or Tender Admin may not ask.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/risk-profile/recompute
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-tenant-roles: tenant_admin
x-auth-time: {{auth_time}}
Idempotency-Key: {{newUuid}}
Content-Type: application/json
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"
