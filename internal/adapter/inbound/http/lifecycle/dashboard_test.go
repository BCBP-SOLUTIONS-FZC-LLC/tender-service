package lifecycle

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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

func TestBatchIDs(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	got, err := batchIDs(a.String() + ",bad," + b.String() + "," + a.String())
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{a, b}, got, "duplicates and malformed ids are dropped")

	_, err = batchIDs(strings.Repeat(a.String()+",", 50) + a.String())
	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.BatchTooLarge, e.Code)

	_, err = batchIDs("")
	e, ok = errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.ValidationFailed, e.Code)
}

func TestBatchRouteAnswersAStoreFailureAsAServerError(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, cache := lifecyclemocks.NewMockStore(ctrl), mocks.NewMockCache(ctrl)
	cache.EXPECT().HashGet(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	cache.EXPECT().GetMany(gomock.Any(), gomock.Any()).Return(nil)
	store.EXPECT().TendersByIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, errors.New("database down"))
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: 1, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Dashboard: svclc.NewDashboard(svclc.NewAccess(nil, nil, store), store, nil, cache)}),
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/tenders:batch?ids="+uuid.NewString(), nil)
	req.Header.Set("x-tenant-id", uuid.NewString())
	req.Header.Set("x-user-id", uuid.NewString())
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	assert.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
}
