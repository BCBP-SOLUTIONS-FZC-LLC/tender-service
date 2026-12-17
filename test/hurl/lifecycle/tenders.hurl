# Tender filing, reads, edits, bid cost, classification and acceptance.
# POST /api/v1/tenders
# GET /api/v1/tenders
# GET /api/v1/tenders/{tender_id}
# PATCH /api/v1/tenders/{tender_id}
# PUT /api/v1/tenders/{tender_id}/bid-cost (standard categories; the tenant's own are in commercial/settings.hurl)
# PUT /api/v1/tenders/{tender_id}/classification
# POST /api/v1/tenders/{tender_id}/acceptance
# GET /api/v1/tenders:batch

# A filing needs a key.
POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"title": "No key"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

# A person with no role files nothing.
POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "No role"}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Bridge works", "bogus": 1}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

# Keys reused for replay checks are minted from a request id.
GET {{base_url}}/healthz
HTTP 200
[Captures]
filing_key: header "X-Request-Id"

GET {{base_url}}/healthz
HTTP 200
[Captures]
accept_key: header "X-Request-Id"

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{filing_key}}
{"title": "Bridge works {{newUuid}}", "client_reference": "ITT-7", "estimated_value": "125000.00", "estimated_value_currency": "AED", "win_probability_pct": 40, "sector": "roads", "region": "north"}
HTTP 201
[Captures]
tender_id: jsonpath "$.id"
title: jsonpath "$.title"
rv1: jsonpath "$.record_version"
[Asserts]
header "Location" == "/api/v1/tenders/{{tender_id}}"
jsonpath "$.state" == "received"
jsonpath "$.win_probability_pct" == 40
jsonpath "$.live_stages" count == 0

# The same key answers the same Tender; another body under it is refused.
POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{filing_key}}
{"title": "{{title}}", "client_reference": "ITT-7", "estimated_value": "125000.00", "estimated_value_currency": "AED", "win_probability_pct": 40, "sector": "roads", "region": "north"}
HTTP 201
[Asserts]
jsonpath "$.id" == "{{tender_id}}"

POST {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{filing_key}}
{"title": "Other"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REUSED"

GET {{base_url}}/api/v1/tenders/{{tender_id}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.id" == "{{tender_id}}"
jsonpath "$.client_reference" == "ITT-7"

GET {{base_url}}/api/v1/tenders/{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

GET {{base_url}}/api/v1/tenders/not-a-uuid
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 404
[Asserts]
jsonpath "$.errorCode" == "TENDER_NOT_FOUND"

# An edit names the version it read and changes only what it sends.
PATCH {{base_url}}/api/v1/tenders/{{tender_id}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"record_version": {{rv1}}, "title": "{{title}} phase 2", "sector": null, "win_probability_pct": 55}
HTTP 200
[Captures]
rv2: jsonpath "$.record_version"
[Asserts]
jsonpath "$.sector" == null
jsonpath "$.region" == "north"
jsonpath "$.win_probability_pct" == 55

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"record_version": {{rv1}}, "title": "Stale"}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "OPTIMISTIC_LOCK_CONFLICT"

PATCH {{base_url}}/api/v1/tenders/{{tender_id}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"title": "No version"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

# A key that is neither a standard category nor one of the tenant's, a key outside the key form, an amount of
# fifteen integer digits and a retired category held nowhere are refused, and nothing is written.
PUT {{base_url}}/api/v1/tenders/{{tender_id}}/bid-cost
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"record_version": {{rv2}}, "categories": {"travel": "1.00"}, "currency": "AED"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"
jsonpath "$.validationErrors[0].field" == "categories.travel"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/bid-cost
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"record_version": {{rv2}}, "categories": {"Travel": "1.00"}, "currency": "AED"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"
jsonpath "$.validationErrors[0].field" == "categories.Travel"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/bid-cost
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"record_version": {{rv2}}, "categories": {"bonds": "100000000000000"}, "currency": "AED"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"
jsonpath "$.validationErrors[0].field" == "categories.bonds"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/bid-cost
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"record_version": {{rv2}}, "hours": "120.5", "categories": {"staff_time": "7000.00", "consultants": "2000.00", "other": "0"}, "currency": "AED"}
HTTP 200
[Asserts]
jsonpath "$.bid_cost_hours" == "120.50"
jsonpath "$.bid_cost_amount" == "9000.00"
jsonpath "$.bid_cost_currency" == "AED"
jsonpath "$.categories.staff_time" == "7000.00"
jsonpath "$.categories.consultants" == "2000.00"
jsonpath "$.categories.other" == "0.00"
jsonpath "$.bid_cost_categories" count == 7
jsonpath "$.bid_cost_categories[0].key" == "staff_time"
jsonpath "$.bid_cost_categories[0].label" == null
jsonpath "$.bid_cost_categories[0].standard" == true
jsonpath "$.bid_cost_categories[0].required" == true
jsonpath "$.bid_cost_categories[3].key" == "bonds"
jsonpath "$.bid_cost_categories[3].required" == true
jsonpath "$.bid_cost_categories[4].key" == "materials"
jsonpath "$.bid_cost_categories[4].required" == false
jsonpath "$.bid_cost_categories[6].key" == "other"
jsonpath "$.bid_cost_categories[6].active" == true

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/bid-cost
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"hours": "1"}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/bid-cost
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"record_version": {{rv1}}}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "OPTIMISTIC_LOCK_CONFLICT"

# The list filters by title; a bad filter or cursor is refused.
GET {{base_url}}/api/v1/tenders
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
[Query]
q: {{title}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1
jsonpath "$.items[0].id" == "{{tender_id}}"

GET {{base_url}}/api/v1/tenders?limit=1
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 1

GET {{base_url}}/api/v1/tenders?state=pending
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/tenders?limit=0
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

GET {{base_url}}/api/v1/tenders?cursor=@@
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "INVALID_CURSOR"

GET {{base_url}}/api/v1/tenders?bd_owner_user_id={{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.items" count == 0

# Classification: refusals, then a Regime and Structure the profile lists.
PUT {{base_url}}/api/v1/tenders/{{tender_id}}/classification
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "CLASSIFICATION_EMPTY"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/classification
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"regime": "military"}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "PROFILE_CLASSIFICATION_UNKNOWN"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/classification
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"regime": "public", "extra": 1}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

PUT {{base_url}}/api/v1/tenders/{{tender_id}}/classification
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"regime": "public", "structure": "design_build", "note": "as the invitation says"}
HTTP 200
[Asserts]
jsonpath "$.regime" == "public"
jsonpath "$.structure" == "design_build"

# Acceptance: key required, role required, then accepted once.
POST {{base_url}}/api/v1/tenders/{{tender_id}}/acceptance
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "IDEMPOTENCY_KEY_REQUIRED"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/acceptance
x-tenant-id: {{tenant}}
x-user-id: {{plain_user}}
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/acceptance
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{accept_key}}
{"note": "within our scope"}
HTTP 200
[Asserts]
jsonpath "$.state" == "assessing"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/acceptance
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{accept_key}}
{"note": "within our scope"}
HTTP 200
[Asserts]
jsonpath "$.state" == "assessing"

POST {{base_url}}/api/v1/tenders/{{tender_id}}/acceptance
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "ACCEPTANCE_NOT_RECEIVED"

# The dashboard batch answers the visible Tenders once each and skips the rest.
GET {{base_url}}/api/v1/tenders:batch?ids={{tender_id}},{{tender_id}},not-a-uuid,{{newUuid}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.as_of" exists
jsonpath "$.items" count == 1
jsonpath "$.items[0].tender_id" == "{{tender_id}}"
jsonpath "$.items[0].state" == "assessing"
jsonpath "$.items[0].my_open_steps" count == 0

GET {{base_url}}/api/v1/tenders:batch
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"
