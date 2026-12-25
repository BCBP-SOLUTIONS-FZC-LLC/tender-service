//go:build integration

package postgres_test

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	commercialhttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
)

// complianceHTTP is the Compliance service behind the real router.
type complianceHTTP struct {
	*commEnv
	api *httpAPI
}

func newComplianceHTTP(t *testing.T) *complianceHTTP {
	t.Helper()
	e := newCommEnv(t)
	return &complianceHTTP{commEnv: e, api: newHTTPAPI(t, commercialhttp.Routes(commercialhttp.Services{Compliance: e.svc}))}
}

func (e *complianceHTTP) path(parts ...string) string {
	p := "/api/v1/tenders/" + e.tender.String() + "/compliance-items"
	for _, s := range parts {
		p += "/" + s
	}
	return p
}

func (e *complianceHTTP) post(t *testing.T, body map[string]any, byContracts bool) map[string]any {
	t.Helper()
	caller := e.admin
	if byContracts {
		caller = e.contracts
	}
	return e.api.keyed(caller, http.MethodPost, e.path(), body).ok(t, http.StatusCreated).JSON(t)
}

func TestComplianceRoutesCreateAndRead(t *testing.T) {
	e := newComplianceHTTP(t)
	pkg, section, clarification := uuid.New(), uuid.New(), uuid.New()
	commOwn(t, e.tenant, e.tender, pkg, section, clarification)

	matrixBody := map[string]any{"from_contract_review": false, "statement": "complies", "requirement": "Warranty of ten years",
		"package_id": pkg, "section_id": section}
	key := uuid.NewString()
	created := e.api.do(e.bd, http.MethodPost, e.path(), matrixBody, "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, "complies", created["statement"])
	assert.Equal(t, "Warranty of ten years", created["requirement"])
	assert.Equal(t, e.bd.UserID.String(), created["recorded_by_user_id"])
	assert.Equal(t, e.tender.String(), created["tender_id"])
	assert.Equal(t, pkg.String(), created["package_id"])
	assert.EqualValues(t, 1, created["record_version"])
	assert.Nil(t, created["withdrawn_at"])
	assert.Nil(t, created["company_statement"])
	replay := e.api.do(e.bd, http.MethodPost, e.path(), matrixBody, "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, created["id"], replay["id"], "a repeated key answers the first item")

	deviation := map[string]any{"from_contract_review": true, "statement": "clarifies", "requirement": "Liability is unlimited",
		"field_key": "liability_cap", "position_result": "beyond", "handling": "clarify", "clarification_item_id": clarification,
		"company_statement": "We ask for a cap", "qualification_wording": "Cap at the contract value"}
	review := e.post(t, deviation, true)
	assert.Equal(t, true, review["from_contract_review"])
	assert.Equal(t, "liability_cap", review["field_key"])
	assert.Equal(t, "Cap at the contract value", review["qualification_wording"])
	assert.Equal(t, "We ask for a cap", review["company_statement"])
	assert.Equal(t, clarification.String(), review["clarification_item_id"])
	assert.Equal(t, []uuid.UUID{e.tender}, e.risk.calls, "a deviation computes a Risk Profile version")

	// The list pages by item id, newest last, and filters by statement and origin.
	all := e.api.do(e.admin, http.MethodGet, e.path(), nil).ok(t, http.StatusOK)
	require.Len(t, all.Items(t), 2)
	assert.Empty(t, all.Next(t))
	assert.Equal(t, "Liability is unlimited", all.Items(t)[1]["requirement"], "the page's wording is decrypted")
	first := e.api.do(e.admin, http.MethodGet, e.path()+"?limit=1", nil).ok(t, http.StatusOK)
	require.Len(t, first.Items(t), 1)
	require.NotEmpty(t, first.Next(t), "a full page names the next one")
	second := e.api.do(e.admin, http.MethodGet, e.path()+"?limit=1&cursor="+url.QueryEscape(first.Next(t)), nil).ok(t, http.StatusOK)
	require.Len(t, second.Items(t), 1)
	assert.NotEqual(t, first.Items(t)[0]["id"], second.Items(t)[0]["id"])
	assert.Len(t, e.api.do(e.admin, http.MethodGet, e.path()+"?statement=clarifies", nil).ok(t, http.StatusOK).Items(t), 1)
	assert.Len(t, e.api.do(e.admin, http.MethodGet, e.path()+"?from_contract_review=true", nil).ok(t, http.StatusOK).Items(t), 1)
	assert.Len(t, e.api.do(e.admin, http.MethodGet, e.path()+"?from_contract_review=false&include_withdrawn=true", nil).ok(t, http.StatusOK).Items(t), 1)
	for query, field := range map[string]string{"statement=maybe": "statement", "include_withdrawn=perhaps": "include_withdrawn",
		"from_contract_review=2": "from_contract_review", "limit=0": "limit"} {
		refused := e.api.do(e.admin, http.MethodGet, e.path()+"?"+query, nil)
		refused.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
		assert.Contains(t, string(refused.Body), field)
	}
	e.api.do(e.admin, http.MethodGet, e.path()+"?cursor=@@", nil).refused(t, http.StatusBadRequest, "INVALID_CURSOR")

	got := e.api.do(e.bd, http.MethodGet, e.path(created["id"].(string)), nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, created["id"], got["id"])
	assert.Equal(t, "Warranty of ten years", got["requirement"])
	e.api.do(e.bd, http.MethodGet, e.path(uuid.NewString()), nil).refused(t, http.StatusNotFound, "COMPLIANCE_ITEM_NOT_FOUND")
	e.api.do(e.bd, http.MethodGet, e.path("x"), nil).refused(t, http.StatusNotFound, "COMPLIANCE_ITEM_NOT_FOUND")
	e.api.do(e.bd, http.MethodGet, "/api/v1/tenders/x/compliance-items", nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	e.api.do(e.bd, http.MethodGet, "/api/v1/tenders/"+uuid.NewString()+"/compliance-items", nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
}

func TestComplianceRoutesRefuseWhatTheRoleOrTheFieldsForbid(t *testing.T) {
	e := newComplianceHTTP(t)
	matrix := map[string]any{"from_contract_review": false, "statement": "complies", "requirement": "Warranty"}
	e.api.keyed(e.contracts, http.MethodPost, e.path(), matrix).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	e.api.keyed(e.bd, http.MethodPost, e.path(), map[string]any{"from_contract_review": true, "statement": "deviates", "requirement": "r"}).
		refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	e.api.keyed(e.admin, http.MethodPost, e.path(), map[string]any{"from_contract_review": false, "statement": "complies", "requirement": "r",
		"position_result": "beyond"}).refused(t, http.StatusUnprocessableEntity, "COMPLIANCE_FIELDS_INVALID")
	e.api.do(e.admin, http.MethodPost, e.path(), matrix).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
	e.api.keyed(e.admin, http.MethodPost, e.path(), map[string]any{"statement": "complies"}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")

	closeTender(t, e.tender)
	e.api.keyed(e.admin, http.MethodPost, e.path(), matrix).refused(t, http.StatusConflict, "TENDER_CLOSED")
}

func TestComplianceRoutesAnswerOnlyTheCallersTenderAndTenant(t *testing.T) {
	e, other := newComplianceHTTP(t), newComplianceHTTP(t)
	matrix := map[string]any{"from_contract_review": false, "statement": "complies", "requirement": "Warranty"}
	mine := e.post(t, matrix, false)
	id := mine["id"].(string)
	sibling := insertOtherTender(t, e.tenant)
	byID := []struct {
		method, part string
		body         map[string]any
	}{
		{method: http.MethodGet},
		{method: http.MethodPatch, body: map[string]any{"record_version": 1, "requirement": "changed"}},
		{method: http.MethodPost, part: "withdraw", body: map[string]any{"record_version": 1}},
		{method: http.MethodPost, part: "restore", body: map[string]any{"record_version": 1}},
	}
	for _, c := range byID {
		parts := []string{id}
		if c.part != "" {
			parts = append(parts, c.part)
		}
		// The item of one Tender under another Tender of the tenant, then the whole path from another tenant.
		underSibling := "/api/v1/tenders/" + sibling.String() + "/compliance-items/" + id
		if c.part != "" {
			underSibling += "/" + c.part
		}
		e.api.do(e.admin, c.method, underSibling, c.body).refused(t, http.StatusNotFound, "COMPLIANCE_ITEM_NOT_FOUND")
		e.api.do(other.admin, c.method, e.path(parts...), c.body).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	}
	e.api.keyed(other.admin, http.MethodPost, e.path(), matrix).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	items := e.api.do(e.admin, http.MethodGet, e.path(), nil).ok(t, http.StatusOK).Items(t)
	require.Len(t, items, 1)
	assert.Equal(t, mine, items[0], "nothing changed the item")
}

func TestComplianceRoutesOnARestrictedTenderNeedAGrant(t *testing.T) {
	e := newComplianceHTTP(t)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	require.NoError(t, err)
	matrix := map[string]any{"from_contract_review": false, "statement": "complies", "requirement": "Warranty"}

	e.api.do(e.admin, http.MethodGet, e.path(), nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	e.api.keyed(e.admin, http.MethodPost, e.path(), matrix).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	e.grant = access.Grant{Level: access.LevelView}
	assert.Empty(t, e.api.do(e.admin, http.MethodGet, e.path(), nil).ok(t, http.StatusOK).Items(t))
	e.api.keyed(e.admin, http.MethodPost, e.path(), matrix).refused(t, http.StatusForbidden, "GRANT_LEVEL_INSUFFICIENT")
}

func TestComplianceRoutesUpdateWithdrawAndRestore(t *testing.T) {
	e := newComplianceHTTP(t)
	pkg, section, clarification := uuid.New(), uuid.New(), uuid.New()
	commOwn(t, e.tenant, e.tender, pkg, section, clarification)
	created := e.post(t, map[string]any{"from_contract_review": true, "statement": "deviates", "requirement": "Liability is unlimited",
		"field_key": "liability_cap", "position_result": "beyond", "handling": "accept", "section_id": section,
		"qualification_wording": "Cap at the contract value"}, true)
	id, version := created["id"].(string), created["record_version"]

	updated := e.api.do(e.contracts, http.MethodPatch, e.path(id), map[string]any{
		"record_version": version, "field_key": nil, "statement": "clarifies", "handling": "clarify", "clarification_item_id": clarification,
		"requirement": "Liability is capped at 150%", "company_statement": "We accept 150%",
	}).ok(t, http.StatusOK).JSON(t)
	assert.Nil(t, updated["field_key"], "an explicit null clears the field")
	assert.Equal(t, "clarifies", updated["statement"])
	assert.Equal(t, "Liability is capped at 150%", updated["requirement"])
	assert.Equal(t, "Cap at the contract value", updated["qualification_wording"], "wording the patch leaves out stays")
	assert.Equal(t, section.String(), updated["section_id"])
	assert.Greater(t, updated["record_version"], version)

	e.api.do(e.contracts, http.MethodPatch, e.path(id), map[string]any{"record_version": version, "statement": "complies"}).
		refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")
	e.api.do(e.bd, http.MethodPatch, e.path(id), map[string]any{"record_version": updated["record_version"], "statement": "complies"}).
		refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	e.api.do(e.admin, http.MethodPatch, e.path(uuid.NewString()), map[string]any{"record_version": 1}).refused(t, http.StatusNotFound, "COMPLIANCE_ITEM_NOT_FOUND")
	e.api.do(e.admin, http.MethodPatch, e.path(id), map[string]any{"statement": "complies"}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")

	e.api.do(e.bd, http.MethodPost, e.path(id, "withdraw"), map[string]any{"record_version": updated["record_version"]}).
		refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	e.api.do(e.contracts, http.MethodPost, e.path(id, "withdraw"), map[string]any{}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	gone := e.api.do(e.contracts, http.MethodPost, e.path(id, "withdraw"), map[string]any{"record_version": updated["record_version"]}).
		ok(t, http.StatusOK).JSON(t)
	assert.NotNil(t, gone["withdrawn_at"])
	assert.Equal(t, e.contracts.UserID.String(), gone["withdrawn_by_user_id"])
	e.api.do(e.contracts, http.MethodPost, e.path(id, "withdraw"), map[string]any{"record_version": gone["record_version"]}).
		refused(t, http.StatusConflict, "COMPLIANCE_ITEM_STATE_INVALID")
	assert.Empty(t, e.api.do(e.admin, http.MethodGet, e.path(), nil).ok(t, http.StatusOK).Items(t), "a withdrawn item is hidden")
	assert.Len(t, e.api.do(e.admin, http.MethodGet, e.path()+"?include_withdrawn=true", nil).ok(t, http.StatusOK).Items(t), 1)

	back := e.api.do(e.contracts, http.MethodPost, e.path(id, "restore"), map[string]any{"record_version": gone["record_version"]}).
		ok(t, http.StatusOK).JSON(t)
	assert.Nil(t, back["withdrawn_at"], "a restore clears the withdrawal")
	assert.Nil(t, back["withdrawn_by_user_id"])
	e.api.do(e.contracts, http.MethodPost, e.path(id, "restore"), map[string]any{"record_version": back["record_version"]}).
		refused(t, http.StatusConflict, "COMPLIANCE_ITEM_STATE_INVALID")

	matrix := e.post(t, map[string]any{"from_contract_review": false, "statement": "complies", "requirement": "Warranty"}, false)
	byAdmin := e.api.do(e.admin, http.MethodPatch, e.path(matrix["id"].(string)), map[string]any{
		"record_version": matrix["record_version"], "requirement": "Warranty of twelve years",
	}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "Warranty of twelve years", byAdmin["requirement"], "a Tender Admin updates a matrix item")
}

// settingsHTTP is the Settings service behind the real router.
type settingsHTTP struct {
	*settingsEnv
	api *httpAPI
}

func newSettingsHTTP(t *testing.T) *settingsHTTP {
	t.Helper()
	e := newSettingsEnv(t)
	return &settingsHTTP{settingsEnv: e, api: newHTTPAPI(t, commercialhttp.Routes(commercialhttp.Services{Settings: e.svc}))}
}

func TestTenantSettingsRoutes(t *testing.T) {
	e := newSettingsHTTP(t)
	const path = "/api/v1/tenant-settings"

	got := e.api.do(e.tenantAdmin, http.MethodGet, path, nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, true, got["two_person_rule"], "the two-person rule is on by default")
	assert.EqualValues(t, 14, got["handover_hold_days"])
	assert.EqualValues(t, 30, got["deleted_document_retention_days"])
	assert.EqualValues(t, 7, got["record_retention_years"])
	assert.EqualValues(t, 30, got["won_review_days"])
	assert.Equal(t, false, got["single_senior_approver"], "one person fills one slot by default")
	assert.Equal(t, false, got["returnables_hard_stop"], "an outstanding returnable refuses nothing by default")
	assert.Equal(t, []any{float64(7), float64(3), float64(1)}, got["deadline_warning_days"])
	assert.Equal(t, defaultLimitSummaries, limitSummaries(t, got["approval_limits"]), "a new tenant has the six default limits (§7.6.14 step 1)")
	assert.Equal(t, []any{}, got["contract_positions"])
	assert.EqualValues(t, 1, got["record_version"])
	e.api.do(e.nobody, http.MethodGet, path, nil).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")

	updated := e.api.do(e.tenantAdmin, http.MethodPatch, path,
		map[string]any{"record_version": 1, "two_person_rule": false, "two_person_rule_off_reason": "the second reviewer is on leave",
			"handover_hold_days": 30, "deadline_warning_days": []int{30, 14}, "single_senior_approver": true,
			"returnables_hard_stop": true}).
		ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, true, updated["single_senior_approver"])
	assert.Equal(t, true, updated["returnables_hard_stop"])
	assert.Equal(t, false, updated["two_person_rule"])
	assert.EqualValues(t, 30, updated["handover_hold_days"])
	assert.Equal(t, []any{float64(30), float64(14)}, updated["deadline_warning_days"])
	assert.EqualValues(t, 30, updated["deleted_document_retention_days"], "a setting the patch leaves out stays")
	assert.EqualValues(t, 2, updated["record_version"])
	assert.Len(t, e.changes(t), 5, "one entry for each changed setting")

	e.api.do(e.tenantAdmin, http.MethodPatch, path, map[string]any{"record_version": 1, "won_review_days": 60}).
		refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")
	e.api.do(e.tenantAdmin, http.MethodPatch, path, map[string]any{"record_version": 2, "handover_hold_days": 0}).
		refused(t, http.StatusUnprocessableEntity, "SETTING_OUT_OF_RANGE")
	e.api.do(e.tenderAdmin, http.MethodPatch, path, map[string]any{"record_version": 2, "won_review_days": 60}).
		refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	e.api.do(e.tenantAdmin, http.MethodPatch, path, map[string]any{"won_review_days": 60}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	assert.Len(t, e.changes(t), 5, "a refusal appends nothing")
}

// settingsRows counts the tenant's rows of tenant_settings, read with the admin role so row-level security does not hide them.
func settingsRows(t *testing.T, tenant uuid.UUID) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM tenant_settings WHERE tenant_id = $1`, tenant).Scan(&n))
	return n
}

func TestTenantSettingsRoutes_ReadCreatesOnlyTheCallersTenantRow(t *testing.T) {
	a, b := newSettingsHTTP(t), newSettingsHTTP(t)
	const path = "/api/v1/tenant-settings"

	require.Zero(t, settingsRows(t, a.tenant))
	require.Zero(t, settingsRows(t, b.tenant))
	a.api.do(a.tenantAdmin, http.MethodGet, path, nil).ok(t, http.StatusOK)
	assert.Equal(t, 1, settingsRows(t, a.tenant))
	assert.Zero(t, settingsRows(t, b.tenant), "a read by one tenant creates no row for another")

	a.api.do(a.tenantAdmin, http.MethodPatch, path, map[string]any{"record_version": 1, "won_review_days": 60}).ok(t, http.StatusOK)
	other := b.api.do(b.tenantAdmin, http.MethodGet, path, nil).ok(t, http.StatusOK).JSON(t)
	assert.EqualValues(t, 30, other["won_review_days"], "the other tenant reads its own defaults")
	assert.EqualValues(t, 1, other["record_version"])
	own := a.api.do(a.tenantAdmin, http.MethodGet, path, nil).ok(t, http.StatusOK).JSON(t)
	assert.EqualValues(t, 60, own["won_review_days"])
	assert.EqualValues(t, 2, own["record_version"])
}

func TestTenantSettingsRoutes_UpdateChangesOnlyTheCallersTenantRow(t *testing.T) {
	a, b := newSettingsHTTP(t), newSettingsHTTP(t)
	const path = "/api/v1/tenant-settings"
	rowOf := func(tenant uuid.UUID) string {
		var raw string
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT row_to_json(s)::text FROM tenant_settings s WHERE tenant_id = $1`, tenant).Scan(&raw))
		return raw
	}

	a.api.do(a.tenantAdmin, http.MethodGet, path, nil).ok(t, http.StatusOK)
	b.api.do(b.tenantAdmin, http.MethodGet, path, nil).ok(t, http.StatusOK)
	aBefore, bBefore := rowOf(a.tenant), rowOf(b.tenant)

	a.api.do(a.tenantAdmin, http.MethodPatch, path, map[string]any{"record_version": 1, "won_review_days": 60, "two_person_rule": false, "two_person_rule_off_reason": "audit window"}).
		ok(t, http.StatusOK)
	assert.NotEqual(t, aBefore, rowOf(a.tenant), "the caller's row changed")
	assert.Equal(t, bBefore, rowOf(b.tenant), "the other tenant's row is untouched")
	assert.Len(t, a.changes(t), 2)
	assert.Empty(t, b.changes(t), "the other tenant's chain has no entry")

	other := b.api.do(b.tenantAdmin, http.MethodGet, path, nil).ok(t, http.StatusOK).JSON(t)
	assert.EqualValues(t, 30, other["won_review_days"])
	assert.Equal(t, true, other["two_person_rule"])
	assert.EqualValues(t, 1, other["record_version"])
}

func TestTenantSettingsRoutes_SecondReadOfANewTenantCreatesNothing(t *testing.T) {
	e := newSettingsHTTP(t)
	const path = "/api/v1/tenant-settings"

	require.Zero(t, settingsRows(t, e.tenant))
	first := e.api.do(e.tenantAdmin, http.MethodGet, path, nil).ok(t, http.StatusOK).JSON(t)
	require.Equal(t, 1, settingsRows(t, e.tenant))
	second := e.api.do(e.tenantAdmin, http.MethodGet, path, nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, first, second)
	assert.EqualValues(t, 1, second["record_version"])
	assert.Equal(t, 1, settingsRows(t, e.tenant), "the second read inserts no second row")
	assert.Empty(t, e.changes(t), "a read appends no evidence entry")
}

func TestApprovalLimitRoutes(t *testing.T) {
	e := newSettingsHTTP(t)
	const path = "/api/v1/approval-limits"
	dept := uuid.New()
	e.active[dept] = "Finance"

	fresh := e.api.do(e.tenderAdmin, http.MethodGet, path, nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, defaultLimitSummaries, limitSummaries(t, fresh["limits"]), "a new tenant has the six default limits (§7.6.14 step 1)")
	assert.EqualValues(t, 1, fresh["record_version"])
	e.api.do(e.approver, http.MethodGet, path, nil).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")

	body := map[string]any{"record_version": 1, "limits": []any{
		map[string]any{"decision_kind": "bid", "min_value": "5000000.50", "approver_role": "board-member_1"},
		map[string]any{"decision_kind": "price", "min_risk_score": 70.0, "approver_department_id": dept, "approver_role_level": "approver"},
	}}
	put := e.api.do(e.tenantAdmin, http.MethodPut, path, body).ok(t, http.StatusOK).JSON(t)
	limits := put["limits"].([]any)
	require.Len(t, limits, 2)
	assert.Equal(t, "board-member_1", limits[0].(map[string]any)["approver_role"])
	assert.Equal(t, dept.String(), limits[1].(map[string]any)["approver_department_id"])
	assert.EqualValues(t, 2, put["record_version"])
	read := e.api.do(e.tenderAdmin, http.MethodGet, path, nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, put["limits"], read["limits"], "a read answers what the replacement stored")

	e.api.do(e.tenantAdmin, http.MethodPut, path, body).refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")
	e.api.do(e.tenderAdmin, http.MethodPut, path, map[string]any{"record_version": 2, "limits": []any{}}).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	e.api.do(e.tenantAdmin, http.MethodPut, path, map[string]any{"record_version": 2, "limits": []any{
		map[string]any{"decision_kind": "reject", "min_value": "1", "approver_role": "cfo"}}}).refused(t, http.StatusUnprocessableEntity, "APPROVAL_LIMIT_INVALID")
	e.api.do(e.tenantAdmin, http.MethodPut, path, map[string]any{"record_version": 2}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.do(e.tenantAdmin, http.MethodPut, path, map[string]any{"record_version": 2, "limits": []any{map[string]any{"min_value": "1"}}}).
		refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.down = true
	e.api.do(e.tenantAdmin, http.MethodPut, path, body).refused(t, http.StatusServiceUnavailable, "DEPARTMENTS_UNAVAILABLE")
	e.down = false

	cleared := e.api.do(e.owner, http.MethodPut, path, map[string]any{"record_version": 2, "limits": []any{}}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, []any{}, cleared["limits"], "an empty list removes every limit")
	assert.EqualValues(t, 3, cleared["record_version"])
}

func TestApprovalLimitRoutes_PutChecksEachRoleAgainstTheTenantsRoles(t *testing.T) {
	e := newSettingsHTTP(t)
	const path = "/api/v1/approval-limits"
	e.roles = []string{"director", "managing_director"}
	e.api.do(e.tenantAdmin, http.MethodGet, path, nil).ok(t, http.StatusOK)
	body := func(role string) map[string]any {
		return map[string]any{"record_version": 1, "limits": []any{map[string]any{"decision_kind": "bid", "min_value": "1000.00", "approver_role": role}}}
	}

	p := e.api.do(e.tenantAdmin, http.MethodPut, path, body("chief_wizard"))
	p.refused(t, http.StatusUnprocessableEntity, "APPROVAL_LIMIT_INVALID")
	assert.Contains(t, string(p.Body), "limits[0].approver_role", "the entry's role is named (§7.6.14 step 8)")
	e.down = true
	e.api.do(e.tenantAdmin, http.MethodPut, path, body("director")).refused(t, http.StatusServiceUnavailable, "DEPARTMENTS_UNAVAILABLE")
	e.down = false
	put := e.api.do(e.tenantAdmin, http.MethodPut, path, body("director")).ok(t, http.StatusOK).JSON(t)
	assert.EqualValues(t, 2, put["record_version"])
	assert.Equal(t, true, put["roles_checked"])
	assert.Equal(t, []any{}, put["role_warnings"])

	e.retired = []string{"director"}
	read := e.api.do(e.tenderAdmin, http.MethodGet, path, nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, true, read["roles_checked"])
	assert.Equal(t, []any{map[string]any{"approver_role": "director", "reason": "retired"}}, read["role_warnings"])
	e.down = true
	read = e.api.do(e.tenderAdmin, http.MethodGet, path, nil).ok(t, http.StatusOK).JSON(t)
	e.down = false
	assert.Equal(t, false, read["roles_checked"], "a missing check is not shown as a clean one (§7.6.14 step 8a)")
	assert.Equal(t, []any{}, read["role_warnings"])
}

func TestApprovalLimitRoutes_PutChangesOnlyTheCallersTenantRow(t *testing.T) {
	a, b := newSettingsHTTP(t), newSettingsHTTP(t)
	const path = "/api/v1/approval-limits"
	rowOf := func(tenant uuid.UUID) string {
		var raw string
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT row_to_json(s)::text FROM tenant_settings s WHERE tenant_id = $1`, tenant).Scan(&raw))
		return raw
	}

	a.api.do(a.tenantAdmin, http.MethodGet, path, nil).ok(t, http.StatusOK)
	b.api.do(b.tenantAdmin, http.MethodPut, path, map[string]any{"record_version": 1, "limits": []any{
		map[string]any{"decision_kind": "price", "min_value": "300", "approver_role": "board"}}}).ok(t, http.StatusOK)
	bBefore := rowOf(b.tenant)
	bChains := len(b.changes(t))

	a.api.do(a.tenantAdmin, http.MethodPut, path, map[string]any{"record_version": 1, "limits": []any{
		map[string]any{"decision_kind": "bid", "min_value": "5000000", "approver_role": "cfo"}}}).ok(t, http.StatusOK)

	assert.Len(t, a.changes(t), 1, "the caller's chain has the entry")
	assert.Equal(t, bBefore, rowOf(b.tenant), "the other tenant's row is untouched")
	assert.Len(t, b.changes(t), bChains, "the other tenant's chain gains no entry")
	other := b.api.do(b.tenantAdmin, http.MethodGet, path, nil).ok(t, http.StatusOK).JSON(t)
	assert.EqualValues(t, 2, other["record_version"])
	require.Len(t, other["limits"], 1)
	assert.Equal(t, "board", other["limits"].([]any)[0].(map[string]any)["approver_role"])
}

func TestApprovalLimitRoutes_RefusedReadCreatesNoSettingsRow(t *testing.T) {
	e := newSettingsHTTP(t)

	require.Zero(t, settingsRows(t, e.tenant))
	e.api.do(e.nobody, http.MethodGet, "/api/v1/approval-limits", nil).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	assert.Zero(t, settingsRows(t, e.tenant), "a refused read creates no row")
}

func TestApprovalLimitRoutes_ReadAnswersOnlyTheCallersTenantLimits(t *testing.T) {
	a, b := newSettingsHTTP(t), newSettingsHTTP(t)
	const path = "/api/v1/approval-limits"

	a.api.do(a.tenantAdmin, http.MethodGet, path, nil).ok(t, http.StatusOK)
	a.api.do(a.tenantAdmin, http.MethodPut, path, map[string]any{"record_version": 1, "limits": []any{
		map[string]any{"decision_kind": "bid", "min_value": "5000000", "approver_role": "board"}}}).ok(t, http.StatusOK)

	own := a.api.do(a.tenantAdmin, http.MethodGet, path, nil).ok(t, http.StatusOK).JSON(t)
	require.Len(t, own["limits"], 1)
	assert.EqualValues(t, 2, own["record_version"])
	other := b.api.do(b.tenantAdmin, http.MethodGet, path, nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, defaultLimitSummaries, limitSummaries(t, other["limits"]), "the other tenant reads its own defaults, none of tenant A's limits")
	assert.EqualValues(t, 1, other["record_version"])
}

// defaultLimitSummaries are the six default limits of §2.18.9 item 15 as limitSummaries writes them.
var defaultLimitSummaries = []string{
	"bid value 5000000.00 director", "bid value 20000000.00 managing_director", "bid score 40 director", "bid score 60 managing_director",
	"contract_acceptance value 5000000.00 director", "contract_acceptance value 20000000.00 managing_director",
}

// limitSummaries writes each limit of an answer as its kind, its threshold and its approver role.
func limitSummaries(t *testing.T, raw any) []string {
	t.Helper()
	list, ok := raw.([]any)
	require.True(t, ok, "the limits are a list: %v", raw)
	out := make([]string, 0, len(list))
	for _, x := range list {
		l := x.(map[string]any)
		threshold := fmt.Sprintf("value %v", l["min_value"])
		if score, ok := l["min_risk_score"].(float64); ok {
			threshold = fmt.Sprintf("score %v", score)
		}
		out = append(out, fmt.Sprintf("%v %s %v", l["decision_kind"], threshold, l["approver_role"]))
	}
	return out
}

func TestApprovalLimitRoutes_StoredJSONThatCannotBeDecodedAnswers500(t *testing.T) {
	cases := []struct{ name, column string }{
		{"approval limits", "approval_limits"},
		{"contract positions", "contract_positions"},
		{"exchange rates", "exchange_rates"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newSettingsHTTP(t)
			const path = "/api/v1/approval-limits"

			e.api.do(e.tenantAdmin, http.MethodGet, path, nil).ok(t, http.StatusOK)
			// A JSON string is valid jsonb but not the list the adapter decodes into.
			_, err := admin(t).Exec(context.Background(), `UPDATE tenant_settings SET `+tc.column+` = '"corrupt"' WHERE tenant_id = $1`, e.tenant)
			require.NoError(t, err)

			e.api.do(e.tenantAdmin, http.MethodGet, path, nil).refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
			assert.Equal(t, 1, settingsRows(t, e.tenant), "the refused read leaves the one settings row")
		})
	}
}

func TestSettingsRoutesOfATenantWithNoContractsDepartment(t *testing.T) {
	e := newSettingsHTTP(t)
	e.noContracts = true
	for _, path := range []string{"/api/v1/tenant-settings", "/api/v1/company-positions"} {
		e.api.do(e.approver, http.MethodGet, path, nil).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	}
	body := map[string]any{"record_version": 1, "positions": []any{}}
	for _, caller := range []identity.Identity{e.approver, e.tenderAdmin} {
		e.api.do(caller, http.MethodPut, "/api/v1/company-positions", body).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	}
}

func TestContractPositionRoutes(t *testing.T) {
	e := newSettingsHTTP(t)
	const path = "/api/v1/company-positions"

	empty := e.api.do(e.reviewer, http.MethodGet, path, nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, []any{}, empty["positions"])
	assert.EqualValues(t, 1, empty["record_version"])
	e.api.do(e.nobody, http.MethodGet, path, nil).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")

	body := map[string]any{"record_version": 1, "positions": []any{
		map[string]any{"field_key": "liability_cap", "direction": "at_most", "accepted_bound": 100, "fallback_bound": 150, "unit": "percent"},
		map[string]any{"field_key": "indirect_loss", "direction": "at_most", "accepted_bound": 0},
	}}
	put := e.api.do(e.approver, http.MethodPut, path, body).ok(t, http.StatusOK).JSON(t)
	positions := put["positions"].([]any)
	require.Len(t, positions, 2)
	first := positions[0].(map[string]any)
	assert.Equal(t, "liability_cap", first["field_key"])
	assert.EqualValues(t, 150, first["fallback_bound"])
	assert.Equal(t, "percent", first["unit"])
	assert.NotContains(t, positions[1], "fallback_bound", "an absent bound stays absent")
	assert.EqualValues(t, 2, put["record_version"])
	read := e.api.do(e.reviewer, http.MethodGet, path, nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, put["positions"], read["positions"])

	e.api.do(e.approver, http.MethodPut, path, body).refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")
	e.api.do(e.reviewer, http.MethodPut, path, map[string]any{"record_version": 2, "positions": []any{}}).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	e.api.do(e.approver, http.MethodPut, path, map[string]any{"record_version": 2, "positions": []any{
		map[string]any{"field_key": "liability_cap", "direction": "sideways", "accepted_bound": 1}}}).
		refused(t, http.StatusUnprocessableEntity, "CONTRACT_POSITION_INVALID")
	e.api.do(e.approver, http.MethodPut, path, map[string]any{"record_version": 2}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	missing := e.api.do(e.approver, http.MethodPut, path, map[string]any{"record_version": 2, "positions": []any{map[string]any{"unit": "days"}}})
	missing.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	for _, field := range []string{"positions[0].field_key", "positions[0].direction", "positions[0].accepted_bound"} {
		assert.Contains(t, string(missing.Body), field)
	}
}

func TestApprovalLimitsBodyIsJudgedBeforeTheRole(t *testing.T) {
	e := newSettingsHTTP(t)
	e.api.do(e.approver, http.MethodPut, "/api/v1/approval-limits", map[string]any{"record_version": 1}).
		refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
}

func TestComplianceRoutesRefuseFieldsOfTheOtherKindAndBodiesBeforeRoles(t *testing.T) {
	e := newComplianceHTTP(t)
	section, clarification := uuid.New(), uuid.New()
	commOwn(t, e.tenant, e.tender, uuid.New(), section, clarification)
	matrix := e.post(t, map[string]any{"from_contract_review": false, "statement": "complies", "requirement": "Warranty"}, false)
	deviation := e.post(t, map[string]any{
		"from_contract_review": true, "statement": "deviates", "requirement": "Liability is capped",
		"section_id": section, "handling": "clarify", "clarification_item_id": clarification,
		"position_result": "beyond", "qualification_wording": "Cap at the contract value", "company_statement": "We accept 150%",
	}, true)
	matrixID, deviationID := matrix["id"].(string), deviation["id"].(string)
	cases := []struct {
		name, id, pointer string
		patch             map[string]any
	}{
		{name: "a position result on a matrix item", id: matrixID, pointer: "position_result", patch: map[string]any{"position_result": "beyond"}},
		{name: "a handling on a matrix item", id: matrixID, pointer: "handling", patch: map[string]any{"handling": "accept"}},
		{name: "a clarification item kept past clarify", id: deviationID, pointer: "clarification_item_id",
			patch: map[string]any{"handling": "accept"}},
	}
	for _, c := range cases {
		c.patch["record_version"] = 1
		got := e.api.do(e.admin, http.MethodPatch, e.path(c.id), c.patch)
		got.refused(t, http.StatusUnprocessableEntity, "COMPLIANCE_FIELDS_INVALID")
		assert.Contains(t, string(got.Body), `"field":"`+c.pointer+`"`, c.name)
	}

	// The Tender/BD user may not write a contract-review item; a bad body still answers first (§12.4 order 3).
	e.api.do(e.bd, http.MethodPatch, e.path(deviationID), map[string]any{"record_version": 1, "statement": "maybe"}).
		refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.do(e.bd, http.MethodPost, e.path(deviationID, "withdraw"), map[string]any{}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")

	same := e.api.do(e.admin, http.MethodPatch, e.path(matrixID), map[string]any{"record_version": 1, "statement": "complies"}).
		ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "complies", same["statement"], "a value equal to the stored one is accepted")
}
