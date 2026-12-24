# Tenant settings, approval limits and the company's contract positions. The
# settings are tenant-wide, so this file works in a tenant of its own
# (settings_tenant of run.sh) and changes nothing other files read.
#
# GET   /api/v1/tenant-settings
# PATCH /api/v1/tenant-settings
# GET   /api/v1/approval-limits
# PUT   /api/v1/approval-limits
# GET   /api/v1/company-positions
# PUT   /api/v1/company-positions
# GET   /api/v1/exchange-rates
# PUT   /api/v1/exchange-rates
#
# The tenant's own bid cost categories, on a Tender of this tenant, and then the exchange rates come last, so the
# versions above stay as they are.

# The defaults, read by a Tenant Admin.
GET {{base_url}}/api/v1/tenant-settings
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.two_person_rule" == true
jsonpath "$.handover_hold_days" == 14
jsonpath "$.deleted_document_retention_days" == 30
jsonpath "$.record_retention_years" == 7
jsonpath "$.won_review_days" == 30
jsonpath "$.single_senior_approver" == false
jsonpath "$.returnables_hard_stop" == false
jsonpath "$.deadline_warning_days" count == 3
jsonpath "$.approval_limits" count == 6
jsonpath "$.approval_limits[0].decision_kind" == "bid"
jsonpath "$.approval_limits[0].min_value" == "5000000.00"
jsonpath "$.approval_limits[0].approver_role" == "director"
jsonpath "$.approval_limits[3].min_risk_score" == 60
jsonpath "$.approval_limits[3].approver_role" == "managing_director"
jsonpath "$.approval_limits[5].decision_kind" == "contract_acceptance"
jsonpath "$.contract_positions" count == 0
jsonpath "$.record_version" == 1

GET {{base_url}}/api/v1/tenant-settings
x-tenant-id: {{settings_tenant}}
x-user-id: {{plain_user}}
x-auth-time: {{newDate}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

PATCH {{base_url}}/api/v1/tenant-settings
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tenant_admin
x-auth-time: {{newDate}}
{"record_version": 1, "two_person_rule": false}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "SETTING_OUT_OF_RANGE"

PATCH {{base_url}}/api/v1/tenant-settings
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tenant_admin
x-auth-time: {{newDate}}
{"record_version": 1, "two_person_rule": false, "two_person_rule_off_reason": "the second reviewer is on leave", "handover_hold_days": 30, "deadline_warning_days": [30, 14], "single_senior_approver": true, "returnables_hard_stop": true}
HTTP 200
[Asserts]
jsonpath "$.single_senior_approver" == true
jsonpath "$.returnables_hard_stop" == true
jsonpath "$.two_person_rule" == false
jsonpath "$.two_person_rule_off_reason" == "the second reviewer is on leave"
jsonpath "$.handover_hold_days" == 30
jsonpath "$.deadline_warning_days[0]" == 30
jsonpath "$.deleted_document_retention_days" == 30
jsonpath "$.record_version" == 2

PATCH {{base_url}}/api/v1/tenant-settings
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tenant_admin
x-auth-time: {{newDate}}
{"record_version": 1, "won_review_days": 60}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "OPTIMISTIC_LOCK_CONFLICT"

PATCH {{base_url}}/api/v1/tenant-settings
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tenant_admin
x-auth-time: {{newDate}}
{"record_version": 2, "handover_hold_days": 0}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "SETTING_OUT_OF_RANGE"

PATCH {{base_url}}/api/v1/tenant-settings
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
{"record_version": 2, "won_review_days": 60}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

PATCH {{base_url}}/api/v1/tenant-settings
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tenant_admin
x-auth-time: {{newDate}}
{"won_review_days": 60}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

# Approval limits: read by a Tender Admin, replaced whole by a Tenant Admin.
GET {{base_url}}/api/v1/approval-limits
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.limits" count == 6
jsonpath "$.record_version" == 2
jsonpath "$.roles_checked" isBoolean
jsonpath "$.role_warnings" count == 0

GET {{base_url}}/api/v1/approval-limits
x-tenant-id: {{settings_tenant}}
x-user-id: {{eng_approver}}
x-departments: {{dept_contracts}}:approver
x-auth-time: {{newDate}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

PUT {{base_url}}/api/v1/approval-limits
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tenant_admin
x-auth-time: {{newDate}}
{"record_version": 2, "limits": [
  {"decision_kind": "bid", "min_value": "5000000.50", "approver_department_id": "{{dept_fin}}", "approver_role_level": "reviewer"},
  {"decision_kind": "price", "min_risk_score": 70.0, "approver_department_id": "{{dept_fin}}", "approver_role_level": "approver"}
]}
HTTP 200
[Asserts]
jsonpath "$.limits" count == 2
jsonpath "$.limits[0].approver_role_level" == "reviewer"
jsonpath "$.limits[1].approver_department_id" == "{{dept_fin}}"
jsonpath "$.record_version" == 3
jsonpath "$.roles_checked" == true
jsonpath "$.role_warnings" count == 0

GET {{base_url}}/api/v1/approval-limits
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.limits" count == 2

PUT {{base_url}}/api/v1/approval-limits
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tenant_admin
x-auth-time: {{newDate}}
{"record_version": 2, "limits": []}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "OPTIMISTIC_LOCK_CONFLICT"

PUT {{base_url}}/api/v1/approval-limits
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
{"record_version": 3, "limits": []}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

PUT {{base_url}}/api/v1/approval-limits
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tenant_admin
x-auth-time: {{newDate}}
{"record_version": 3, "limits": [{"decision_kind": "reject", "min_value": "1", "approver_role": "cfo"}]}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "APPROVAL_LIMIT_INVALID"

PUT {{base_url}}/api/v1/approval-limits
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tenant_admin
x-auth-time: {{newDate}}
{"record_version": 3, "limits": [{"decision_kind": "price", "min_value": "1", "approver_department_id": "{{dept_inactive}}", "approver_role_level": "approver"}]}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "APPROVAL_LIMIT_INVALID"

PUT {{base_url}}/api/v1/approval-limits
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tenant_admin
x-auth-time: {{newDate}}
{"record_version": 3}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"

PUT {{base_url}}/api/v1/approval-limits
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tenant_owner
x-auth-time: {{newDate}}
{"record_version": 3, "limits": []}
HTTP 200
[Asserts]
jsonpath "$.limits" count == 0
jsonpath "$.record_version" == 4

# Contract positions: read by a Contracts member, replaced by a Contracts approver.
GET {{base_url}}/api/v1/company-positions
x-tenant-id: {{settings_tenant}}
x-user-id: {{eng_reviewer}}
x-departments: {{dept_contracts}}:reviewer
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.positions" count == 0
jsonpath "$.record_version" == 4

GET {{base_url}}/api/v1/company-positions
x-tenant-id: {{settings_tenant}}
x-user-id: {{plain_user}}
x-auth-time: {{newDate}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

PUT {{base_url}}/api/v1/company-positions
x-tenant-id: {{settings_tenant}}
x-user-id: {{contracts_approver}}
x-departments: {{dept_contracts}}:approver
x-auth-time: {{newDate}}
{"record_version": 4, "positions": [
  {"field_key": "payment_days", "direction": "at_most", "accepted_bound": 60, "fallback_bound": 90, "unit": "days"},
  {"field_key": "warranty_months", "direction": "at_least", "accepted_bound": 24}
]}
HTTP 200
[Asserts]
jsonpath "$.positions" count == 2
jsonpath "$.positions[0].field_key" == "payment_days"
jsonpath "$.positions[0].fallback_bound" == 90
jsonpath "$.positions[0].unit" == "days"
jsonpath "$.positions[1].fallback_bound" not exists
jsonpath "$.record_version" == 5

GET {{base_url}}/api/v1/company-positions
x-tenant-id: {{settings_tenant}}
x-user-id: {{eng_reviewer}}
x-departments: {{dept_contracts}}:reviewer
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.positions" count == 2

PUT {{base_url}}/api/v1/company-positions
x-tenant-id: {{settings_tenant}}
x-user-id: {{contracts_approver}}
x-departments: {{dept_contracts}}:approver
x-auth-time: {{newDate}}
{"record_version": 4, "positions": []}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "OPTIMISTIC_LOCK_CONFLICT"

PUT {{base_url}}/api/v1/company-positions
x-tenant-id: {{settings_tenant}}
x-user-id: {{eng_reviewer}}
x-departments: {{dept_contracts}}:reviewer
x-auth-time: {{newDate}}
{"record_version": 5, "positions": []}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

PUT {{base_url}}/api/v1/company-positions
x-tenant-id: {{settings_tenant}}
x-user-id: {{contracts_approver}}
x-departments: {{dept_contracts}}:approver
x-auth-time: {{newDate}}
{"record_version": 5, "positions": [{"field_key": "liability_cap", "direction": "at_most", "accepted_bound": 1}]}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "CONTRACT_POSITION_INVALID"

PUT {{base_url}}/api/v1/company-positions
x-tenant-id: {{settings_tenant}}
x-user-id: {{contracts_approver}}
x-departments: {{dept_contracts}}:approver
x-auth-time: {{newDate}}
{"record_version": 5, "positions": [{"unit": "days"}]}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"
body contains "positions[0].field_key"

# The tenant's own bid cost categories: the whole ordered list, a stored key never left out, an equal list a no-op.
GET {{base_url}}/api/v1/tenant-settings
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.bid_cost_categories" count == 0
jsonpath "$.record_version" == 5
jsonpath "$.two_person_rule" == false

PATCH {{base_url}}/api/v1/tenant-settings
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tenant_admin
x-auth-time: {{newDate}}
{"record_version": 5, "bid_cost_categories": [{"key": "bonds", "label": "Bonds", "active": true}]}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "SETTING_OUT_OF_RANGE"
jsonpath "$.validationErrors[0].field" == "bid_cost_categories[0].key"

PATCH {{base_url}}/api/v1/tenant-settings
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tenant_admin
x-auth-time: {{newDate}}
{"record_version": 5, "bid_cost_categories": [{"key": "legal", "label": "Legal"}]}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "SETTING_OUT_OF_RANGE"
jsonpath "$.validationErrors[0].field" == "bid_cost_categories[0].active"

PATCH {{base_url}}/api/v1/tenant-settings
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tenant_admin
x-auth-time: {{newDate}}
{"record_version": 5, "bid_cost_categories": [{"key": "legal", "label": " Legal "  , "active": true}, {"key": "audit_fees", "label": "Audit fees", "active": true}]}
HTTP 200
[Asserts]
jsonpath "$.bid_cost_categories" count == 2
jsonpath "$.bid_cost_categories[0].key" == "legal"
jsonpath "$.bid_cost_categories[0].label" == "Legal"
jsonpath "$.bid_cost_categories[1].key" == "audit_fees"
jsonpath "$.record_version" == 6

PATCH {{base_url}}/api/v1/tenant-settings
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tenant_admin
x-auth-time: {{newDate}}
{"record_version": 6, "bid_cost_categories": [{"key": "legal", "label": "Legal", "active": true}, {"key": "audit_fees", "label": "Audit fees", "active": true}]}
HTTP 200
[Asserts]
jsonpath "$.record_version" == 6

PATCH {{base_url}}/api/v1/tenant-settings
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tenant_admin
x-auth-time: {{newDate}}
{"record_version": 6, "bid_cost_categories": [{"key": "legal", "label": "Legal", "active": true}]}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "SETTING_OUT_OF_RANGE"
jsonpath "$.validationErrors[0].field" == "bid_cost_categories"

PATCH {{base_url}}/api/v1/tenant-settings
x-tenant-id: {{settings_tenant}}
x-user-id: {{plain_user}}
x-auth-time: {{newDate}}
{"record_version": 6, "bid_cost_categories": []}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

# A Tender of this tenant holds the tenant's category; a retired one it holds can still change, one it does not hold cannot.
POST {{base_url}}/api/v1/tenders
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"title": "Bid cost categories"}
HTTP 201
[Captures]
cost_tender: jsonpath "$.id"
cost_rv: jsonpath "$.record_version"

PUT {{base_url}}/api/v1/tenders/{{cost_tender}}/bid-cost
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"record_version": {{cost_rv}}, "currency": "AED", "categories": {"legal": "12.50", "other": "1"}}
HTTP 200
[Asserts]
jsonpath "$.categories.legal" == "12.50"
jsonpath "$.bid_cost_amount" == "13.50"
jsonpath "$.bid_cost_categories" count == 9
jsonpath "$.bid_cost_categories[7].key" == "legal"
jsonpath "$.bid_cost_categories[7].label" == "Legal"
jsonpath "$.bid_cost_categories[7].standard" == false
jsonpath "$.bid_cost_categories[7].active" == true
[Captures]
cost_rv: jsonpath "$.record_version"

PATCH {{base_url}}/api/v1/tenant-settings
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tenant_admin
x-auth-time: {{newDate}}
{"record_version": 6, "bid_cost_categories": [{"key": "legal", "label": "Law", "active": false}, {"key": "audit_fees", "label": "Audit fees", "active": false}]}
HTTP 200
[Asserts]
jsonpath "$.bid_cost_categories[0].active" == false
jsonpath "$.record_version" == 7

GET {{base_url}}/api/v1/tenders/{{cost_tender}}
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.bid_cost_categories" count == 8
jsonpath "$.bid_cost_categories[7].key" == "legal"
jsonpath "$.bid_cost_categories[7].label" == "Law"
jsonpath "$.bid_cost_categories[7].active" == false

PUT {{base_url}}/api/v1/tenders/{{cost_tender}}/bid-cost
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"record_version": {{cost_rv}}, "currency": "AED", "categories": {"audit_fees": "1"}}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"
jsonpath "$.validationErrors[0].field" == "categories.audit_fees"

PUT {{base_url}}/api/v1/tenders/{{cost_tender}}/bid-cost
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"record_version": {{cost_rv}}, "currency": "AED", "categories": {"legal": "20.00"}}
HTTP 200
[Asserts]
jsonpath "$.categories.legal" == "20.00"
jsonpath "$.bid_cost_amount" == "21.00"

# Exchange rates: refused without a base currency, replaced whole by a Tenant Admin, emptied with the base currency.
PUT {{base_url}}/api/v1/exchange-rates
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tenant_admin
x-auth-time: {{newDate}}
{"record_version": 7, "rates": [{"currency": "INR", "rate": "0.0441", "as_of": "2026-12-01", "source": "Finance"}]}
HTTP 422
[Asserts]
jsonpath "$.errorCode" == "EXCHANGE_RATE_INVALID"
jsonpath "$.validationErrors[0].field" == "base_currency"

PATCH {{base_url}}/api/v1/tenant-settings
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tenant_admin
x-auth-time: {{newDate}}
{"record_version": 7, "base_currency": "AED"}
HTTP 200
[Asserts]
jsonpath "$.record_version" == 8

PUT {{base_url}}/api/v1/exchange-rates
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tenant_admin
x-auth-time: {{newDate}}
{"record_version": 8, "rates": [{"currency": "INR", "rate": "0.0441", "as_of": "2026-12-01", "source": "Finance"}]}
HTTP 200
[Asserts]
jsonpath "$.rates" count == 1
jsonpath "$.rates[0].rate" == "0.0441"
jsonpath "$.record_version" == 9

PUT {{base_url}}/api/v1/exchange-rates
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tenant_admin
x-auth-time: {{newDate}}
{"record_version": 8, "rates": []}
HTTP 409
[Asserts]
jsonpath "$.errorCode" == "OPTIMISTIC_LOCK_CONFLICT"

PUT {{base_url}}/api/v1/exchange-rates
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tenant_admin
x-auth-time: {{newDate}}
{"record_version": 9, "rates": [{"currency": "INR", "rate": "0.0441"}]}
HTTP 400
[Asserts]
jsonpath "$.errorCode" == "VALIDATION_FAILED"
body contains "rates[0].source"

PUT {{base_url}}/api/v1/exchange-rates
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
{"record_version": 9, "rates": []}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"

PATCH {{base_url}}/api/v1/tenant-settings
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tenant_admin
x-auth-time: {{newDate}}
{"record_version": 9, "base_currency": "SAR"}
HTTP 200

GET {{base_url}}/api/v1/exchange-rates
x-tenant-id: {{settings_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin
x-auth-time: {{newDate}}
HTTP 200
[Asserts]
jsonpath "$.base_currency" == "SAR"
jsonpath "$.rates" count == 0

GET {{base_url}}/api/v1/exchange-rates
x-tenant-id: {{settings_tenant}}
x-user-id: {{plain_user}}
x-auth-time: {{newDate}}
HTTP 403
[Asserts]
jsonpath "$.errorCode" == "ROLE_INSUFFICIENT"
