//go:build e2e

package e2e_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCommercialComplianceAndSettingsThroughTheRunningServer records a compliance matrix item on an accepted Tender,
// corrects it, withdraws and restores it, then changes the tenant's settings and replaces its approval limits against
// the departments the organisation service lists.
func TestCommercialComplianceAndSettingsThroughTheRunningServer(t *testing.T) {
	t.Parallel()
	tn := e2eNewTenant(t, e2eProfile)
	tender := tn.accepted("Hospital extension")
	items := "/api/v1/tenders/" + tender + "/compliance-items"

	created := tn.keyed(tn.admin, http.MethodPost, items, map[string]any{
		"from_contract_review": false, "statement": "complies", "requirement": "Warranty of ten years",
	}).ok(t, http.StatusCreated).JSON(t)
	id := created["id"].(string)
	assert.EqualValues(t, 1, created["record_version"])
	updated := tn.call(tn.admin, http.MethodPatch, items+"/"+id, map[string]any{
		"record_version": created["record_version"], "statement": "clarifies", "company_statement": "Ten years on structure only",
	}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "clarifies", updated["statement"])
	assert.Equal(t, "Warranty of ten years", updated["requirement"], "the stored wording decrypts")
	gone := tn.call(tn.admin, http.MethodPost, items+"/"+id+"/withdraw", map[string]any{"record_version": updated["record_version"]}).
		ok(t, http.StatusOK).JSON(t)
	assert.NotNil(t, gone["withdrawn_at"])
	assert.Empty(t, tn.call(tn.admin, http.MethodGet, items, nil).ok(t, http.StatusOK).Items(t), "a withdrawn item is hidden")
	back := tn.call(tn.admin, http.MethodPost, items+"/"+id+"/restore", map[string]any{"record_version": gone["record_version"]}).
		ok(t, http.StatusOK).JSON(t)
	assert.Nil(t, back["withdrawn_at"])
	list := tn.call(tn.admin, http.MethodGet, items, nil).ok(t, http.StatusOK).Items(t)
	require.Len(t, list, 1)
	assert.Equal(t, "Ten years on structure only", list[0]["company_statement"])

	settings := tn.call(tn.admin, http.MethodGet, "/api/v1/tenant-settings", nil).ok(t, http.StatusOK).JSON(t)
	changed := tn.call(tn.admin, http.MethodPatch, "/api/v1/tenant-settings", map[string]any{
		"record_version": settings["record_version"], "won_review_days": 60,
	}).ok(t, http.StatusOK).JSON(t)
	assert.EqualValues(t, 60, changed["won_review_days"])
	limits := tn.call(tn.admin, http.MethodGet, "/api/v1/approval-limits", nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, true, limits["roles_checked"], "the defaults' roles are compared with the Catalog")
	assert.Equal(t, []any{}, limits["role_warnings"])
	tn.call(tn.admin, http.MethodPut, "/api/v1/approval-limits", map[string]any{
		"record_version": limits["record_version"], "limits": []any{map[string]any{
			"decision_kind": "bid", "min_value": "1", "approver_role": "former_head",
		}},
	}).refused(t, http.StatusUnprocessableEntity, "APPROVAL_LIMIT_INVALID")
	put := tn.call(tn.admin, http.MethodPut, "/api/v1/approval-limits", map[string]any{
		"record_version": limits["record_version"], "limits": []any{map[string]any{
			"decision_kind": "price", "min_value": "1000000", "approver_department_id": e2eFinDept, "approver_role_level": "approver",
		}, map[string]any{"decision_kind": "bid", "min_value": "5", "approver_role": "director"}},
	}).ok(t, http.StatusOK).JSON(t)
	require.Len(t, put["limits"], 2)
	assert.Equal(t, e2eFinDept.String(), put["limits"].([]any)[0].(map[string]any)["approver_department_id"])
	assert.Equal(t, true, put["roles_checked"])

	assert.Subset(t, e2eSuite.db.strings(t, `SELECT entry_type FROM evidence_log WHERE tenant_id = $1 ORDER BY entry_type`, tn.id),
		[]string{"ComplianceItemWithdrawn", "ComplianceItemRestored", "TenantSettingChanged"})
	assert.Empty(t, tn.fake.unhandledCalls())
}
