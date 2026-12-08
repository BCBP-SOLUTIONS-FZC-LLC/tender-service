# The notification-context read, called by the Notification Service's mesh workloads as the notification system user.
# GET /api/v1/internal/tenants/{tenant_id}/tenders/{tender_id}/notification-context

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Bridge works"}
HTTP 201
[Captures]
tender_id: jsonpath "$.id"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/acceptance
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{}
HTTP 200

# An unrestricted Tender shows its details to both Notification workloads, with or without a person.
GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenders/{{tender_id}}/notification-context
x-tenant-id: {{tenant}}
x-user-id: notification-system
x-tenant-roles: notification-system
x-forwarded-client-cert: {{xfcc_notification_router}}
HTTP 200
[Asserts]
jsonpath "$.tender_id" == "{{tender_id}}"
jsonpath "$.state" == "assessing"
jsonpath "$.restricted" == false
jsonpath "$.deep_link_path" == "/tenders/{{tender_id}}"
jsonpath "$.details_withheld" == false
jsonpath "$.title" == "Bridge works"

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenders/{{tender_id}}/notification-context?user_id={{plain_user}}
x-tenant-id: {{tenant}}
x-user-id: notification-system
x-tenant-roles: notification-system
x-forwarded-client-cert: {{xfcc_notification_dispatcher}}
HTTP 200
[Asserts]
jsonpath "$.details_withheld" == false
jsonpath "$.title" == "Bridge works"

# An unknown Tender and a Tender id that is not a UUID are not found.
GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenders/{{newUuid}}/notification-context
x-tenant-id: {{tenant}}
x-user-id: notification-system
x-tenant-roles: notification-system
x-forwarded-client-cert: {{xfcc_notification_router}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenders/not-a-uuid/notification-context
x-tenant-id: {{tenant}}
x-user-id: notification-system
x-tenant-roles: notification-system
x-forwarded-client-cert: {{xfcc_notification_router}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# A restricted Tender shows its details to a person with a view grant, and withholds them from anyone else.
PUT {{base_url}}/api/v1/tenders/{{tender_id}}/restriction
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"retained_grants": []}
HTTP 200
[Asserts]
jsonpath "$.tender.restricted" == true

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenders/{{tender_id}}/notification-context?user_id={{grant_view_user}}
x-tenant-id: {{tenant}}
x-user-id: notification-system
x-tenant-roles: notification-system
x-forwarded-client-cert: {{xfcc_notification_router}}
HTTP 200
[Asserts]
jsonpath "$.restricted" == true
jsonpath "$.details_withheld" == false
jsonpath "$.title" == "Bridge works"

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenders/{{tender_id}}/notification-context?user_id={{plain_user}}
x-tenant-id: {{tenant}}
x-user-id: notification-system
x-tenant-roles: notification-system
x-forwarded-client-cert: {{xfcc_notification_router}}
HTTP 200
[Asserts]
jsonpath "$.restricted" == true
jsonpath "$.details_withheld" == true
jsonpath "$.deep_link_path" == "/tenders/{{tender_id}}"
jsonpath "$.title" == null
jsonpath "$.client_name" == null

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenders/{{tender_id}}/notification-context
x-tenant-id: {{tenant}}
x-user-id: notification-system
x-tenant-roles: notification-system
x-forwarded-client-cert: {{xfcc_notification_router}}
HTTP 200
[Asserts]
jsonpath "$.details_withheld" == true
jsonpath "$.title" == null
jsonpath "$.client_name" == null

# The grant check of an unavailable Tender ACL Service is a 503. The mapping is keyed by this file's Tender and is removed after.
POST {{wiremock_url}}/__admin/mappings
{
  "priority": 1,
  "request": { "method": "GET", "urlPath": "/tender-acl/internal/tenants/{{tenant}}/tenders/{{tender_id}}/acl/{{scoped_grantee}}" },
  "response": { "status": 503, "headers": { "Content-Type": "application/json" }, "jsonBody": {} }
}
HTTP 201
[Captures]
unavailable_mapping: jsonpath "$.id"

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenders/{{tender_id}}/notification-context?user_id={{scoped_grantee}}
x-tenant-id: {{tenant}}
x-user-id: notification-system
x-tenant-roles: notification-system
x-forwarded-client-cert: {{xfcc_notification_router}}
HTTP 503
[Asserts]
jsonpath "$.errorCode" == "TENDER_ACL_UNAVAILABLE"

DELETE {{wiremock_url}}/__admin/mappings/{{unavailable_mapping}}
HTTP 200

# Another workload, the iam-system user, a path tenant that differs and a missing role are refused.
GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenders/{{tender_id}}/notification-context
x-tenant-id: {{tenant}}
x-user-id: notification-system
x-tenant-roles: notification-system
x-forwarded-client-cert: {{xfcc_delegation}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "CALLER_NOT_ADMITTED"

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenders/{{tender_id}}/notification-context
x-tenant-id: {{tenant}}
x-user-id: iam-system
x-tenant-roles: iam-system
x-forwarded-client-cert: {{xfcc_notification_router}}
HTTP 401
[Asserts]
jsonpath "$.errorCode" == "IDENTITY_MISSING"

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenders/{{tender_id}}/notification-context
x-tenant-id: {{other_tenant}}
x-user-id: notification-system
x-tenant-roles: notification-system
x-forwarded-client-cert: {{xfcc_notification_router}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "TENANT_PATH_MISMATCH"

GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenders/{{tender_id}}/notification-context
x-tenant-id: {{tenant}}
x-user-id: notification-system
x-tenant-roles: tender_admin
x-forwarded-client-cert: {{xfcc_notification_router}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

# The exists route stays iam-system only.
GET {{base_url}}/api/v1/internal/tenants/{{tenant}}/tenders/{{tender_id}}/exists
x-tenant-id: {{tenant}}
x-user-id: notification-system
x-tenant-roles: notification-system
x-forwarded-client-cert: {{xfcc_delegation}}
HTTP 401
[Asserts]
jsonpath "$.errorCode" == "IDENTITY_MISSING"
