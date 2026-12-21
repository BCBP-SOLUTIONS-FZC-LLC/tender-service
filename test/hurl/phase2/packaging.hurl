# Client Packaging: the packaging rules in force for a Tender (the client's
# rule set, or the Tender's own that replaces it) and the submission packages
# requested before a main or revised offer is recorded.
# Release phase 2: run.sh globs this folder, as DeployedPhase is 2.
#
# A package request succeeds only for an Active Tender that holds a sealed
# artifact of the compiled-offer Deliverable, and the assembly runs in the
# packaging job, which the blackbox stack does not run (it runs no reconciler),
# so the request, the detail and the content download have no 2xx path here:
# they are covered by their refusals, and the end-to-end and database suites
# cover their main path. The list answers an empty page.
#
# GET  /api/v1/tenders/{tender_id}/packaging-rules
# PUT  /api/v1/tenders/{tender_id}/packaging-rules
# GET  /api/v1/tenders/{tender_id}/submission-packages
# POST /api/v1/tenders/{tender_id}/submission-packages
# GET  /api/v1/tenders/{tender_id}/submission-packages/{package_id}
# GET  /api/v1/tenders/{tender_id}/submission-packages/{package_id}/content
#
# Callers: the Tender Admin; a Tender/BD member (bd_user); a person with no standing.

# A client's rule set arrives from the Company Records Service as an event. The
# client copy is keyed by the client's id alone and the stack's database
# outlives a run, so the run takes a new id: the request id of a health probe
# is a fresh UUID.
GET {{base_url}}/healthz
HTTP 200
[Captures]
client_id: header "X-Request-Id"

POST {{floci_url}}/000000000000/companyrecords-tender-q
[FormParams]
Action: SendMessage
MessageBody: {"id":"{{newUuid}}","type":"CompanyClientChanged","source":"company-records","specversion":"1.0","tenant_id":"{{tenant}}","time":"{{event_time}}","data":{"client_id":"{{client_id}}","record_version":1,"restore_epoch":1,"name":"Ministry of Works","kind":"owner","sector":"marine","region":"AE-DU","packaging_rules":{"entries":[{"source":"document_role:drawings","folder":"01_Drawings","format":"pdf"}],"max_file_bytes":10485760}}}
HTTP 200

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
[Options]
retry: 30
retry-interval: 1000
{"title": "Packaging work", "client_id": "{{client_id}}", "region": "AE-AZ"}
HTTP 201
[Captures]
tender_id: jsonpath "$.id"
tender_version: jsonpath "$.record_version"
[Asserts]
jsonpath "$.sector" == "marine"
jsonpath "$.region" == "AE-AZ"

# A Tender with no client rule of its own reads the client's rule set.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/packaging-rules
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
HTTP 200
[Asserts]
jsonpath "$.rules_source" == "client"
jsonpath "$.rules.entries" count == 1
jsonpath "$.rules.entries[0].source" == "document_role:drawings"
jsonpath "$.rules.entries[0].folder" == "01_Drawings"
jsonpath "$.rules.entries[0].format" == "pdf"
jsonpath "$.rules.max_file_bytes" == 10485760
jsonpath "$.rules_hash" matches "^[0-9a-f]{64}$"
[Captures]
client_hash: jsonpath "$.rules_hash"

# The Tender's own rule set replaces the client's whole, against the Tender's version.
PUT {{base_url}}/api/v1/tenders/{{tender_id}}/packaging-rules
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
{"record_version": {{tender_version}}, "rules": {"entries": [{"source": "document_role:specification", "folder": "02_Specs/Volume 1", "file_name": "{tender_reference}-{n}", "format": "pdf_a"}], "max_package_bytes": 52428800, "required_forms": [{"form_key": "bid_form", "title": "Form of bid", "source": "deliverable:offer"}]}}
HTTP 200
[Asserts]
jsonpath "$.rules_source" == "tender"
jsonpath "$.rules.entries" count == 1
jsonpath "$.rules.entries[0].source" == "document_role:specification"
jsonpath "$.rules.entries[0].format" == "pdf_a"
jsonpath "$.rules.max_package_bytes" == 52428800
jsonpath "$.rules.required_forms[0].form_key" == "bid_form"
jsonpath "$.rules_hash" matches "^[0-9a-f]{64}$"
jsonpath "$.rules_hash" != "{{client_hash}}"
jsonpath "$.record_version" > {{tender_version}}
[Captures]
tender_rules_hash: jsonpath "$.rules_hash"
rules_version: jsonpath "$.record_version"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/packaging-rules
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.rules_source" == "tender"
jsonpath "$.rules_hash" == "{{tender_rules_hash}}"
jsonpath "$.record_version" == {{rules_version}}
jsonpath "$.submission_mechanics" isCollection

# The refusals of the update: a version that is not current, an invalid rule
# set, a missing version, a role outside Tender Admin, no standing, no Tender.
PUT {{base_url}}/api/v1/tenders/{{tender_id}}/packaging-rules
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
{"record_version": {{tender_version}}, "rules": {"max_file_bytes": 10485760}}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "OPTIMISTIC_LOCK_CONFLICT"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/packaging-rules
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
{"record_version": {{rules_version}}, "rules": {"entries": [{"source": "document_role:drawings", "folder": "../escape"}]}}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "PACKAGING_RULES_INVALID"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/packaging-rules
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
{"record_version": {{rules_version}}, "rules": {"entries": [{"source": "document_role:drawings", "file_name": "{unknown_token}"}]}}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "PACKAGING_RULES_INVALID"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/packaging-rules
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
{"record_version": {{rules_version}}, "rules": {"entries": [{"source": "document_role:not_a_role"}]}}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "PACKAGING_RULES_INVALID"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/packaging-rules
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
{"rules": null}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/packaging-rules
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"record_version": {{rules_version}}, "rules": null}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/packaging-rules
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
{"record_version": {{rules_version}}, "rules": null}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

PUT {{base_url}}/api/v1/tenders/{{newUuid}}/packaging-rules
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
{"record_version": 1, "rules": null}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# Clearing the Tender's rule set returns to the client's.
PUT {{base_url}}/api/v1/tenders/{{tender_id}}/packaging-rules
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
{"record_version": {{rules_version}}, "rules": null}
HTTP 200
[Asserts]
jsonpath "$.rules_source" == "client"
jsonpath "$.rules_hash" == "{{client_hash}}"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/packaging-rules
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/packaging-rules
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# A Tender with neither rule set has none in force.
POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Packaging unruled"}
HTTP 201
[Captures]
bare_id: jsonpath "$.id"

GET {{base_url}}/api/v1/tenders/{{bare_id}}/packaging-rules
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 200
[Asserts]
jsonpath "$.rules_source" == "none"
jsonpath "$.rules" == null

# Submission packages: none yet.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/submission-packages
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
HTTP 200
[Asserts]
jsonpath "$.items" count == 0
jsonpath "$.next_cursor" not exists

GET {{base_url}}/api/v1/tenders/{{tender_id}}/submission-packages?cursor=not-a-cursor
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "INVALID_CURSOR"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/submission-packages?limit=101
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/submission-packages
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/submission-packages
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/submission-packages/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "SUBMISSION_PACKAGE_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/submission-packages/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/submission-packages/{{newUuid}}/content
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "SUBMISSION_PACKAGE_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/submission-packages/{{newUuid}}/content
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/submission-packages/{{newUuid}}/content
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# A package request: a Received Tender takes none.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/submission-packages
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"kind": "main_offer", "artifact_ids": ["{{newUuid}}"]}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "SUBMISSION_NOT_ALLOWED_IN_STATE"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/submission-packages
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
{"kind": "main_offer", "artifact_ids": ["{{newUuid}}"]}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/submission-packages
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"kind": "main_offer", "artifact_ids": []}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/submission-packages
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"kind": "client_letter", "artifact_ids": ["{{newUuid}}"]}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/submission-packages
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"kind": "main_offer", "envelope": "postal", "artifact_ids": ["{{newUuid}}"]}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/submission-packages
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-tenant-roles: tenant_admin
Idempotency-Key: {{newUuid}}
{"kind": "main_offer", "artifact_ids": ["{{newUuid}}"]}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/submission-packages
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
Idempotency-Key: {{newUuid}}
{"kind": "main_offer", "artifact_ids": ["{{newUuid}}"]}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

POST {{base_url}}/api/v1/tenders/{{newUuid}}/submission-packages
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
Idempotency-Key: {{newUuid}}
{"kind": "main_offer", "artifact_ids": ["{{newUuid}}"]}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# An Active Tender takes no request that names an artifact it does not hold.
POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Packaging active", "estimated_value": "1000000", "estimated_value_currency": "AED"}
HTTP 201
[Captures]
active_id: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{active_id}}/acceptance
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{}
HTTP 200

POST {{base_url}}/api/v1/tenders/{{active_id}}/decisions
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"kind": "bid", "outcome": "bid", "rationale": "We bid."}
HTTP 201
[Captures]
decision_id: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{active_id}}/decisions/{{decision_id}}/approvals
x-tenant-id: {{tenant}}
x-user-id: {{eng_approver}}
x-departments: {{dept_eng}}:reviewer,{{dept_bd}}:preparator
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"record_version": 1}
HTTP 200

POST {{base_url}}/api/v1/tenders/{{active_id}}/submission-packages
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"kind": "main_offer", "artifact_ids": ["{{newUuid}}"]}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "SUBMISSION_REFERENCE_INVALID"

# A closed Tender takes no request.
POST {{base_url}}/api/v1/tenders/{{bare_id}}/rejection
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"rationale": "Not our trade."}
HTTP 200

POST {{base_url}}/api/v1/tenders/{{bare_id}}/submission-packages
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"kind": "main_offer", "artifact_ids": ["{{newUuid}}"]}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "TENDER_CLOSED"

PUT {{base_url}}/api/v1/tenders/{{bare_id}}/packaging-rules
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
{"record_version": 1, "rules": null}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "TENDER_CLOSED"
