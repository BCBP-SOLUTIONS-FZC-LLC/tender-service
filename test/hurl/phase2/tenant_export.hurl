# The export of a departing tenant: the interface routes, the download by the
# emailed link and the link the Notification dispatcher fetches.
# Release phase 2: run.sh globs this folder, as DeployedPhase is 2.
#
# GET  /api/v1/tenant-export
# GET  /api/v1/tenant-export/parts/{part_name}/content
# POST /api/v1/public/tenant-exports/{export_id}/parts/{part_name}/content
# POST /api/v1/internal/tenants/{tenant_id}/tenant-exports/{export_id}/link
#
# A tenant export exists only after the departure job has built it, and the
# blackbox stack runs no reconciler, so none of these routes can reach its 2xx
# answer here. The tenant of this run has no departure record, which is the
# state every refusal below reads. The main paths (the listing, the part
# stream with and without a Range, the link and its replay, the download by
# token) are covered by the end-to-end and database suites (LLD section 19.6).
#
# The public download's 429 is not driven: the limit counts per minute, so a
# run that crosses a minute boundary would pass or fail by the clock.

# A Tenant Admin finds no export; a plain member has no standing.
GET {{base_url}}/api/v1/tenant-export
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENANT_EXPORT_NOT_FOUND"

GET {{base_url}}/api/v1/tenant-export
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

GET {{base_url}}/api/v1/tenant-export/parts/part-0001.zip/content
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENANT_EXPORT_NOT_FOUND"

GET {{base_url}}/api/v1/tenant-export/parts/part-0001.zip/content
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
Range: bytes=0-99
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENANT_EXPORT_NOT_FOUND"

GET {{base_url}}/api/v1/tenant-export/parts/part-0001.zip/content
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

# The download by link needs no session. A token that is not 43 base64url
# characters is a shape error; a well-formed token for an unknown export is
# not found, and so is the same token against another export.
POST {{base_url}}/api/v1/public/tenant-exports/{{newUuid}}/parts/part-0001.zip/content
{"token": "short"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/public/tenant-exports/{{newUuid}}/parts/part-0001.zip/content
{}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

POST {{base_url}}/api/v1/public/tenant-exports/{{newUuid}}/parts/part-0001.zip/content
{"token": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENANT_EXPORT_NOT_FOUND"

POST {{base_url}}/api/v1/public/tenant-exports/{{newUuid}}/parts/manifest.json/content
Range: bytes=0-9
{"token": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENANT_EXPORT_NOT_FOUND"

# The link, as the Notification dispatcher calls it. No export is ready, with or
# without a key.
POST {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenant-exports/{{newUuid}}/link
x-tenant-id: {{tenant}}
x-user-id: notification-system
x-tenant-roles: notification-system
x-forwarded-client-cert: {{xfcc_notification_dispatcher}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENANT_EXPORT_NOT_FOUND"

POST {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenant-exports/{{newUuid}}/link
x-tenant-id: {{tenant}}
x-user-id: notification-system
x-tenant-roles: notification-system
x-forwarded-client-cert: {{xfcc_notification_dispatcher}}
Idempotency-Key: link-{{newUuid}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENANT_EXPORT_NOT_FOUND"

# Another workload, a missing certificate, a person, a missing role and a path
# tenant that differs are refused.
POST {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenant-exports/{{newUuid}}/link
x-tenant-id: {{tenant}}
x-user-id: notification-system
x-tenant-roles: notification-system
x-forwarded-client-cert: {{xfcc_operator}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "CALLER_NOT_ADMITTED"

POST {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenant-exports/{{newUuid}}/link
x-tenant-id: {{tenant}}
x-user-id: notification-system
x-tenant-roles: notification-system
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "CALLER_NOT_ADMITTED"

POST {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenant-exports/{{newUuid}}/link
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-forwarded-client-cert: {{xfcc_notification_dispatcher}}
HTTP 401
[Asserts]
jsonpath "$.errorCode" == "IDENTITY_MISSING"

POST {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenant-exports/{{newUuid}}/link
x-tenant-id: {{tenant}}
x-user-id: notification-system
x-tenant-roles: tender_admin
x-forwarded-client-cert: {{xfcc_notification_dispatcher}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/internal/tenants/{{other_tenant}}/tenant-exports/{{newUuid}}/link
x-tenant-id: {{tenant}}
x-user-id: notification-system
x-tenant-roles: notification-system
x-forwarded-client-cert: {{xfcc_notification_dispatcher}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "TENANT_PATH_MISMATCH"
