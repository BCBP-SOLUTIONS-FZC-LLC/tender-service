# The run's tenants: their transit keys in OpenBao (the erasure key encrypts a
# Tender's fields, the document key wraps the data keys of stored objects, the
# sealing key signs sealed decisions) and their workflow bindings. Fresh
# tenants per run keep every count and list to this run.

POST {{openbao_url}}/v1/transit/keys/tender-erasure-{{tenant}}
X-Vault-Token: {{openbao_token}}
{"type": "aes256-gcm96", "derived": true}
HTTP 200

POST {{openbao_url}}/v1/transit/keys/tender-document-{{tenant}}
X-Vault-Token: {{openbao_token}}
{"type": "aes256-gcm96", "derived": true}
HTTP 200

POST {{openbao_url}}/v1/transit/keys/tender-sealing-{{tenant}}
X-Vault-Token: {{openbao_token}}
{"type": "ecdsa-p256"}
HTTP 200

# Bid-preparation Stages start the published workflow. A tenant binds one
# workflow per Stage type.
PUT {{base_url}}/api/v1/stage-bindings/{{wf_published}}
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"stage_type": "bid_preparation"}
HTTP 200
[Asserts]
jsonpath "$.workflow_id" == "{{wf_published}}"
jsonpath "$.stage_type" == "bid_preparation"

# A new tenant has six default approval limits in a base currency it has not
# set, so its bids would answer 422 CURRENCY_RATE_UNAVAILABLE (LLD §7.6.14
# step 1). The run's main tenant clears them, so its decisions need only the
# approvals each file sets; commercial/settings.hurl reads the defaults on its
# own tenant.
GET {{base_url}}/api/v1/approval-limits
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
HTTP 200
[Asserts]
jsonpath "$.limits" count == 6
jsonpath "$.record_version" == 1

PUT {{base_url}}/api/v1/approval-limits
x-tenant-id: {{tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
Idempotency-Key: {{newUuid}}
{"record_version": 1, "limits": []}
HTTP 200
[Asserts]
jsonpath "$.limits" count == 0

# The steps tenant binds the workflow whose instances hold an open step, which
# the stubs hand to the step holder (lifecycle/steps.hurl).
POST {{openbao_url}}/v1/transit/keys/tender-erasure-{{steps_tenant}}
X-Vault-Token: {{openbao_token}}
{"type": "aes256-gcm96", "derived": true}
HTTP 200

POST {{openbao_url}}/v1/transit/keys/tender-document-{{steps_tenant}}
X-Vault-Token: {{openbao_token}}
{"type": "aes256-gcm96", "derived": true}
HTTP 200

PUT {{base_url}}/api/v1/stage-bindings/{{wf_steps}}
x-tenant-id: {{steps_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{newDate}}
{"stage_type": "bid_preparation"}
HTTP 200
