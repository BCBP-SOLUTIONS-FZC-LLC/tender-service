# Security records (bonds, guarantees, insurances): request, list, detail,
# update, status moves and the coverage read.
# Release phase 2: run.sh globs this folder, as DeployedPhase is 2.
#
# A move to extension_requested is made by no route (an issuer's request is
# not recorded here), so the move to extended is covered by its refusal; the
# expiry is made by the deadline job, which the blackbox stack does not run.
#
# GET   /api/v1/tenders/{tender_id}/securities
# POST  /api/v1/tenders/{tender_id}/securities
# GET   /api/v1/tenders/{tender_id}/securities/{security_id}
# GET   /api/v1/tenders/{tender_id}/securities/coverage
# PATCH /api/v1/tenders/{tender_id}/securities/{security_id}
# POST  /api/v1/tenders/{tender_id}/securities/{security_id}/status
#
# Callers: a Tender/BD member (bd_user); the Tender Admin; a Tenant Admin who
# is neither (standing, no role); a person with no standing.

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Securities work"}
HTTP 201
[Captures]
tender_id: jsonpath "$.id"

# The instrument file the received securities name.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents/upload-urls
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"files": [{"client_file_id": "bond.pdf", "name": "bond.pdf", "size_bytes": 12, "media_type": "application/pdf", "sha256": "fb37c622323e194001e4803876049d73e1060a0177138a0d7b7315beee9dd980"}]}
HTTP 200
[Captures]
bond_url: jsonpath "$.slots[0].put_url"
bond_upload: jsonpath "$.slots[0].upload_id"

PUT {{bond_url}}
X-Amz-Checksum-Sha256: +zfGIjI+GUAB5IA4dgSdc+EGCgF3E4oNe3MVvu6d2YA=
x-amz-tagging: recorded=false
`site drawing`
HTTP 200

POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"documents": [{"upload_id": "{{bond_upload}}", "name": "bond.pdf", "size_bytes": 12, "media_type": "application/pdf", "sha256": "fb37c622323e194001e4803876049d73e1060a0177138a0d7b7315beee9dd980"}]}
HTTP 201
[Captures]
bond_doc: jsonpath "$.versions[0].document_id"
bond_version: jsonpath "$.versions[0].version_id"

# A record cites only a file that is scanned clean (LLD §7.2.22 step 18).
GET {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{bond_doc}}/versions/{{bond_version}}/content
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
[Options]
retry: 60
retry-interval: 1000
HTTP 200

# A Tender with no security lists none and is covered.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/securities
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.items" count == 0
jsonpath "$.next_cursor" == null

GET {{base_url}}/api/v1/tenders/{{tender_id}}/securities/coverage
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.all_covered" == true
jsonpath "$.securities" count == 0

# A request to Finance for a bid bond starts as requested; a replay answers the same record.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: bond-{{tender_id}}
{"kind": "bid_bond", "amount": "50000.00", "currency": "AED", "beneficiary": "Ministry of Works", "issuer": "First Gulf Bank", "required_form": "Unconditional on-demand", "required_until": "2031-06-30", "due_on": "2031-01-10", "returnable_key": "bid_bond"}
HTTP 201
[Asserts]
jsonpath "$.tender_id" == "{{tender_id}}"
jsonpath "$.kind" == "bid_bond"
jsonpath "$.status" == "requested"
jsonpath "$.amount" == "50000.00"
jsonpath "$.currency" == "AED"
jsonpath "$.beneficiary" == "Ministry of Works"
jsonpath "$.issuer" == "First Gulf Bank"
jsonpath "$.required_form" == "Unconditional on-demand"
jsonpath "$.required_until" == "2031-06-30"
jsonpath "$.due_on" == "2031-01-10"
jsonpath "$.valid_until" not exists
jsonpath "$.document_version_id" not exists
jsonpath "$.release_due" == false
jsonpath "$.record_version" == 1
[Captures]
bond_id: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: bond-{{tender_id}}
{"kind": "bid_bond", "amount": "50000.00", "currency": "AED", "beneficiary": "Ministry of Works", "issuer": "First Gulf Bank", "required_form": "Unconditional on-demand", "required_until": "2031-06-30", "due_on": "2031-01-10", "returnable_key": "bid_bond"}
HTTP 201
[Asserts]
jsonpath "$.id" == "{{bond_id}}"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: bond-{{tender_id}}
{"kind": "performance_bond"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REUSED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"kind": "performance_bond"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

# A record with only a kind is allowed; the Tender Admin may request too.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
Idempotency-Key: {{newUuid}}
{"kind": "performance_bond"}
HTTP 201
[Asserts]
jsonpath "$.kind" == "performance_bond"
jsonpath "$.status" == "requested"
jsonpath "$.amount" not exists
[Captures]
perf_id: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"kind": "insurance_certificate", "issuer": "Gulf Insurance"}
HTTP 201
[Captures]
ins_id: jsonpath "$.id"

# Refusals of a request: a missing or unknown kind, a malformed amount or currency, no role, no standing, no Tender.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"amount": "10"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"kind": "handshake"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"kind": "bid_bond", "amount": "12.345", "currency": "AED"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"kind": "bid_bond", "amount": "10", "currency": "dirham"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-tenant-roles: tenant_admin
Idempotency-Key: {{newUuid}}
{"kind": "bid_bond"}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
Idempotency-Key: {{newUuid}}
{"kind": "bid_bond"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{newUuid}}/securities
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
Idempotency-Key: {{newUuid}}
{"kind": "bid_bond"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# The list, by kind and status, and in pages.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/securities
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-tenant-roles: tenant_admin
HTTP 200
[Asserts]
jsonpath "$.items" count == 3

GET {{base_url}}/api/v1/tenders/{{tender_id}}/securities?kind=bid_bond
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].id" == "{{bond_id}}"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/securities?status=received
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.items" count == 0

GET {{base_url}}/api/v1/tenders/{{tender_id}}/securities?limit=2
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.items" count == 2
jsonpath "$.next_cursor" isString
[Captures]
next: jsonpath "$.next_cursor"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/securities?limit=2&cursor={{next}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.next_cursor" == null

GET {{base_url}}/api/v1/tenders/{{tender_id}}/securities?cursor=not-a-cursor
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "INVALID_CURSOR"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/securities?kind=handshake
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/securities
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# The detail.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/securities/{{bond_id}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.id" == "{{bond_id}}"
jsonpath "$.kind" == "bid_bond"
jsonpath "$.returnable_key" == "bid_bond"
jsonpath "$.record_version" == 1
jsonpath "$.updated_at" isString

GET {{base_url}}/api/v1/tenders/{{tender_id}}/securities/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "SECURITY_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/securities/{{bond_id}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# An update changes the descriptive fields against the version.
PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/securities/{{bond_id}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 1, "amount": "75000.00", "issuer": "Emirates NBD"}
HTTP 200
[Asserts]
jsonpath "$.amount" == "75000.00"
jsonpath "$.issuer" == "Emirates NBD"
jsonpath "$.beneficiary" == "Ministry of Works"
jsonpath "$.record_version" == 2

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/securities/{{bond_id}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 1, "amount": "1.00"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "OPTIMISTIC_LOCK_CONFLICT"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/securities/{{bond_id}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"amount": "1.00"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/securities/{{bond_id}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 2, "amount": "abc"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/securities/{{bond_id}}
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-tenant-roles: tenant_admin
{"record_version": 2, "amount": "1.00"}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/securities/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 1, "amount": "1.00"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "SECURITY_NOT_FOUND"

PATCH {{base_url}}/api/v1/tenders/{{newUuid}}/securities/{{bond_id}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 1, "amount": "1.00"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# Status moves. A request is filed as received with its instrument and validity end.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities/{{bond_id}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 2, "status": "received"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "SECURITY_VALIDITY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities/{{bond_id}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 2, "status": "received", "valid_until": "2031-06-30"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "DOCUMENT_REFERENCE_INVALID"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities/{{bond_id}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 2, "status": "received", "valid_until": "2031-06-30", "document_version_id": "{{newUuid}}"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "DOCUMENT_REFERENCE_INVALID"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities/{{bond_id}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 2, "status": "received", "valid_until": "2020-01-01", "document_version_id": "{{bond_version}}"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "SECURITY_VALIDITY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities/{{bond_id}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 1, "status": "received", "valid_until": "2031-06-30", "document_version_id": "{{bond_version}}"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "OPTIMISTIC_LOCK_CONFLICT"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities/{{bond_id}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 2, "status": "sleeping"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities/{{bond_id}}/status
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-tenant-roles: tenant_admin
{"record_version": 2, "status": "received", "valid_until": "2031-06-30", "document_version_id": "{{bond_version}}"}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities/{{newUuid}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 1, "status": "cancelled"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "SECURITY_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities/{{bond_id}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 2, "status": "received", "valid_until": "2031-06-30", "document_version_id": "{{bond_version}}"}
HTTP 200
[Asserts]
jsonpath "$.status" == "received"
jsonpath "$.valid_until" == "2031-06-30"
jsonpath "$.document_version_id" == "{{bond_version}}"
jsonpath "$.record_version" == 3

# A replay of the committed move answers a state refusal.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities/{{bond_id}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 2, "status": "received", "valid_until": "2031-06-30", "document_version_id": "{{bond_version}}"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "SECURITY_STATE_INVALID"

# A received bond is not cancelled, an amendment needs an extension request, and a
# bid bond is released only when its release is due.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities/{{bond_id}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 3, "status": "cancelled"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "SECURITY_STATE_INVALID"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities/{{bond_id}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 3, "status": "extended", "valid_until": "2032-06-30", "document_version_id": "{{bond_version}}"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "SECURITY_STATE_INVALID"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities/{{bond_id}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 3, "status": "released"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "SECURITY_STATE_INVALID"

# The received bond is live, so a change of its descriptive fields still works,
# and the coverage names it.
PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/securities/{{bond_id}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
{"record_version": 3, "required_form": "Conditional"}
HTTP 200
[Asserts]
jsonpath "$.required_form" == "Conditional"
jsonpath "$.record_version" == 4

POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities/{{bond_id}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 4, "status": "submitted"}
HTTP 200
[Asserts]
jsonpath "$.status" == "submitted"
jsonpath "$.valid_until" == "2031-06-30"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/securities/coverage
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.securities[?(@.security_id == '{{bond_id}}')].kind" == "bid_bond"
jsonpath "$.securities[?(@.security_id == '{{bond_id}}')].status" == "submitted"
jsonpath "$.securities[?(@.security_id == '{{bond_id}}')].valid_until" == "2031-06-30"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/securities/coverage
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/securities/coverage
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# A performance bond is released once Finance confirms it; a request not yet
# received is cancelled and then takes no update and no move.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities/{{perf_id}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 1, "status": "released"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "SECURITY_STATE_INVALID"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities/{{perf_id}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 1, "status": "received", "valid_until": "2031-12-31", "document_version_id": "{{bond_version}}"}
HTTP 200
[Asserts]
jsonpath "$.status" == "received"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities/{{perf_id}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 2, "status": "released"}
HTTP 200
[Asserts]
jsonpath "$.status" == "released"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}/securities/{{perf_id}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 3, "issuer": "Too late"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "SECURITY_STATE_INVALID"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities/{{ins_id}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 1, "status": "cancelled"}
HTTP 200
[Asserts]
jsonpath "$.status" == "cancelled"
jsonpath "$.record_version" == 2

POST {{base_url}}/api/v1/tenders/{{tender_id}}/securities/{{ins_id}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 2, "status": "submitted"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "SECURITY_STATE_INVALID"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/securities?status=cancelled
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].id" == "{{ins_id}}"

# A closed Tender takes no new request and no update, and its requests that
# hold no instrument are cancelled.
POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Securities closed"}
HTTP 201
[Captures]
closed_id: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{closed_id}}/securities
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"kind": "bid_bond"}
HTTP 201
[Captures]
closed_security: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{closed_id}}/rejection
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"rationale": "Not our trade."}
HTTP 200

POST {{base_url}}/api/v1/tenders/{{closed_id}}/securities
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"kind": "performance_bond"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "TENDER_CLOSED"

PATCH {{base_url}}/api/v1/tenders/{{closed_id}}/securities/{{closed_security}}
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 1, "issuer": "Too late"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "TENDER_CLOSED"

# The close cancelled the request that held no instrument, which is then terminal.
GET {{base_url}}/api/v1/tenders/{{closed_id}}/securities/{{closed_security}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.status" == "cancelled"

POST {{base_url}}/api/v1/tenders/{{closed_id}}/securities/{{closed_security}}/status
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": 2, "status": "received", "valid_until": "2031-06-30", "document_version_id": "{{bond_version}}"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "SECURITY_STATE_INVALID"
