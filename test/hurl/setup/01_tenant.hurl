# The run's tenants: their transit keys in OpenBao (the erasure key encrypts a
# Tender's fields, the sealing key signs sealed decisions) and their workflow
# bindings. Fresh tenants per run keep every count and list to this run.

POST {{openbao_url}}/v1/transit/keys/tender-erasure-{{tenant}}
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
x-auth-time: {{auth_time}}
{"stage_type": "bid_preparation"}
HTTP 200
[Asserts]
jsonpath "$.workflow_id" == "{{wf_published}}"
jsonpath "$.stage_type" == "bid_preparation"

# The steps tenant binds the workflow whose instances hold an open step, which
# the stubs hand to the step holder (lifecycle/steps.hurl).
POST {{openbao_url}}/v1/transit/keys/tender-erasure-{{steps_tenant}}
X-Vault-Token: {{openbao_token}}
{"type": "aes256-gcm96", "derived": true}
HTTP 200

PUT {{base_url}}/api/v1/stage-bindings/{{wf_steps}}
x-tenant-id: {{steps_tenant}}
x-user-id: {{admin_user}}
x-tenant-roles: tender_admin,tenant_admin
x-auth-time: {{auth_time}}
{"stage_type": "bid_preparation"}
HTTP 200
