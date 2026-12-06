package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

func TestBindingListRoute(t *testing.T) {
	cases := []struct {
		name   string
		reads  func(tenant uuid.UUID) ([]lifecycle.Binding, error)
		status int
		check  func(t *testing.T, w *httptest.ResponseRecorder)
	}{
		{
			name: "many bindings are all returned in one response with no cursor or link",
			reads: func(uuid.UUID) ([]lifecycle.Binding, error) {
				out := make([]lifecycle.Binding, 250)
				for i := range out {
					out[i] = lifecycle.Binding{WorkflowID: uuid.New(), StageType: "generic", RecordVersion: 1,
						UpdatedAt: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
				}
				return out, nil
			},
			status: http.StatusOK,
			check: func(t *testing.T, w *httptest.ResponseRecorder) {
				var body map[string]any
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
				assert.Len(t, body["items"], 250)
				assert.Len(t, body, 1, "items is the whole body: no limit, cursor or next link")
				assert.Empty(t, w.Header().Get("Link"))
			},
		},
		{
			name:   "a failed database read is a server error without the cause",
			reads:  func(uuid.UUID) ([]lifecycle.Binding, error) { return nil, errors.New("connection reset by peer") },
			status: http.StatusInternalServerError,
			check: func(t *testing.T, w *httptest.ResponseRecorder) {
				var problem map[string]any
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem))
				assert.Equal(t, "INTERNAL_ERROR", problem["errorCode"])
				assert.NotContains(t, w.Body.String(), "connection reset")
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)
			tenant := uuid.New()
			store := lifecyclemocks.NewMockBindingStore(ctrl)
			store.EXPECT().Bindings(gomock.Any(), tenant).DoAndReturn(
				func(_ context.Context, id uuid.UUID) ([]lifecycle.Binding, error) { return tc.reads(id) })
			router, err := web.NewRouter(web.Config{
				Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
				AppEnv: "test", DeployedPhase: 1, DB: web.PingFunc(func(context.Context) error { return nil }),
				Routes: Routes(Services{Bindings: svclc.NewBindings(nil, store, nil, nil)}),
			})
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodGet, "/api/v1/stage-bindings", nil)
			req.Header.Set("x-tenant-id", tenant.String())
			req.Header.Set("x-user-id", uuid.NewString())
			req.Header.Set("x-tenant-roles", "tender_admin")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			tc.check(t, w)
		})
	}
}
