# Authoring: a person's drafting preferences and the Tender Admin's addendum
# review queue. The queue fills from extraction results the blackbox stack does
# not produce, so it is read empty here.
#
# GET    /api/v1/drafting-preferences
# PUT    /api/v1/drafting-preferences/{capability}
# DELETE /api/v1/drafting-preferences/{capability}
# GET    /api/v1/addendum-reviews

PUT {{base_url}}/api/v1/drafting-preferences/offer_db
x-tenant-id: {{tenant}}
x-user-id: {{eng_preparator}}
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
{"automation": true}
HTTP 200
[Asserts]
jsonpath "$.capability" == "offer_db"
jsonpath "$.automation" == true
jsonpath "$.updated_at" isString

PUT {{base_url}}/api/v1/drafting-preferences/offer_db
x-tenant-id: {{tenant}}
x-user-id: {{eng_preparator}}
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
{"automation": false}
HTTP 200
[Asserts]
jsonpath "$.automation" == false

PUT {{base_url}}/api/v1/drafting-preferences/risk
x-tenant-id: {{tenant}}
x-user-id: {{eng_preparator}}
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
{"automation": true}
HTTP 200

PUT {{base_url}}/api/v1/drafting-preferences/offer_db
x-tenant-id: {{tenant}}
x-user-id: {{eng_reviewer}}
x-departments: {{dept_eng}}:reviewer
x-auth-time: {{auth_time}}
{"automation": true}
HTTP 200

PUT {{base_url}}/api/v1/drafting-preferences/offer_db
x-tenant-id: {{tenant}}
x-user-id: {{eng_preparator}}
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
{"automation": "yes"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/drafting-preferences
x-tenant-id: {{tenant}}
x-user-id: {{eng_preparator}}
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 2

GET {{base_url}}/api/v1/drafting-preferences?capability=risk
x-tenant-id: {{tenant}}
x-user-id: {{eng_preparator}}
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].capability" == "risk"

GET {{base_url}}/api/v1/drafting-preferences?limit=1
x-tenant-id: {{tenant}}
x-user-id: {{eng_preparator}}
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.next_cursor" isString
[Captures]
next: jsonpath "$.next_cursor"
first: jsonpath "$.items[0].capability"

GET {{base_url}}/api/v1/drafting-preferences
x-tenant-id: {{tenant}}
x-user-id: {{eng_preparator}}
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
[Query]
limit: 1
cursor: {{next}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].capability" != "{{first}}"

GET {{base_url}}/api/v1/drafting-preferences?limit=0
x-tenant-id: {{tenant}}
x-user-id: {{eng_preparator}}
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

DELETE {{base_url}}/api/v1/drafting-preferences/offer_db
x-tenant-id: {{tenant}}
x-user-id: {{eng_preparator}}
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
HTTP 204

DELETE {{base_url}}/api/v1/drafting-preferences/offer_db
x-tenant-id: {{tenant}}
x-user-id: {{eng_preparator}}
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "PREFERENCE_NOT_FOUND"

# Another person's row stays.
GET {{base_url}}/api/v1/drafting-preferences
x-tenant-id: {{tenant}}
x-user-id: {{eng_reviewer}}
x-departments: {{dept_eng}}:reviewer
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1

# The addendum review queue is for a Tender Admin.
GET {{base_url}}/api/v1/addendum-reviews
x-tenant-id: {{tenant}}
x-user-id: {{eng_preparator}}
x-departments: {{dept_eng}}:preparator
x-auth-time: {{auth_time}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

GET {{base_url}}/api/v1/addendum-reviews?tender_id={{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 0

GET {{base_url}}/api/v1/addendum-reviews?cursor=@@
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "INVALID_CURSOR"

GET {{base_url}}/api/v1/addendum-reviews?tender_id=x
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"
