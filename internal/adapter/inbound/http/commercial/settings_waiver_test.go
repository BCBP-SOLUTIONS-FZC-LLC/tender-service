package commercial

import (
	"context"
	"encoding/json"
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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	commercialmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/commercial"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
)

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

func TestSettingsGetShowsTheWaiverReasonOnlyWhenThereIsOne(t *testing.T) {
	open, tenant := uuid.New(), uuid.New()
	sealed := []port.Protected{{Table: "two_person_rule_waiver", RowID: open, Ciphertext: "vault:v1:x"}}
	cases := []struct {
		name       string
		stored     commercial.Settings
		wire       func(store *commercialmocks.MockSettingsStore, crypto *mocks.MockEncrypter)
		wantReason string
	}{
		{name: "the rule is off with a waiver open", stored: commercial.Settings{TwoPersonRuleWaiverID: &open}, wantReason: "on leave",
			wire: func(store *commercialmocks.MockSettingsStore, crypto *mocks.MockEncrypter) {
				store.EXPECT().Waiver(gomock.Any(), tenant, open).Return(commercial.Waiver{ID: open, Protected: "vault:v1:x"}, nil)
				crypto.EXPECT().Decrypt(gomock.Any(), tenant, sealed).Return([][]byte{[]byte(`{"reason":"on leave"}`)}, nil)
			}},
		{name: "the rule is on", stored: commercial.Settings{TwoPersonRule: true},
			wire: func(*commercialmocks.MockSettingsStore, *mocks.MockEncrypter) {}},
		{name: "the open waiver's reason was erased", stored: commercial.Settings{TwoPersonRuleWaiverID: &open},
			wire: func(store *commercialmocks.MockSettingsStore, crypto *mocks.MockEncrypter) {
				store.EXPECT().Waiver(gomock.Any(), tenant, open).Return(commercial.Waiver{ID: open, Protected: "vault:v1:x"}, nil)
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
