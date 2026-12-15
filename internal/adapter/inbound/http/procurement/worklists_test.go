package procurement

import (
	"context"
	"encoding/json"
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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	procmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/procurement"
	svcproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/procurement"
)

func TestWorkListRequestsRefusedBeforeTheService(t *testing.T) {
	issues := "/api/v1/tenders/" + uuid.NewString() + "/proposed-vendor-issues"
	list := "/api/v1/work-lists/procurement"
	serveRefusals(t, []refusal{
		{name: "an issue list cursor that is not base64", method: http.MethodGet, path: issues + "?cursor=!!", status: 400, code: "INVALID_CURSOR"},
		{name: "an issue list cursor with no keys", method: http.MethodGet, path: issues + "?cursor=e30", status: 400, code: "INVALID_CURSOR"},
		{name: "an issue list limit above 100", method: http.MethodGet, path: issues + "?limit=101", status: 400, code: "VALIDATION_FAILED", field: "limit"},
		{name: "a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/proposed-vendor-issues", status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a work list limit above 50", method: http.MethodGet, path: list + "?limit=51", status: 400, code: "VALIDATION_FAILED", field: "limit"},
		{name: "a work list limit of zero", method: http.MethodGet, path: list + "?limit=0", status: 400, code: "VALIDATION_FAILED", field: "limit"},
		{name: "a kind that is not listed", method: http.MethodGet, path: list + "?kind=other", status: 400, code: "VALIDATION_FAILED", field: "kind"},
		{name: "a horizon of zero", method: http.MethodGet, path: list + "?horizon_hours=0", status: 400, code: "VALIDATION_FAILED", field: "horizon_hours"},
		{name: "a horizon above 168", method: http.MethodGet, path: list + "?horizon_hours=169", status: 400, code: "VALIDATION_FAILED", field: "horizon_hours"},
		{name: "a horizon that is not a number", method: http.MethodGet, path: list + "?horizon_hours=a", status: 400, code: "VALIDATION_FAILED", field: "horizon_hours"},
		{name: "a work list cursor that is not base64", method: http.MethodGet, path: list + "?cursor=!!", status: 400, code: "INVALID_CURSOR"},
	})
}

func TestCursorOfAnotherKindIsRefused(t *testing.T) {
	closing := encodeCursor(&procurement.Cursor{Kind: procurement.KindClosingPackage, At: time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC), PackageID: uuid.New()})
	serveRefusals(t, []refusal{
		{name: "a closing cursor on the issue list", method: http.MethodGet,
			path: "/api/v1/tenders/" + uuid.NewString() + "/proposed-vendor-issues?cursor=" + *closing, status: 400, code: "INVALID_CURSOR"},
	})
}

type wlRouter struct {
	router  http.Handler
	store   *procmocks.MockWorkListStore
	dept    uuid.UUID
	tenant  uuid.UUID
	tenders *lifecyclemocks.MockTenderAccess
}

func newWlRouter(t *testing.T) *wlRouter {
	t.Helper()
	ctrl := gomock.NewController(t)
	w := &wlRouter{store: procmocks.NewMockWorkListStore(ctrl), dept: uuid.New(), tenant: uuid.New(), tenders: lifecyclemocks.NewMockTenderAccess(ctrl)}
	sys := mocks.NewMockSystemDepartments(ctrl)
	sys.EXPECT().Resolve(gomock.Any(), w.tenant).Return(access.SystemDepartments{Procurement: w.dept}, nil).AnyTimes()
	profiles := mocks.NewMockProfileSource(ctrl)
	prof, err := profile.Parse([]byte(`{}`))
	require.NoError(t, err)
	profiles.EXPECT().Latest(gomock.Any(), w.tenant).Return(prof, nil).AnyTimes()
	svc := svcproc.NewWorkLists(svcproc.WorkListDeps{
		Store: w.store, Tenders: w.tenders, SysDepts: sys, Profiles: profiles, Grants: mocks.NewMockGrants(ctrl), FlagHours: 72, Horizon: 36 * time.Hour,
	})
	r, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: builtPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{WorkLists: svc}),
	})
	require.NoError(t, err)
	w.router = r
	return w
}

func (w *wlRouter) get(path string, member bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("x-tenant-id", w.tenant.String())
	req.Header.Set("x-user-id", uuid.NewString())
	if member {
		req.Header.Set("x-departments", w.dept.String()+":preparator")
	}
	rec := httptest.NewRecorder()
	w.router.ServeHTTP(rec, req)
	return rec
}

func TestWorkListAnswersItemsAndACursorThatLeadsToTheNextPage(t *testing.T) {
	w := newWlRouter(t)
	due := time.Now().Add(time.Hour).UTC()
	closing := func() procurement.WorkItem {
		return procurement.WorkItem{Kind: procurement.KindClosingPackage, TenderID: uuid.New(), TenderTitle: "Bridge", PackageID: uuid.New(), PackageName: "Steel",
			Round: 1, OfferDueAt: &due, Outstanding: 2}
	}
	rows := []procurement.WorkItem{closing(), closing()}
	var after *procurement.Cursor
	w.store.EXPECT().ClosingPackages(gomock.Any(), w.tenant, gomock.Any(), after, 2).Return(rows, nil)

	rec := w.get("/api/v1/work-lists/procurement?kind=closing_package&limit=1&horizon_hours=48", true)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var page struct {
		Items      []map[string]any `json:"items"`
		NextCursor *string          `json:"next_cursor"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page))
	require.Len(t, page.Items, 1)
	assert.Equal(t, "closing_package", page.Items[0]["kind"])
	assert.Equal(t, float64(2), page.Items[0]["outstanding_count"])
	assert.Equal(t, true, page.Items[0]["flagged"])
	assert.NotContains(t, page.Items[0], "document_version_id")
	require.NotNil(t, page.NextCursor)

	cur := rows[0].CursorOf()
	w.store.EXPECT().ClosingPackages(gomock.Any(), w.tenant, gomock.Any(), &cur, 2).Return(rows[1:], nil)
	next := w.get("/api/v1/work-lists/procurement?kind=closing_package&limit=1&cursor="+*page.NextCursor, true)
	require.Equal(t, http.StatusOK, next.Code, next.Body.String())
	assert.Contains(t, next.Body.String(), rows[1].PackageID.String())
	assert.Contains(t, next.Body.String(), `"next_cursor":null`)
}

func TestWorkListRefusesACallerOutsideProcurement(t *testing.T) {
	w := newWlRouter(t)

	rec := w.get("/api/v1/work-lists/procurement", false)

	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Body.String(), "ROLE_INSUFFICIENT")
}

func TestProposedIssuesAnswerThePairsOfTheTender(t *testing.T) {
	w := newWlRouter(t)
	tender := uuid.New()
	due := time.Now().Add(100 * time.Hour).UTC()
	row := procurement.WorkItem{
		Kind: procurement.KindProposedIssue, TenderID: tender, TenderTitle: "Bridge", PackageID: uuid.New(), PackageName: "Steel", Round: 1, OfferDueAt: &due,
		DocumentVersionID: uuid.New(), DocumentName: "Addendum 1", ReceivedAt: time.Now().UTC(), PackageState: procurement.PackageIssued,
	}
	w.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), tender, access.LevelView, false).Return(lifecycle.Tender{}, nil)
	w.store.EXPECT().ProposedIssues(gomock.Any(), w.tenant, &tender, []string{"addendum"}, nil, 51).Return([]procurement.WorkItem{row}, nil)

	rec := w.get("/api/v1/tenders/"+tender.String()+"/proposed-vendor-issues", true)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var page struct {
		Items []map[string]any `json:"items"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page))
	require.Len(t, page.Items, 1)
	assert.Equal(t, row.DocumentVersionID.String(), page.Items[0]["document_version_id"])
	assert.Equal(t, "issued", page.Items[0]["package_state"])
	assert.Equal(t, false, page.Items[0]["unconfirmed_flag"], "due in 100 hours is outside the 72 hour window")
	assert.Equal(t, "Addendum 1", page.Items[0]["document_name"])
}

func TestProposedIssuesOfACallerOutsideProcurementAnswer403(t *testing.T) {
	w := newWlRouter(t)

	rec := w.get("/api/v1/tenders/"+uuid.NewString()+"/proposed-vendor-issues", false)

	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "ROLE_INSUFFICIENT")
}

func TestWorkListAnswersAProposedIssueWithItsDocumentAndNoDueDate(t *testing.T) {
	w := newWlRouter(t)
	row := procurement.WorkItem{
		Kind: procurement.KindProposedIssue, TenderID: uuid.New(), PackageID: uuid.New(), DocumentVersionID: uuid.New(),
		ReceivedAt: time.Now().UTC(), PackageState: procurement.PackageDrafting,
	}
	w.store.EXPECT().ProposedIssues(gomock.Any(), w.tenant, nil, []string{"addendum"}, nil, 51).Return([]procurement.WorkItem{row}, nil)

	rec := w.get("/api/v1/work-lists/procurement?kind=proposed_issue", true)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var page struct {
		Items []map[string]any `json:"items"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page))
	require.Len(t, page.Items, 1)
	assert.Equal(t, row.DocumentVersionID.String(), page.Items[0]["document_version_id"], "§5.2.5.3.2 a proposed issue names its document")
	assert.NotContains(t, page.Items[0], "outstanding_count")
	assert.NotContains(t, page.Items[0], "due_at", "§5.2.5.3.2 a drafting Package with no due date writes none")
}
