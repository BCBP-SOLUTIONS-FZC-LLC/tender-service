package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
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

func lifecycleBatchGet(t *testing.T, dash *svclc.Dashboard, query string) *httptest.ResponseRecorder {
	t.Helper()
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: 1, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Dashboard: dash}),
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/tenders:batch?ids="+query, nil)
	req.Header.Set("x-tenant-id", uuid.NewString())
	req.Header.Set("x-user-id", uuid.NewString())
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func TestBatchRoute_OnlyMalformedIDs_AnswersAnEmptyPage(t *testing.T) {
	cases := []struct {
		name string
		ids  string
	}{
		{name: "a word", ids: "foo"},
		{name: "only separators", ids: ","},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			store, cache := lifecyclemocks.NewMockStore(ctrl), mocks.NewMockCache(ctrl)
			cache.EXPECT().HashGet(gomock.Any(), gomock.Any(), gomock.Any()).Return(map[string][]byte{}).AnyTimes()
			cache.EXPECT().GetMany(gomock.Any(), gomock.Any()).Return(map[string][]byte{}).AnyTimes()
			cache.EXPECT().HashSet(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
			dash := svclc.NewDashboard(svclc.NewAccess(nil, nil, store), store, nil, cache)

			w := lifecycleBatchGet(t, dash, tc.ids)

			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var body struct {
				Items []any  `json:"items"`
				AsOf  string `json:"as_of"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			assert.NotNil(t, body.Items)
			assert.Empty(t, body.Items)
			_, err := time.Parse(time.RFC3339Nano, body.AsOf)
			assert.NoError(t, err, "as_of is the request time")
		})
	}
}

func TestBatchRoute_DepartmentCatalogueDown_Returns503(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, engine, cache := lifecyclemocks.NewMockStore(ctrl), lifecyclemocks.NewMockWorkflowEngine(ctrl), mocks.NewMockCache(ctrl)
	depts := mocks.NewMockSystemDepartments(ctrl)
	cache.EXPECT().HashGet(gomock.Any(), gomock.Any(), gomock.Any()).Return(map[string][]byte{})
	cache.EXPECT().GetMany(gomock.Any(), gomock.Any()).Return(map[string][]byte{})
	store.EXPECT().TendersByIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return([]lifecycle.Tender{{ID: uuid.New(), State: lifecycle.StateActive}}, nil)
	engine.EXPECT().MyOpenSteps(gomock.Any(), gomock.Any()).Return(nil, true, nil)
	depts.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(access.SystemDepartments{}, errcode.New(errcode.DepartmentsUnavailable, ""))
	dash := svclc.NewDashboard(svclc.NewAccess(depts, mocks.NewMockGrants(ctrl), store), store, engine, cache)

	w := lifecycleBatchGet(t, dash, uuid.NewString())

	require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
	var problem map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem))
	assert.Equal(t, "DEPARTMENTS_UNAVAILABLE", problem["errorCode"])
}

func TestBatchRoute_LiveStagesOfAPackageAndOfAnOrdinaryStage_CountPackagesOneAndZero(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, engine, cache := lifecyclemocks.NewMockStore(ctrl), lifecyclemocks.NewMockWorkflowEngine(ctrl), mocks.NewMockCache(ctrl)
	tid, packageStage, plainStage, packageID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	cache.EXPECT().HashGet(gomock.Any(), gomock.Any(), gomock.Any()).Return(map[string][]byte{})
	cache.EXPECT().GetMany(gomock.Any(), gomock.Any()).Return(map[string][]byte{})
	cache.EXPECT().HashSet(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any())
	store.EXPECT().TendersByIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return([]lifecycle.Tender{{ID: tid, State: lifecycle.StateActive}}, nil)
	engine.EXPECT().MyOpenSteps(gomock.Any(), gomock.Any()).Return(nil, true, nil)
	store.EXPECT().LiveStages(gomock.Any(), gomock.Any(), []uuid.UUID{tid}).Return(map[uuid.UUID][]lifecycle.LiveStage{tid: {
		{ID: packageStage, TenderID: tid, Type: "subcontractor_procurement", State: "in_progress", PackageID: &packageID},
		{ID: plainStage, TenderID: tid, Type: "bid_preparation", State: "in_progress"},
	}}, nil)
	store.EXPECT().StagesOfInstances(gomock.Any(), gomock.Any(), gomock.Any()).Return(map[uuid.UUID]lifecycle.LiveStage{}, nil)
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: 1, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Dashboard: svclc.NewDashboard(svclc.NewAccess(nil, nil, store), store, engine, cache)}),
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/tenders:batch?ids="+tid.String(), nil)
	req.Header.Set("x-tenant-id", uuid.NewString())
	req.Header.Set("x-user-id", uuid.NewString())
	req.Header.Set("x-tenant-roles", "tender_admin")
	w := httptest.NewRecorder()

	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body struct {
		Items []struct {
			LiveStages []map[string]any `json:"live_stages"`
		} `json:"items"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.Len(t, body.Items, 1)
	counts := map[string]any{}
	for _, s := range body.Items[0].LiveStages {
		counts[s["stage_id"].(string)] = s["package_count"]
	}
	assert.Equal(t, map[string]any{packageStage.String(): float64(1), plainStage.String(): float64(0)}, counts)
}
