# Procurement's reads of what must go to vendors: the proposed vendor issues of
# one Tender (a client addendum and an open Package that no vendor_package
# record names) and the Procurement work list across Tenders (the same pairs,
# and Packages that close inside the horizon with outstanding invitations).
# Release phase 2: run.sh globs this folder, as DeployedPhase is 2.
#
# The Package's offer due date is the time the file runs. No deadline job runs
# in the blackbox stack, so the Package stays issued and closes inside every
# horizon.
#
# GET /api/v1/tenders/{tender_id}/proposed-vendor-issues
# GET /api/v1/work-lists/procurement
#
# Callers: a Procurement user who is also in Tender/BD (bd_user); a Tender/BD
# member outside Procurement; a person with no standing on the Tender.

GET {{base_url}}/healthz
HTTP 200
[Captures]
vendor_alpha: header "X-Request-Id"

POST {{floci_url}}/000000000000/companyrecords-tender-q
[FormParams]
Action: SendMessage
MessageBody: {"id":"{{newUuid}}","type":"CompanyVendorChanged","source":"company-records","specversion":"1.0","tenant_id":"{{tenant}}","time":"{{event_time}}","data":{"vendor_id":"{{vendor_alpha}}","record_version":1,"restore_epoch":1,"name":"Alpha Civil LLC","client_approvals":{},"prequalification_document_ids":[]}}
HTTP 200

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Vendor issues work", "estimated_value": "1000000", "estimated_value_currency": "AED"}
HTTP 201
[Captures]
tender_id: jsonpath "$.id"
received_at: jsonpath "$.received_at"

# Before any addendum or Package the Tender proposes nothing.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/proposed-vendor-issues
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
HTTP 200
[Asserts]
jsonpath "$.items" count == 0
jsonpath "$.next_cursor" == null

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"name": "Civil works", "owning_department_id": "{{dept_procurement}}", "offer_due_at": "{{newDate}}"}
HTTP 201
[Captures]
pkg: jsonpath "$.id"

# The client's addendum: a document with the addendum role.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/documents/upload-urls
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"files": [{"client_file_id": "addendum.pdf", "name": "addendum.pdf", "size_bytes": 12, "media_type": "application/pdf", "sha256": "fb37c622323e194001e4803876049d73e1060a0177138a0d7b7315beee9dd980"}]}
HTTP 200
[Captures]
add_url: jsonpath "$.slots[0].put_url"
add_upload: jsonpath "$.slots[0].upload_id"

PUT {{add_url}}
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
{"documents": [{"upload_id": "{{add_upload}}", "name": "addendum.pdf", "size_bytes": 12, "media_type": "application/pdf", "sha256": "fb37c622323e194001e4803876049d73e1060a0177138a0d7b7315beee9dd980", "document_role": "addendum"}]}
HTTP 201
[Captures]
add_doc: jsonpath "$.versions[0].document_id"
add_version: jsonpath "$.versions[0].version_id"

# A record cites only a file that is scanned clean (LLD §7.2.22 step 18).
GET {{base_url}}/api/v1/tenders/{{tender_id}}/documents/{{add_doc}}/versions/{{add_version}}/content
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
[Options]
retry: 60
retry-interval: 1000
HTTP 200

# The pair of the addendum and the open Package is proposed.
GET {{base_url}}/api/v1/tenders/{{tender_id}}/proposed-vendor-issues
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].document_version_id" == "{{add_version}}"
jsonpath "$.items[0].document_name" == "addendum.pdf"
jsonpath "$.items[0].tender_id" == "{{tender_id}}"
jsonpath "$.items[0].tender_title" == "Vendor issues work"
jsonpath "$.items[0].package_id" == "{{pkg}}"
jsonpath "$.items[0].package_name" == "Civil works"
jsonpath "$.items[0].round" == 1
jsonpath "$.items[0].package_state" == "drafting"
jsonpath "$.items[0].received_at" isString
jsonpath "$.items[0].unconfirmed_flag" isBoolean
jsonpath "$.next_cursor" == null

GET {{base_url}}/api/v1/tenders/{{tender_id}}/proposed-vendor-issues?limit=1
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
HTTP 200
[Asserts]
jsonpath "$.items" count == 1

GET {{base_url}}/api/v1/tenders/{{tender_id}}/proposed-vendor-issues?cursor=not-a-cursor
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "INVALID_CURSOR"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/proposed-vendor-issues?limit=0
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/proposed-vendor-issues
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-departments: {{dept_bd}}:preparator
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

GET {{base_url}}/api/v1/tenders/{{tender_id}}/proposed-vendor-issues
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-departments: {{dept_procurement}}:preparator
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/{{newUuid}}/proposed-vendor-issues
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# The work list across Tenders: the proposed issue is on it.
GET {{base_url}}/api/v1/work-lists/procurement?kind=proposed_issue
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
HTTP 200
[Asserts]
jsonpath "$.items[?(@.tender_id == '{{tender_id}}')].kind" == "proposed_issue"
jsonpath "$.items[?(@.tender_id == '{{tender_id}}')].document_version_id" == "{{add_version}}"
jsonpath "$.items[?(@.tender_id == '{{tender_id}}')].package_id" == "{{pkg}}"

GET {{base_url}}/api/v1/work-lists/procurement?kind=closing_package&horizon_hours=168
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
HTTP 200
[Asserts]
jsonpath "$.items[?(@.tender_id == '{{tender_id}}')]" not exists

# An Active Tender takes the Package's issue.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/acceptance
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{}
HTTP 200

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

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/invitations
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
[Options]
retry: 30
retry-interval: 1000
{"vendor_id": "{{vendor_alpha}}"}
HTTP 201
[Captures]
alpha: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/issue
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"record_version": 1, "channel": "portal", "sent_at": "{{received_at}}", "invitation_ids": ["{{alpha}}"]}
HTTP 201
[Asserts]
jsonpath "$.package.state" == "issued"

# The issued Package closes inside the horizon with one outstanding invitation.
GET {{base_url}}/api/v1/work-lists/procurement?kind=closing_package&horizon_hours=1
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
HTTP 200
[Asserts]
jsonpath "$.items[?(@.tender_id == '{{tender_id}}')].kind" == "closing_package"
jsonpath "$.items[?(@.tender_id == '{{tender_id}}')].package_id" == "{{pkg}}"
jsonpath "$.items[?(@.tender_id == '{{tender_id}}')].package_name" == "Civil works"
jsonpath "$.items[?(@.tender_id == '{{tender_id}}')].outstanding_count" == 1
jsonpath "$.items[?(@.tender_id == '{{tender_id}}')].round" == 1

# The default kind returns both: the closing Package, and the proposed issue
# that the enquiry (which names no addendum) leaves open.
GET {{base_url}}/api/v1/work-lists/procurement
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
HTTP 200
[Asserts]
jsonpath "$.items[?(@.tender_id == '{{tender_id}}' && @.kind == 'proposed_issue')].document_version_id" == "{{add_version}}"
jsonpath "$.items[?(@.tender_id == '{{tender_id}}' && @.kind == 'closing_package')].package_id" == "{{pkg}}"

# The addendum goes to the invited vendor: the pair is no longer proposed.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/packages/{{pkg}}/issue
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
Idempotency-Key: {{newUuid}}
{"record_version": 2, "channel": "portal", "sent_at": "{{received_at}}", "invitation_ids": ["{{alpha}}"], "about_document_version_id": "{{add_version}}"}
HTTP 201
[Asserts]
jsonpath "$.submission.kind" == "vendor_package"
jsonpath "$.package.issues" count == 2

GET {{base_url}}/api/v1/tenders/{{tender_id}}/proposed-vendor-issues
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
HTTP 200
[Asserts]
jsonpath "$.items" count == 0

# Refusals of the work list.
GET {{base_url}}/api/v1/work-lists/procurement
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-departments: {{dept_bd}}:preparator
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

GET {{base_url}}/api/v1/work-lists/procurement?kind=sleeping
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/work-lists/procurement?horizon_hours=0
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/work-lists/procurement?horizon_hours=169
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/work-lists/procurement?limit=51
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/work-lists/procurement?cursor=not-a-cursor
x-tenant-id: {{tenant}}
x-user-id: {{bd_user}}
x-departments: {{dept_procurement}}:preparator,{{dept_bd}}:preparator
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "INVALID_CURSOR"
