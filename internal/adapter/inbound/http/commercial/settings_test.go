package commercial

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	domaincomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	commercialmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/commercial"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
)

func TestSettingsBodyRefusals(t *testing.T) {
	text := []string{"Content-Type", "text/plain"}
	serveRefusals(t, []refusal{
		{name: "an update with a body that is not JSON", method: http.MethodPatch, path: "/api/v1/tenant-settings", body: `x`, status: 415,
			code: "UNSUPPORTED_MEDIA_TYPE", headers: text},
		{name: "limits with a body that is not JSON", method: http.MethodPut, path: "/api/v1/approval-limits", body: `x`, status: 415,
			code: "UNSUPPORTED_MEDIA_TYPE", headers: text},
		{name: "rates with a body that is not JSON", method: http.MethodPut, path: "/api/v1/exchange-rates", body: `x`, status: 415,
			code: "UNSUPPORTED_MEDIA_TYPE", headers: text},
		{name: "positions with a body that is not JSON", method: http.MethodPut, path: "/api/v1/company-positions", body: `x`, status: 415,
			code: "UNSUPPORTED_MEDIA_TYPE", headers: text},
	})
}

func TestSettingsLimitsRefusals_NullEntryNamesItsMissingKind(t *testing.T) {
	serveRefusals(t, []refusal{
		{name: "a list holding null", method: http.MethodPut, path: "/api/v1/approval-limits", body: `{"record_version":1,"limits":[null]}`, status: 400,
			code: "VALIDATION_FAILED", field: "limits[0].decision_kind"},
	})
}

func TestSettingsRouteRefusals(t *testing.T) {
	h := &settingsHandlers{}
	tests := []struct {
		name string
		w    *httptest.ResponseRecorder
		code string
	}{
		{"update without a version", call(h.update, http.MethodPatch, "", `{"two_person_rule":false}`, false), "VALIDATION_FAILED"},
		{"update with a text for a number", call(h.update, http.MethodPatch, "", `{"record_version":1,"handover_hold_days":"many"}`, false), "VALIDATION_FAILED"},
		{"update with a fraction for a day count", call(h.update, http.MethodPatch, "", `{"record_version":1,"handover_hold_days":1.5}`, false), "VALIDATION_FAILED"},
		{"update with an unknown setting", call(h.update, http.MethodPatch, "", `{"record_version":1,"colour":"red"}`, false), "VALIDATION_FAILED"},
		{"update with a body that is not JSON", call(h.update, http.MethodPatch, "", `[`, false), "VALIDATION_FAILED"},
		{"limits without a version", call(h.putLimits, http.MethodPut, "", `{"limits":[]}`, false), "VALIDATION_FAILED"},
		{"limits without the list", call(h.putLimits, http.MethodPut, "", `{"record_version":1}`, false), "VALIDATION_FAILED"},
		{"a limit without a kind", call(h.putLimits, http.MethodPut, "", `{"record_version":1,"limits":[{"min_value":"1","approver_role":"cfo"}]}`, false), "VALIDATION_FAILED"},
		{"a limit with a malformed department", call(h.putLimits, http.MethodPut, "", `{"record_version":1,"limits":[{"decision_kind":"bid","approver_department_id":"x"}]}`, false), "VALIDATION_FAILED"},
		{"limits with an unknown field", call(h.putLimits, http.MethodPut, "", `{"record_version":1,"limits":[],"extra":1}`, false), "VALIDATION_FAILED"},
		{"rates without a version", call(h.putRates, http.MethodPut, "", `{"rates":[]}`, false), "VALIDATION_FAILED"},
		{"rates without the list", call(h.putRates, http.MethodPut, "", `{"record_version":1}`, false), "VALIDATION_FAILED"},
		{"a rate without a source", call(h.putRates, http.MethodPut, "", `{"record_version":1,"rates":[{"currency":"INR","rate":"0.044","as_of":"2026-12-01"}]}`, false), "VALIDATION_FAILED"},
		{"a rate that is a number, not a text", call(h.putRates, http.MethodPut, "", `{"record_version":1,"rates":[{"currency":"INR","rate":0.044,"as_of":"2026-12-01","source":"Finance"}]}`, false), "VALIDATION_FAILED"},
		{"positions without a version", call(h.putPositions, http.MethodPut, "", `{"positions":[]}`, false), "VALIDATION_FAILED"},
		{"positions without the list", call(h.putPositions, http.MethodPut, "", `{"record_version":1}`, false), "VALIDATION_FAILED"},
		{"a position without a field key", call(h.putPositions, http.MethodPut, "", `{"record_version":1,"positions":[{"direction":"at_most","accepted_bound":1}]}`, false), "VALIDATION_FAILED"},
		{"a position without a direction", call(h.putPositions, http.MethodPut, "", `{"record_version":1,"positions":[{"field_key":"a","accepted_bound":1}]}`, false), "VALIDATION_FAILED"},
		{"a position without an accepted bound", call(h.putPositions, http.MethodPut, "", `{"record_version":1,"positions":[{"field_key":"a","direction":"at_most"}]}`, false), "VALIDATION_FAILED"},
		{"a position with a text for a bound", call(h.putPositions, http.MethodPut, "", `{"record_version":1,"positions":[{"field_key":"a","direction":"at_most","accepted_bound":"1"}]}`, false), "VALIDATION_FAILED"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.code, code(tt.w), tt.w.Body.String())
		})
	}
}

func TestSettingsJSON_SingleSeniorApprover_IsAlwaysRenderedAsABoolean(t *testing.T) {
	assert.Equal(t, false, settingsJSON(domaincomm.Settings{})["single_senior_approver"], "false renders, it is never left out")
	assert.Equal(t, true, settingsJSON(domaincomm.Settings{SingleSeniorApprover: true})["single_senior_approver"])
}

func TestSettingsJSON_ReturnablesHardStop_IsAlwaysRenderedAsABoolean(t *testing.T) {
	assert.Equal(t, false, settingsJSON(domaincomm.Settings{})["returnables_hard_stop"], "false renders, it is never left out")
	assert.Equal(t, true, settingsJSON(domaincomm.Settings{ReturnablesHardStop: true})["returnables_hard_stop"])
}

func TestSettingsPutPositions_ServiceError_AnswersItsProblemAndNoBody(t *testing.T) {
	cases := []struct {
		name       string
		ensureErr  error
		wantStatus int
		wantCode   string
	}{
		{name: "a failure that carries no code", ensureErr: errors.New("database down"), wantStatus: http.StatusInternalServerError, wantCode: "INTERNAL_ERROR"},
		{name: "a failure that carries a code", ensureErr: errcode.New(errcode.DepartmentsUnavailable, ""), wantStatus: http.StatusServiceUnavailable, wantCode: "DEPARTMENTS_UNAVAILABLE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			tx := mocks.NewMockTransactor(ctrl)
			tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
				func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) })
			store := commercialmocks.NewMockSettingsStore(ctrl)
			tenant := uuid.New()
			store.EXPECT().Ensure(gomock.Any(), tenant).Return(tc.ensureErr)
			svc := svccomm.NewSettings(svccomm.SettingsDeps{Tx: tx, Store: store})
			router, err := web.NewRouter(web.Config{
				Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
				AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
				Routes: Routes(Services{Settings: svc}),
			})
			require.NoError(t, err)

			req := httptest.NewRequest(http.MethodPut, "/api/v1/company-positions", strings.NewReader(`{"record_version":1,"positions":[]}`))
			req.Header.Set("x-tenant-id", tenant.String())
			req.Header.Set("x-user-id", uuid.NewString())
			req.Header.Set("x-tenant-roles", "tenant_admin")
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			require.Equal(t, tc.wantStatus, w.Code, w.Body.String())
			p := decodeUpdateProblem(t, w)
			assert.Equal(t, tc.wantCode, p.ErrorCode)
			assert.NotContains(t, w.Body.String(), "record_version", "no success body is written beside the problem")
		})
	}
}

// waiverServe sends one request as a Tenant Admin through the real router over a settings service with the given mocks.
func waiverServe(t *testing.T, tenant uuid.UUID, method, body string, wire func(store *commercialmocks.MockSettingsStore, crypto *mocks.MockEncrypter)) *httptest.ResponseRecorder {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	store, crypto := commercialmocks.NewMockSettingsStore(ctrl), mocks.NewMockEncrypter(ctrl)
	wire(store, crypto)
	svc := svccomm.NewSettings(svccomm.SettingsDeps{Tx: tx, Store: store, Crypto: crypto})
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Settings: svc}),
	})
	require.NoError(t, err)
	req := httptest.NewRequest(method, "/api/v1/tenant-settings", strings.NewReader(body))
	req.Header.Set("x-tenant-id", tenant.String())
	req.Header.Set("x-user-id", uuid.NewString())
	req.Header.Set("x-tenant-roles", "tenant_admin")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func TestSettingsJSON_BidCostCategories_AreAlwaysRenderedAsAList(t *testing.T) {
	assert.Equal(t, []domaincomm.BidCostCategory{}, settingsJSON(domaincomm.Settings{})["bid_cost_categories"], "no categories render as [], never null")
	own := []domaincomm.BidCostCategory{{Key: "legal", Label: "Legal", Active: true}}
	assert.Equal(t, own, settingsJSON(domaincomm.Settings{BidCostCategories: own})["bid_cost_categories"])
}

func TestSettingsPatchBidCostCategories_ListAndNullAndRefusals(t *testing.T) {
	tenant := uuid.New()
	stored := domaincomm.Settings{RecordVersion: 1, BidCostCategories: []domaincomm.BidCostCategory{{Key: "legal", Label: "Legal", Active: true}}}
	locked := func(store *commercialmocks.MockSettingsStore, _ *mocks.MockEncrypter) {
		store.EXPECT().Ensure(gomock.Any(), tenant).Return(nil)
		store.EXPECT().SettingsForUpdate(gomock.Any(), tenant).Return(stored, nil)
	}
	problem := func(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
		t.Helper()
		var p map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &p))
		return p
	}

	t.Run("null keeps the stored list", func(t *testing.T) {
		w := waiverServe(t, tenant, http.MethodPatch, `{"record_version":1,"bid_cost_categories":null}`, locked)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.JSONEq(t, `[{"key":"legal","label":"Legal","active":true}]`, string(mustJSON(t, problem(t, w)["bid_cost_categories"])))
	})
	t.Run("an entry without its flag names the field", func(t *testing.T) {
		w := waiverServe(t, tenant, http.MethodPatch, `{"record_version":1,"bid_cost_categories":[{"key":"legal","label":"Legal"}]}`, locked)
		require.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())
		assert.Equal(t, "SETTING_OUT_OF_RANGE", problem(t, w)["errorCode"])
		assert.Contains(t, w.Body.String(), "bid_cost_categories[0].active")
	})
	t.Run("a list that leaves out a stored key is refused", func(t *testing.T) {
		w := waiverServe(t, tenant, http.MethodPatch, `{"record_version":1,"bid_cost_categories":[]}`, locked)
		require.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())
		assert.Equal(t, "SETTING_OUT_OF_RANGE", problem(t, w)["errorCode"])
	})
	t.Run("a list that is not a list is a malformed body", func(t *testing.T) {
		w := waiverServe(t, tenant, http.MethodPatch, `{"record_version":1,"bid_cost_categories":"legal"}`, func(*commercialmocks.MockSettingsStore, *mocks.MockEncrypter) {})
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	})
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}

func TestSettingsPatchAnswersAReasonOutsideASwitchOffWithItsField(t *testing.T) {
	// The store has no expectation: the patch is refused before the row is read.
	w := waiverServe(t, uuid.New(), http.MethodPatch, `{"record_version":1,"two_person_rule":true,"two_person_rule_off_reason":"why"}`,
		func(*commercialmocks.MockSettingsStore, *mocks.MockEncrypter) {})

	require.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())
	var problem map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem))
	assert.Equal(t, "SETTING_OUT_OF_RANGE", problem["errorCode"])
	assert.Contains(t, w.Body.String(), "two_person_rule_off_reason", "the 422 names the failing setting (§7.6.14 step 3)")
}

func TestSettingsPatchAnswers422NamingTheSettingOutOfRange(t *testing.T) {
	for field, value := range map[string]string{"deleted_document_retention_days": "0", "record_retention_years": "51"} {
		// The store has no expectation: nothing is read or written.
		w := waiverServe(t, uuid.New(), http.MethodPatch, `{"record_version":1,"`+field+`":`+value+`}`,
			func(*commercialmocks.MockSettingsStore, *mocks.MockEncrypter) {})

		require.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())
		assert.Contains(t, w.Body.String(), `"errorCode":"SETTING_OUT_OF_RANGE"`)
		assert.Contains(t, w.Body.String(), `"field":"`+field+`"`)
	}
}

func TestSettingsGetShowsTheWaiverReasonOnlyWhenThereIsOne(t *testing.T) {
	open, tenant := uuid.New(), uuid.New()
	sealed := []port.Protected{{Table: "two_person_rule_waiver", RowID: open, Ciphertext: "vault:v1:x"}}
	cases := []struct {
		name       string
		stored     domaincomm.Settings
		wire       func(store *commercialmocks.MockSettingsStore, crypto *mocks.MockEncrypter)
		wantReason string
	}{
		{name: "the rule is off with a waiver open", stored: domaincomm.Settings{TwoPersonRuleWaiverID: &open}, wantReason: "on leave",
			wire: func(store *commercialmocks.MockSettingsStore, crypto *mocks.MockEncrypter) {
				store.EXPECT().Waiver(gomock.Any(), tenant, open).Return(domaincomm.Waiver{ID: open, Protected: "vault:v1:x"}, nil)
				crypto.EXPECT().Decrypt(gomock.Any(), tenant, sealed).Return([][]byte{[]byte(`{"reason":"on leave"}`)}, nil)
			}},
		{name: "the rule is on", stored: domaincomm.Settings{TwoPersonRule: true},
			wire: func(*commercialmocks.MockSettingsStore, *mocks.MockEncrypter) {}},
		{name: "the open waiver's reason was erased", stored: domaincomm.Settings{TwoPersonRuleWaiverID: &open},
			wire: func(store *commercialmocks.MockSettingsStore, crypto *mocks.MockEncrypter) {
				store.EXPECT().Waiver(gomock.Any(), tenant, open).Return(domaincomm.Waiver{ID: open, Protected: "vault:v1:x"}, nil)
				crypto.EXPECT().Decrypt(gomock.Any(), tenant, sealed).Return([][]byte{[]byte(`{"erased_at":"2026-12-10T10:00:00Z"}`)}, nil)
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := waiverServe(t, tenant, http.MethodGet, "", func(store *commercialmocks.MockSettingsStore, crypto *mocks.MockEncrypter) {
				store.EXPECT().Ensure(gomock.Any(), tenant).Return(nil)
				store.EXPECT().Settings(gomock.Any(), tenant).Return(tc.stored, nil)
				tc.wire(store, crypto)
			})

			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var body map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			got, shown := body["two_person_rule_off_reason"]
			assert.Equal(t, tc.wantReason != "", shown, "the key is present only with a reason")
			if shown {
				assert.Equal(t, tc.wantReason, got)
			}
		})
	}
}

// settingsRead sends a GET as a Tenant Admin through the real router over a settings service whose store holds the row.
func settingsRead(t *testing.T, path string, row domaincomm.Settings) *httptest.ResponseRecorder {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	tenant := uuid.New()
	store := commercialmocks.NewMockSettingsStore(ctrl)
	store.EXPECT().Ensure(gomock.Any(), tenant).Return(nil)
	store.EXPECT().Settings(gomock.Any(), tenant).Return(row, nil)
	roles := mocks.NewMockTenantRoles(ctrl)
	roles.EXPECT().Roles(gomock.Any(), tenant).Return(map[string]port.TenantRole{}, nil).AnyTimes()
	svc := svccomm.NewSettings(svccomm.SettingsDeps{Tx: tx, Store: store, Roles: roles})
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Settings: svc}),
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodGet, "/api/v1"+path, nil)
	req.Header.Set("x-tenant-id", tenant.String())
	req.Header.Set("x-user-id", uuid.NewString())
	req.Header.Set("x-tenant-roles", "tenant_admin")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func TestSettingsGetLimitsAndPositionsAnswerTheirListAndTheRecordVersion(t *testing.T) {
	role := "tender_admin"
	row := domaincomm.Settings{
		RecordVersion:     4,
		ApprovalLimits:    []domaincomm.ApprovalLimit{{DecisionKind: "go_no_go", ApproverRole: &role}},
		ContractPositions: []domaincomm.ContractPosition{{FieldKey: "liability_cap", Direction: "max", AcceptedBound: 2.5}},
	}

	limits := settingsRead(t, "/approval-limits", row)
	require.Equal(t, http.StatusOK, limits.Code, limits.Body.String())
	got := decodeBody(t, limits)
	assert.EqualValues(t, 4, got["record_version"])
	require.Len(t, got["limits"], 1)
	assert.Equal(t, "go_no_go", got["limits"].([]any)[0].(map[string]any)["decision_kind"])
	assert.Equal(t, true, got["roles_checked"])
	assert.Equal(t, []any{map[string]any{"approver_role": "tender_admin", "reason": "not_found"}}, got["role_warnings"])

	clean := decodeBody(t, settingsRead(t, "/approval-limits", domaincomm.Settings{RecordVersion: 4}))
	assert.Equal(t, true, clean["roles_checked"])
	assert.Equal(t, []any{}, clean["role_warnings"], "no warning is an empty list, not null")

	rates := settingsRead(t, "/exchange-rates", domaincomm.Settings{RecordVersion: 4})
	require.Equal(t, http.StatusOK, rates.Code, rates.Body.String())
	got = decodeBody(t, rates)
	assert.EqualValues(t, 4, got["record_version"])
	assert.Equal(t, []any{}, got["rates"], "no rates answer an empty list, not null")
	assert.Contains(t, got, "base_currency", "the missing base currency shows as null")

	positions := settingsRead(t, "/company-positions", row)
	require.Equal(t, http.StatusOK, positions.Code, positions.Body.String())
	got = decodeBody(t, positions)
	assert.EqualValues(t, 4, got["record_version"])
	require.Len(t, got["positions"], 1)
	assert.Equal(t, "liability_cap", got["positions"].([]any)[0].(map[string]any)["field_key"])
}

func TestSettingsRatesBodyRefusalsNameTheField(t *testing.T) {
	const rates = "/api/v1/exchange-rates"
	serveRefusals(t, []refusal{
		{name: "a body that does not parse", method: http.MethodPut, path: rates, body: `{"record_version":`, status: 400, code: "VALIDATION_FAILED"},
		{name: "an unknown field in the body", method: http.MethodPut, path: rates, body: `{"record_version":1,"rates":[],"colour":"red"}`, status: 400, code: "VALIDATION_FAILED", field: "colour"},
		{name: "an unknown field in a rate", method: http.MethodPut, path: rates, body: `{"record_version":1,"rates":[{"currency":"INR","rate":"0.044","as_of":"2026-12-01","source":"Finance","colour":"red"}]}`, status: 400, code: "VALIDATION_FAILED", field: "colour"},
		{name: "no record version", method: http.MethodPut, path: rates, body: `{"rates":[]}`, status: 400, code: "VALIDATION_FAILED", field: "record_version"},
		{name: "no rates list", method: http.MethodPut, path: rates, body: `{"record_version":1}`, status: 400, code: "VALIDATION_FAILED", field: "rates"},
		{name: "a rate without currency", method: http.MethodPut, path: rates, body: `{"record_version":1,"rates":[{"rate":"0.044","as_of":"2026-12-01","source":"Finance"}]}`, status: 400, code: "VALIDATION_FAILED", field: "rates[0].currency"},
		{name: "a rate without rate", method: http.MethodPut, path: rates, body: `{"record_version":1,"rates":[{"currency":"INR","as_of":"2026-12-01","source":"Finance"}]}`, status: 400, code: "VALIDATION_FAILED", field: "rates[0].rate"},
		{name: "a rate without as_of", method: http.MethodPut, path: rates, body: `{"record_version":1,"rates":[{"currency":"INR","rate":"0.044","source":"Finance"}]}`, status: 400, code: "VALIDATION_FAILED", field: "rates[0].as_of"},
		{name: "a rate without source", method: http.MethodPut, path: rates, body: `{"record_version":1,"rates":[{"currency":"INR","rate":"0.044","as_of":"2026-12-01"}]}`, status: 400, code: "VALIDATION_FAILED", field: "rates[0].source"},
		{name: "a rate that is a number", method: http.MethodPut, path: rates, body: `{"record_version":1,"rates":[{"currency":"INR","rate":0.044,"as_of":"2026-12-01","source":"Finance"}]}`, status: 400, code: "VALIDATION_FAILED"},
	})
}
