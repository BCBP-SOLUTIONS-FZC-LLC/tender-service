# Privacy requests: erasure, subject access and the subject access export.
# Release phase 2: run.sh globs this folder, as DeployedPhase is 2.
#
# POST /api/v1/privacy/erasure-requests
# GET  /api/v1/privacy/erasure-requests/{request_id}
# POST /api/v1/privacy/subject-access-requests
# GET  /api/v1/privacy/subject-access-requests/{request_id}
# GET  /api/v1/privacy/subject-access-requests/{request_id}/export
#
# The blackbox stack runs no reconciler, so the erasure and subject access jobs
# never run here: a request stays `pending`, and the export of a subject access
# request exists only after its job has run. This file covers the filing, the
# state read and every refusal; the completed state and the export download are
# covered by the end-to-end and database suites (LLD sections 19.4 and 19.5).
#
# Callers: the Tenant Admin; a plain member.

# Setup: a Tender with a partner, so the Tender Admin and the BD member are
# known to the tenant (an erasure subject must have acted in its evidence log).
POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Privacy work"}
HTTP 201
[Captures]
tender_id: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/partners
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"organisation": "Acme Civil LLC", "share_pct": 40, "lead": true, "contact_name": "Sam Partner"}
HTTP 201
[Captures]
partner_id: jsonpath "$.id"

# A user erasure is filed pending; the same key answers the same request.
POST {{base_url}}/api/v1/privacy/erasure-requests
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: erase-{{newUuid}}
{"subject_kind": "user", "user_id": "{{admin_user}}", "basis": "data_subject_request", "reference": "TICKET-1001"}
HTTP 202
[Asserts]
jsonpath "$.state" == "pending"
jsonpath "$.subject_kind" == "user"
jsonpath "$.reference" == "TICKET-1001"
jsonpath "$.created_at" isIsoDate
jsonpath "$.completed_at" == null
[Captures]
erasure_id: jsonpath "$.id"

GET {{base_url}}/api/v1/privacy/erasure-requests/{{erasure_id}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
HTTP 200
[Asserts]
jsonpath "$.id" == "{{erasure_id}}"
jsonpath "$.state" == "pending"
jsonpath "$.kind" exists
jsonpath "$.subject_kind" == "user"

# Another tenant does not see the request.
GET {{base_url}}/api/v1/privacy/erasure-requests/{{erasure_id}}
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "PRIVACY_REQUEST_NOT_FOUND"

GET {{base_url}}/api/v1/privacy/erasure-requests/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "PRIVACY_REQUEST_NOT_FOUND"

GET {{base_url}}/api/v1/privacy/erasure-requests/{{erasure_id}}
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

# Erasure refusals: key, fresh authentication, role, shape and subject.
POST {{base_url}}/api/v1/privacy/erasure-requests
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"subject_kind": "user", "user_id": "{{admin_user}}", "basis": "data_subject_request", "reference": "TICKET-1002"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/privacy/erasure-requests
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
Idempotency-Key: {{newUuid}}
{"subject_kind": "user", "user_id": "{{admin_user}}", "basis": "data_subject_request", "reference": "TICKET-1003"}
HTTP 401
[Asserts]
jsonpath "$.errorCode" == "FRESH_AUTHENTICATION_REQUIRED"

POST {{base_url}}/api/v1/privacy/erasure-requests
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{stale_auth_time}}
Idempotency-Key: {{newUuid}}
{"subject_kind": "user", "user_id": "{{admin_user}}", "basis": "data_subject_request", "reference": "TICKET-1003"}
HTTP 401
[Asserts]
jsonpath "$.errorCode" == "FRESH_AUTHENTICATION_REQUIRED"

POST {{base_url}}/api/v1/privacy/erasure-requests
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"subject_kind": "user", "user_id": "{{admin_user}}", "basis": "data_subject_request", "reference": "TICKET-1004"}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/privacy/erasure-requests
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"subject_kind": "user", "basis": "data_subject_request", "reference": "TICKET-1005"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/privacy/erasure-requests
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"subject_kind": "user", "user_id": "{{admin_user}}", "basis": "data_subject_request", "reference": ""}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/privacy/erasure-requests
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"subject_kind": "nobody", "user_id": "{{plain_user}}", "basis": "data_subject_request", "reference": "TICKET-1006"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

# A user that never acted in the tenant is unknown.
POST {{base_url}}/api/v1/privacy/erasure-requests
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"subject_kind": "user", "user_id": "{{newUuid}}", "basis": "data_subject_request", "reference": "TICKET-1010"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "ERASURE_SUBJECT_UNKNOWN"

# A partner contact entry of a Tender of the tenant is filed pending.
POST {{base_url}}/api/v1/privacy/erasure-requests
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"subject_kind": "contact", "owner_kind": "tender_partner", "owner_id": "{{tender_id}}", "entry_id": "{{partner_id}}", "basis": "legal_instruction", "reference": "TICKET-1011"}
HTTP 202
[Asserts]
jsonpath "$.state" == "pending"
jsonpath "$.subject_kind" == "contact"

# A Tender of another tenant is unknown.
POST {{base_url}}/api/v1/privacy/erasure-requests
x-tenant-id: {{other_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"subject_kind": "contact", "owner_kind": "tender_partner", "owner_id": "{{tender_id}}", "entry_id": "{{partner_id}}", "basis": "legal_instruction", "reference": "TICKET-1012"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "ERASURE_SUBJECT_UNKNOWN"

# A handover sender is unknown until mail handovers are built.
POST {{base_url}}/api/v1/privacy/erasure-requests
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"subject_kind": "contact", "owner_kind": "handover_sender", "owner_id": "{{newUuid}}", "entry_id": "{{newUuid}}", "basis": "legal_instruction", "reference": "TICKET-1007"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "ERASURE_SUBJECT_UNKNOWN"

# The key replay and its reuse with another body.
POST {{base_url}}/api/v1/privacy/erasure-requests
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: replay-{{erasure_id}}
{"subject_kind": "user", "user_id": "{{bd_user}}", "basis": "legal_instruction", "reference": "TICKET-1008"}
HTTP 202
[Captures]
replayed_id: jsonpath "$.id"

POST {{base_url}}/api/v1/privacy/erasure-requests
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: replay-{{erasure_id}}
{"subject_kind": "user", "user_id": "{{bd_user}}", "basis": "legal_instruction", "reference": "TICKET-1008"}
HTTP 202
[Asserts]
jsonpath "$.id" == "{{replayed_id}}"

POST {{base_url}}/api/v1/privacy/erasure-requests
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: replay-{{erasure_id}}
{"subject_kind": "user", "user_id": "{{admin_user}}", "basis": "legal_instruction", "reference": "TICKET-1009"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REUSED"

# Subject access: filed pending, read back, and refused as the erasure is.
POST {{base_url}}/api/v1/privacy/subject-access-requests
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: sar-{{newUuid}}
{"user_id": "{{admin_user}}", "reference": "TICKET-2001"}
HTTP 202
[Asserts]
jsonpath "$.state" == "pending"
jsonpath "$.reference" == "TICKET-2001"
[Captures]
sar_id: jsonpath "$.id"

GET {{base_url}}/api/v1/privacy/subject-access-requests/{{sar_id}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
HTTP 200
[Asserts]
jsonpath "$.id" == "{{sar_id}}"
jsonpath "$.state" == "pending"
jsonpath "$.export_expires_at" == null

GET {{base_url}}/api/v1/privacy/subject-access-requests/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "PRIVACY_REQUEST_NOT_FOUND"

GET {{base_url}}/api/v1/privacy/subject-access-requests/{{sar_id}}
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/privacy/subject-access-requests
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"user_id": "{{admin_user}}", "reference": "TICKET-2002"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/privacy/subject-access-requests
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
Idempotency-Key: {{newUuid}}
{"user_id": "{{admin_user}}", "reference": "TICKET-2003"}
HTTP 401
[Asserts]
jsonpath "$.errorCode" == "FRESH_AUTHENTICATION_REQUIRED"

POST {{base_url}}/api/v1/privacy/subject-access-requests
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"user_id": "{{admin_user}}", "reference": "TICKET-2004"}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/privacy/subject-access-requests
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"user_id": "not-a-uuid", "reference": "TICKET-2005"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/privacy/subject-access-requests
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"user_id": "{{plain_user}}"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

# The export of a pending request, an unknown one and a plain member.
GET {{base_url}}/api/v1/privacy/subject-access-requests/{{sar_id}}/export
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "PRIVACY_REQUEST_NOT_FOUND"

GET {{base_url}}/api/v1/privacy/subject-access-requests/{{newUuid}}/export
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "PRIVACY_REQUEST_NOT_FOUND"

GET {{base_url}}/api/v1/privacy/subject-access-requests/{{sar_id}}/export
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"
