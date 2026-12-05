package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

const (
	delegation = "cluster.local/ns/delegation/sa/delegation"
	operator   = "cluster.local/ns/ops/sa/tooling"
)

func internalAPI(t *testing.T) (*lifecyclemocks.MockStore, *mocks.MockOutbox, http.Handler) {
	t.Helper()
	ctrl := gomock.NewController(t)
	store, out := lifecyclemocks.NewMockStore(ctrl), mocks.NewMockOutbox(ctrl)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	r, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "dev", DeployedPhase: 1, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Internal: svclc.NewInternal(tx, store, out), Callers: Callers{Delegation: delegation, Operator: operator}}),
	})
	require.NoError(t, err)
	return store, out, r
}

func callInternal(h http.Handler, method, path, tenant, principal string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("x-tenant-id", tenant)
	req.Header.Set("x-user-id", "iam-system")
	req.Header.Set("x-tenant-roles", "iam-system")
	req.Header.Set("x-forwarded-client-cert", `By=spiffe://cluster.local/ns/tender/sa/tender;URI=spiffe://`+principal)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestTenderExists(t *testing.T) {
	store, _, h := internalAPI(t)
	tenant, tender := uuid.New(), uuid.New()
	store.EXPECT().Exists(gomock.Any(), tenant, tender).Return(true, false, nil)
	base := "/api/v1/internal/tenants/" + tenant.String() + "/tenders/"

	w := callInternal(h, http.MethodGet, base+tender.String()+"/exists", tenant.String(), delegation)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.JSONEq(t, `{"exists":true,"live":false}`, w.Body.String(), "a terminal Tender exists and is not live")

	w = callInternal(h, http.MethodGet, base+"not-a-uuid/exists", tenant.String(), delegation)
	assert.JSONEq(t, `{"exists":false,"live":false}`, w.Body.String(), "a malformed id does not exist")

	w = callInternal(h, http.MethodGet, base+tender.String()+"/exists", tenant.String(), operator)
	assert.Equal(t, http.StatusForbidden, w.Code, "only the Delegation Service is admitted")
}

func TestRestrictionRepublish(t *testing.T) {
	store, out, h := internalAPI(t)
	tenant := uuid.New()
	store.EXPECT().RestrictedForRepublish(gomock.Any(), tenant, uuid.Nil, gomock.Any()).Return(map[uuid.UUID]int64{uuid.New(): 4, uuid.New(): 9}, nil)
	store.EXPECT().GetForUpdate(gomock.Any(), tenant, gomock.Any()).Return(lifecycle.Tender{}, nil).Times(2)
	out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, evs ...port.Event) error {
		assert.Len(t, evs, 2)
		assert.Equal(t, "TenderRestricted", evs[0].Type)
		return nil
	})
	w := callInternal(h, http.MethodPost, "/api/v1/internal/tenants/"+tenant.String()+"/restrictions:republish", tenant.String(), operator)
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	var body map[string]int
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, 2, body["tender_count"])
}

func TestInternalRoutesAnswerAStoreFailureAsAServerError(t *testing.T) {
	store, _, h := internalAPI(t)
	tenant, tender := uuid.New(), uuid.New()
	store.EXPECT().Exists(gomock.Any(), tenant, tender).Return(false, false, errors.New("database down"))
	store.EXPECT().RestrictedForRepublish(gomock.Any(), tenant, uuid.Nil, gomock.Any()).Return(nil, errors.New("database down"))
	base := "/api/v1/internal/tenants/" + tenant.String()

	w := callInternal(h, http.MethodGet, base+"/tenders/"+tender.String()+"/exists", tenant.String(), delegation)
	assert.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
	w = callInternal(h, http.MethodPost, base+"/restrictions:republish", tenant.String(), operator)
	assert.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
}
