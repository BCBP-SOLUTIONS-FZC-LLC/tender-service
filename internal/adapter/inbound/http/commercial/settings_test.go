package commercial

import (
	"context"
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
