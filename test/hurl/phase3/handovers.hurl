# Mail handovers: the intake's upload slots and delivery, the held list and detail,
# the decisions, the reopening of an expired handover and the three link routes.
# Release phase 3: run.sh globs this folder.
#
# POST /api/v1/internal/tenants/{tenant_id}/document-upload-slots
# POST /api/v1/internal/tenants/{tenant_id}/document-handovers
# GET  /api/v1/handovers
# GET  /api/v1/handovers/{handover_id}
# POST /api/v1/handovers/{handover_id}/match
# POST /api/v1/handovers/{handover_id}/reopen
# POST /api/v1/handovers/{handover_id}/links/{link_no}/upload-urls
# POST /api/v1/handovers/{handover_id}/links/{link_no}/files
# PUT  /api/v1/handovers/{handover_id}/links/{link_no}/state
#
# No client of the tenant has a contact with the sender (the company-records stub),
# so every delivery here is held. A known contact and the expiry are covered by
# test/postgres and test/e2e.

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Mail handover works"}
HTTP 201
[Captures]
tender_id: jsonpath "$.id"

# The intake asks for a slot and puts the attachment there.
POST {{base_url}}/api/v1/internal/tenants/{{tenant}}/document-upload-slots
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: {{xfcc_mail_intake}}
{"files": [{"client_file_id": "boq.pdf", "name": "boq.pdf", "size_bytes": 23, "media_type": "application/pdf", "sha256": "6c7885edcfd3e3072e1ec58910d8f31047a14bb3b1e7b3058096ba084071188e"}]}
HTTP 200
[Asserts]
jsonpath "$.slots" count == 1
jsonpath "$.slots[0].client_file_id" == "boq.pdf"
jsonpath "$.slots[0].expires_at" isIsoDate
[Captures]
boq_url: jsonpath "$.slots[0].put_url"
boq_upload: jsonpath "$.slots[0].upload_id"

PUT {{boq_url}}
X-Amz-Checksum-Sha256: bHiF7c/T4wcuHsWJENjzEEehS7Ox57MFgJa6CEBxGI4=
x-amz-tagging: recorded=false
`mail bill of quantities`
HTTP 200

# Only the mail intake delivers.
POST {{base_url}}/api/v1/internal/tenants/{{tenant}}/document-handovers
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: {{xfcc_operator}}
{}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "CALLER_NOT_ADMITTED"

POST {{base_url}}/api/v1/internal/tenants/{{tenant}}/document-handovers
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: {{xfcc_mail_intake}}
{"message_ref": "hurl-incomplete"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

# An attachment that was never put is refused with the whole handover.
POST {{base_url}}/api/v1/internal/tenants/{{tenant}}/document-handovers
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: {{xfcc_mail_intake}}
{"message_ref": "hurl-missing-file", "received_at": "2026-05-01T09:00:00Z", "sender": "buyer@example.com", "sender_check": "passed",
 "subject": "Enquiry", "message_text": "Please bid", "text_truncated": false, "unreadable": false, "mail_kind": "new_enquiry", "mail_kind_source": "rule",
 "attachments": [{"upload_id": "{{newUuid}}", "name": "x.pdf", "size_bytes": 5, "media_type": "application/pdf", "sha256": "2e340e31c841f03dd92a672783f7398ea645d929b0d41e2ca8a4b174002c7ab5", "mail_path": []}],
 "left_out": [], "left_out_more_count": 0, "links": [], "links_more_count": 0}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "HANDOVER_SOURCE_INVALID"

# A mail of an unknown sender is held, with its attachment and two links to download.
POST {{base_url}}/api/v1/internal/tenants/{{tenant}}/document-handovers
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: {{xfcc_mail_intake}}
{"message_ref": "hurl-held", "received_at": "2026-05-01T09:00:00Z", "sender": "buyer@example.com", "sender_check": "passed",
 "subject": "Harbour enquiry", "message_text": "Please bid", "text_truncated": false, "unreadable": false, "mail_kind": "new_enquiry", "mail_kind_source": "rule",
 "attachments": [{"upload_id": "{{boq_upload}}", "name": "boq.pdf", "size_bytes": 23, "media_type": "application/pdf", "sha256": "6c7885edcfd3e3072e1ec58910d8f31047a14bb3b1e7b3058096ba084071188e", "mail_path": []}],
 "left_out": [{"name": "setup.exe", "reason": "type_not_allowed"}], "left_out_more_count": 0,
 "links": [
   {"url": "https://files.example.com/a", "text": "Drawings", "result": "needs_download", "reason": "folder"},
   {"url": "https://files.example.com/b", "text": "Terms", "result": "needs_download", "reason": "no_access"}
 ], "links_more_count": 0}
HTTP 201
[Asserts]
jsonpath "$.state" == "held"
jsonpath "$.duplicate" == false
jsonpath "$.tender_id" == null
[Captures]
held_id: jsonpath "$.handover_id"

# The same message again answers the stored state.
POST {{base_url}}/api/v1/internal/tenants/{{tenant}}/document-handovers
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: {{xfcc_mail_intake}}
{"message_ref": "hurl-held", "received_at": "2026-05-01T09:00:00Z", "sender": "buyer@example.com", "sender_check": "passed",
 "subject": "Harbour enquiry", "message_text": "Please bid", "text_truncated": false, "unreadable": false, "mail_kind": "new_enquiry", "mail_kind_source": "rule",
 "attachments": [], "left_out": [], "left_out_more_count": 0, "links": [], "links_more_count": 0}
HTTP 200
[Asserts]
jsonpath "$.handover_id" == {{held_id}}
jsonpath "$.duplicate" == true

GET {{base_url}}/api/v1/handovers
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items[?(@.id == '{{held_id}}')]" exists

GET {{base_url}}/api/v1/handovers?status=rejected
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/handovers/{{held_id}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.message_text" == "Please bid"
jsonpath "$.attachments" count == 1

GET {{base_url}}/api/v1/handovers/{{held_id}}
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-auth-time: {{newDate}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

# A link a person downloads: a slot, the bytes, the confirmation.
POST {{base_url}}/api/v1/handovers/{{held_id}}/links/1/upload-urls
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"files": [{"client_file_id": "drawings.pdf", "name": "drawings.pdf", "size_bytes": 23, "media_type": "application/pdf", "sha256": "b4206117c9f6f1864a946236f3c88d483ff953e6f3f8ce7ed39e7edd00e2b8fc"}]}
HTTP 200
[Captures]
link_url: jsonpath "$.slots[0].put_url"
link_upload: jsonpath "$.slots[0].upload_id"

PUT {{link_url}}
X-Amz-Checksum-Sha256: tCBhF8n28YZKlGI288iNSD/5U+bz+M5+055+3QDiuPw=
x-amz-tagging: recorded=false
`file from the mail link`
HTTP 200

POST {{base_url}}/api/v1/handovers/{{held_id}}/links/1/files
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"items": [{"upload_id": "{{link_upload}}", "name": "drawings.pdf", "size_bytes": 23, "media_type": "application/pdf", "sha256": "b4206117c9f6f1864a946236f3c88d483ff953e6f3f8ce7ed39e7edd00e2b8fc"}]}
HTTP 201
[Asserts]
jsonpath "$.versions" count == 1
jsonpath "$.link.state" == "uploaded"

PUT {{base_url}}/api/v1/handovers/{{held_id}}/links/2/state
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"state": "not_needed"}
HTTP 200
[Asserts]
jsonpath "$.state" == "not_needed"

PUT {{base_url}}/api/v1/handovers/{{held_id}}/links/9/state
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"state": "not_needed"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "HANDOVER_LINK_NOT_FOUND"

# A held handover has not expired, so it cannot be reopened.
POST {{base_url}}/api/v1/handovers/{{held_id}}/reopen
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "HANDOVER_REOPEN_REFUSED"

POST {{base_url}}/api/v1/handovers/{{held_id}}/match
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"decision": "file"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/handovers/{{held_id}}/match
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"decision": "attach", "tender_id": "{{tender_id}}"}
HTTP 200
[Asserts]
jsonpath "$.tender_id" == {{tender_id}}
jsonpath "$.versions_filed" == 2

POST {{base_url}}/api/v1/handovers/{{held_id}}/match
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"decision": "reject"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "HANDOVER_NOT_HELD"

GET {{base_url}}/api/v1/handovers/01890000-0000-7000-8000-000000000000
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "HANDOVER_NOT_FOUND"
