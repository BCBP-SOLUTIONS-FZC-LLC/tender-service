# Submission records: record, replay, read with the sealed record, correct and
# list, and the state, role and reference refusals. A main offer needs an
# approved offer Deliverable, which needs a sealed artifact; the blackbox
# stubs reach neither, so the main offer is covered by its refusals.
#
# GET  /api/v1/tenders/{tender_id}/submissions
# POST /api/v1/tenders/{tender_id}/submissions
# GET  /api/v1/tenders/{tender_id}/submissions/{submission_id}
# GET  /api/v1/tenders/{tender_id}/submissions/{submission_id}/content
# POST /api/v1/tenders/{tender_id}/submissions/{submission_id}/correction

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Sealing submissions", "estimated_value": "1000000", "estimated_value_currency": "AED"}
HTTP 201
[Captures]
tender_id: jsonpath "$.id"
received_at: jsonpath "$.received_at"

# A Received Tender takes no record.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/submissions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"kind": "client_letter", "channel": "email", "sent_at": "{{newDate}}"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "SUBMISSION_NOT_ALLOWED_IN_STATE"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/acceptance
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{}
HTTP 200

GET {{base_url}}/api/v1/tenders/{{tender_id}}/submissions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 0

# A send time later than five minutes from now is refused.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/submissions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"kind": "client_letter", "channel": "email", "sent_at": "2099-01-01T00:00:00Z"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/submissions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"kind": "carrier_pigeon", "channel": "email", "sent_at": "{{newDate}}"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/submissions
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-tenant-roles: tender_member
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"kind": "client_letter", "channel": "email", "sent_at": "{{newDate}}"}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/submissions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"kind": "client_letter", "channel": "email", "sent_at": "{{newDate}}"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

# A main offer waits for an Active Tender.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/submissions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"kind": "main_offer", "channel": "portal", "sent_at": "{{newDate}}", "proof_document_version_id": "{{newUuid}}", "proof_kind": "portal_receipt"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "SUBMISSION_NOT_ALLOWED_IN_STATE"

# The record: a client letter sent when the Tender arrived, sealed into the artifact bucket.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/submissions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: letter-{{tender_id}}
{"kind": "client_letter", "channel": "email", "sent_at": "{{received_at}}", "external_inputs": [{"name": "Cover letter", "hash": "0000000000000000000000000000000000000000000000000000000000000000"}]}
HTTP 201
[Captures]
submission_id: jsonpath "$.id"
[Asserts]
jsonpath "$.kind" == "client_letter"
jsonpath "$.channel" == "email"
jsonpath "$.issued_by_user_id" == "{{admin_user}}"
jsonpath "$.corrected" == false
jsonpath "$.sealed_download_url" == null
jsonpath "$.sealed_hash" matches /^[0-9a-f]{64}$/
jsonpath "$.included_artifact_ids" count == 0

POST {{base_url}}/api/v1/tenders/{{tender_id}}/submissions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: letter-{{tender_id}}
{"kind": "client_letter", "channel": "email", "sent_at": "{{received_at}}", "external_inputs": [{"name": "Cover letter", "hash": "0000000000000000000000000000000000000000000000000000000000000000"}]}
HTTP 201
[Asserts]
jsonpath "$.id" == "{{submission_id}}"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/submissions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: letter-{{tender_id}}
{"kind": "client_letter", "channel": "portal", "sent_at": "{{received_at}}"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REUSED"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/submissions/{{submission_id}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.id" == "{{submission_id}}"
jsonpath "$.sealed_download_url" == "/api/v1/tenders/{{tender_id}}/submissions/{{submission_id}}/content"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/submissions/{{submission_id}}/content
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
header "Content-Type" == "application/json"
header "Content-Disposition" == "attachment; filename={{submission_id}}.json"
body contains "\"record_sha256\""

GET {{base_url}}/api/v1/tenders/{{tender_id}}/submissions/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "SUBMISSION_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/submissions/{{newUuid}}/content
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "SUBMISSION_NOT_FOUND"

# A correction takes the kind of the record it corrects, once.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/submissions/{{submission_id}}/correction
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"kind": "client_letter", "channel": "portal", "sent_at": "{{newDate}}"}
HTTP 201
[Captures]
corrected_id: jsonpath "$.id"
[Asserts]
jsonpath "$.corrects_submission_id" == "{{submission_id}}"
jsonpath "$.channel" == "portal"
jsonpath "$.kind" == "client_letter"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/submissions/{{submission_id}}/correction
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"kind": "client_letter", "channel": "portal", "sent_at": "{{newDate}}"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "SUBMISSION_ALREADY_CORRECTED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/submissions/{{corrected_id}}/correction
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"kind": "clarification", "channel": "portal", "sent_at": "{{newDate}}"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "CORRECTION_MISMATCH"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/submissions/{{newUuid}}/correction
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"kind": "client_letter", "channel": "portal", "sent_at": "{{newDate}}"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "SUBMISSION_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/submissions/{{submission_id}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.corrected" == true

GET {{base_url}}/api/v1/tenders/{{tender_id}}/submissions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].id" == "{{corrected_id}}"
jsonpath "$.items[0].sealed_download_url" == null

GET {{base_url}}/api/v1/tenders/{{tender_id}}/submissions?include_corrected=true&kind=client_letter
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 2

GET {{base_url}}/api/v1/tenders/{{tender_id}}/submissions?include_corrected=true&limit=1
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Captures]
next: jsonpath "$.next_cursor"
[Asserts]
jsonpath "$.items" count == 1

GET {{base_url}}/api/v1/tenders/{{tender_id}}/submissions?include_corrected=true&limit=1&cursor={{next}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.next_cursor" == null

GET {{base_url}}/api/v1/tenders/{{tender_id}}/submissions?kind=main_offer
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 0

GET {{base_url}}/api/v1/tenders/{{newUuid}}/submissions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# A sealed bid decision makes the Tender Active, where a main offer is recorded.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/decisions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"kind": "bid", "outcome": "bid", "rationale": "We bid."}
HTTP 201
[Captures]
decision_id: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/decisions/{{decision_id}}/approvals
x-tenant-id: {{tenant}}
x-user-id: {{eng_approver}}
x-departments: {{dept_eng}}:reviewer,{{dept_bd}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"record_version": 1}
HTTP 200
[Asserts]
jsonpath "$.state" == "sealed"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/submissions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"kind": "main_offer", "channel": "portal", "sent_at": "{{newDate}}"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "PROOF_OF_DELIVERY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/submissions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"kind": "main_offer", "channel": "portal", "sent_at": "{{newDate}}", "proof_document_version_id": "{{newUuid}}", "proof_kind": "portal_receipt"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "SUBMISSION_REFERENCE_INVALID"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/submissions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"kind": "clarification", "channel": "portal", "sent_at": "{{newDate}}", "envelope": "technical", "submission_group_id": "{{newUuid}}"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "ENVELOPE_INVALID"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/submissions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"kind": "revised_offer", "channel": "portal", "sent_at": "{{newDate}}"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "SUBMISSION_NOT_ALLOWED_IN_STATE"
