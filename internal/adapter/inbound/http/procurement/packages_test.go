package procurement

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	procmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/procurement"
	portproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/procurement"
	svcproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func TestPackageRequestsRefusedBeforeTheService(t *testing.T) {
	base := "/api/v1/tenders/" + uuid.NewString() + "/packages"
	item := base + "/" + uuid.NewString()
	key := []string{"Idempotency-Key", "k1"}
	dept := `"owning_department_id":"` + uuid.NewString() + `"`
	serveRefusals(t, []refusal{
		{name: "a list cursor that is not an offset", method: http.MethodGet, path: base + "?cursor=eA", status: 400, code: "INVALID_CURSOR"},
		{name: "a list state that is not a Package state", method: http.MethodGet, path: base + "?state=open", status: 400,
			code: "VALIDATION_FAILED", field: "state"},
		{name: "a list limit above 100", method: http.MethodGet, path: base + "?limit=101", status: 400, code: "VALIDATION_FAILED", field: "limit"},
		{name: "a creation without a key", method: http.MethodPost, path: base, body: `{"name":"Steel",` + dept + `}`, status: 400,
			code: "IDEMPOTENCY_KEY_REQUIRED"},
		{name: "a creation without a name", method: http.MethodPost, path: base, body: `{` + dept + `}`, status: 400,
			code: "VALIDATION_FAILED", field: "name", headers: key},
		{name: "a creation name of 201 characters", method: http.MethodPost, path: base,
			body: `{"name":"` + strings.Repeat("a", 201) + `",` + dept + `}`, status: 400, code: "VALIDATION_FAILED", field: "name", headers: key},
		{name: "a creation without a department", method: http.MethodPost, path: base, body: `{"name":"Steel"}`, status: 400,
			code: "VALIDATION_FAILED", field: "owning_department_id", headers: key},
		{name: "a creation with an unknown field", method: http.MethodPost, path: base, body: `{"name":"Steel",` + dept + `,"ordinal":3}`,
			status: 400, code: "VALIDATION_FAILED", field: "ordinal", headers: key},
		{name: "an update without a version", method: http.MethodPatch, path: item, body: `{"name":"Steel"}`, status: 400,
			code: "VALIDATION_FAILED", field: "record_version"},
		{name: "an update to an empty name", method: http.MethodPatch, path: item, body: `{"record_version":1,"name":""}`, status: 400,
			code: "VALIDATION_FAILED", field: "name"},
		{name: "a creation that is not JSON", method: http.MethodPost, path: base, body: `x`, status: 415, code: "UNSUPPORTED_MEDIA_TYPE",
			headers: []string{"Idempotency-Key", "k1", "Content-Type", "text/plain"}},
		{name: "an update that is not JSON", method: http.MethodPatch, path: item, body: `x`, status: 415, code: "UNSUPPORTED_MEDIA_TYPE",
			headers: []string{"Content-Type", "text/plain"}},
		{name: "an update with a malformed due date", method: http.MethodPatch, path: item, body: `{"record_version":1,"offer_due_at":"soon"}`,
			status: 400, code: "VALIDATION_FAILED", field: "offer_due_at"},
	})
}

// pkgHTTP is the Package routes over a Packages service whose ports are mocks. Every transaction runs its function in
// place, no idempotency key is held, and the Tender is Submitted.
type pkgHTTP struct {
	router http.Handler
	svc    *svcproc.Packages
	store  *procmocks.MockPackageStore
	issues *procmocks.MockVendorIssues
	inv    *procmocks.MockInvitationEffects
	stages *lifecyclemocks.MockServiceStages
	tender uuid.UUID
	tenant uuid.UUID
	dept   uuid.UUID
}

var pkgAt = time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)

func newPkgHTTP(t *testing.T) *pkgHTTP {
	t.Helper()
	ctrl := gomock.NewController(t)
	h := &pkgHTTP{
		store: procmocks.NewMockPackageStore(ctrl), issues: procmocks.NewMockVendorIssues(ctrl), inv: procmocks.NewMockInvitationEffects(ctrl),
		stages: lifecyclemocks.NewMockServiceStages(ctrl), tender: uuid.New(), tenant: uuid.New(), dept: uuid.New(),
	}
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	keys := mocks.NewMockIdempotencyStore(ctrl)
	keys.EXPECT().Lookup(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	keys.EXPECT().Claim(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	keys.EXPECT().Complete(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
	open := lifecycle.Tender{ID: h.tender, State: lifecycle.StateSubmitted}
	tenders.EXPECT().Load(gomock.Any(), gomock.Any(), h.tender, gomock.Any(), gomock.Any()).Return(open, nil).AnyTimes()
	tenders.EXPECT().Lock(gomock.Any(), gomock.Any(), h.tender).Return(open, nil).AnyTimes()
	sys := mocks.NewMockSystemDepartments(ctrl)
	sys.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(access.SystemDepartments{Procurement: h.dept}, nil).AnyTimes()
	depts := mocks.NewMockDepartmentDirectory(ctrl)
	depts.EXPECT().Active(gomock.Any(), gomock.Any()).Return(map[uuid.UUID]string{h.dept: "Procurement"}, nil).AnyTimes()
	h.store.EXPECT().ApprovedPackageListCandidates(gomock.Any(), gomock.Any(), h.tender).Return(nil, nil).AnyTimes()
	h.issues.EXPECT().VendorIssues(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	log := mocks.NewMockEvidenceLog(ctrl)
	log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		return evidence.Entry{}, nil
	}).AnyTimes()
	h.svc = svcproc.NewPackages(svcproc.PackageDeps{
		Tx: tx, Store: h.store, Issues: h.issues, Tenders: tenders, SysDepts: sys, Departments: depts, Profiles: mocks.NewMockProfileSource(ctrl),
		Stages: h.stages, Invitations: h.inv, Evidence: log, Writes: write.NewRunner(tx, keys),
	})
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: builtPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Packages: h.svc}),
	})
	require.NoError(t, err)
	h.router = router
	return h
}

func (h *pkgHTTP) do(method, path, body string, admin bool, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/v1/tenders/"+h.tender.String()+path, strings.NewReader(body))
	req.Header.Set("x-tenant-id", h.tenant.String())
	req.Header.Set("x-user-id", uuid.NewString())
	req.Header.Set("x-departments", h.dept.String()+":approver")
	if admin {
		req.Header.Set("x-tenant-roles", identity.RoleTenderAdmin)
	}
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	h.router.ServeHTTP(w, req)
	return w
}

func (h *pkgHTTP) stored(state procurement.PackageState, version int64) procurement.Package {
	due := pkgAt.Add(30 * 24 * time.Hour)
	return procurement.Package{
		ID: uuid.New(), TenantID: h.tenant, TenderID: h.tender, Ordinal: 2, Name: "Steel", OwningDepartmentID: h.dept, State: state, Round: 1,
		OfferDueAt: &due, Invited: 3, Responded: 1, Outstanding: 2, RecordVersion: version, UpdatedAt: pkgAt,
	}
}

func TestPackageListPagesByOrdinalAndFiltersByState(t *testing.T) {
	h := newPkgHTTP(t)
	first, second := h.stored(procurement.PackageDrafting, 1), h.stored(procurement.PackageDrafting, 1)
	first.Ordinal, second.Ordinal = 1, 2
	h.store.EXPECT().List(gomock.Any(), gomock.Any(), h.tender, gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, f portproc.PackageFilter) ([]procurement.Package, error) {
			assert.Equal(t, 2, f.Limit, "a page of 1 reads 2")
			require.NotNil(t, f.State)
			assert.Equal(t, procurement.PackageDrafting, *f.State, "§5.2.5.1.1 the state filter reaches the store")
			assert.Nil(t, f.AfterOrdinal)
			return []procurement.Package{first, second}, nil
		})

	w := h.do(http.MethodGet, "/packages?limit=1&state=drafting", "", false)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got := decodeItem(t, w)
	items := got["items"].([]any)
	require.Len(t, items, 1)
	assert.Equal(t, "Steel", items[0].(map[string]any)["name"])
	assert.NotContains(t, items[0], "issues", "§5.2.5.1.1 a list row carries no issues")
	assert.EqualValues(t, 2, items[0].(map[string]any)["outstanding_count"])
	cursor, _ := got["next_cursor"].(string)
	require.NotEmpty(t, cursor)

	h.store.EXPECT().List(gomock.Any(), gomock.Any(), h.tender, gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, f portproc.PackageFilter) ([]procurement.Package, error) {
			require.NotNil(t, f.AfterOrdinal)
			assert.Equal(t, 1, *f.AfterOrdinal, "the cursor is the ordinal of the last Package of the previous page")
			return []procurement.Package{second}, nil
		})
	w = h.do(http.MethodGet, "/packages?cursor="+cursor, "", false)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Nil(t, decodeItem(t, w)["next_cursor"])
}

func TestPackageGetAnswersThePackageWithItsIssues(t *testing.T) {
	h := newPkgHTTP(t)
	p := h.stored(procurement.PackageIssued, 5)
	h.store.EXPECT().Get(gomock.Any(), gomock.Any(), h.tender, p.ID).Return(p, nil)

	w := h.do(http.MethodGet, "/packages/"+p.ID.String(), "", false)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got := decodeItem(t, w)
	assert.Equal(t, p.ID.String(), got["id"])
	assert.Equal(t, "issued", got["state"])
	assert.EqualValues(t, 5, got["record_version"])
	assert.Contains(t, got, "issues", "§5.2.5.1.3 the single read carries the issues")
}

func TestPackageGetOfAMissingPackageAnswers404(t *testing.T) {
	h := newPkgHTTP(t)
	id := uuid.New()
	h.store.EXPECT().Get(gomock.Any(), gomock.Any(), h.tender, id).Return(procurement.Package{}, procurement.ErrNotFound)

	w := h.do(http.MethodGet, "/packages/"+id.String(), "", false)

	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Equal(t, "PACKAGE_NOT_FOUND", decodeItem(t, w)["errorCode"])
}

func TestPackageListRefusalOfTheServiceIsRendered(t *testing.T) {
	h := newPkgHTTP(t)
	h.store.EXPECT().List(gomock.Any(), gomock.Any(), h.tender, gomock.Any()).Return(nil, errcode.New(errcode.TenderNotFound, ""))

	w := h.do(http.MethodGet, "/packages", "", false)

	assert.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
	assert.Equal(t, "TENDER_NOT_FOUND", decodeItem(t, w)["errorCode"])
}

func TestPackageCreateAnswers201WithTheNewPackage(t *testing.T) {
	h := newPkgHTTP(t)
	h.store.EXPECT().Insert(gomock.Any(), gomock.Any(), gomock.Any(), h.tender, gomock.Any()).DoAndReturn(
		func(_ context.Context, id, _, _ uuid.UUID, in procurement.NewPackage) (procurement.Package, error) {
			assert.Equal(t, "Steel", in.Name)
			assert.Equal(t, h.dept, in.OwningDepartmentID)
			p := h.stored(procurement.PackageDrafting, 1)
			p.ID = id
			return p, nil
		})
	h.store.EXPECT().Get(gomock.Any(), gomock.Any(), h.tender, gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _, id uuid.UUID) (procurement.Package, error) {
			p := h.stored(procurement.PackageDrafting, 1)
			p.ID = id
			return p, nil
		})

	w := h.do(http.MethodPost, "/packages", `{"name":"Steel","owning_department_id":"`+h.dept.String()+`"}`, false, "Idempotency-Key", "k-1")

	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	got := decodeItem(t, w)
	assert.Equal(t, "Steel", got["name"])
	assert.Equal(t, "drafting", got["state"])
	assert.NotEmpty(t, got["id"])
}

func TestPackageCreateRefusalOfTheServiceIsRendered(t *testing.T) {
	h := newPkgHTTP(t)
	other := uuid.New()

	w := h.do(http.MethodPost, "/packages", `{"name":"Steel","owning_department_id":"`+other.String()+`"}`, false, "Idempotency-Key", "k-2")

	assert.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())
	assert.Equal(t, "PACKAGE_REFERENCE_INVALID", decodeItem(t, w)["errorCode"])
	assert.Contains(t, w.Body.String(), "owning_department_id")
}

func TestPackageUpdateAnswers200WithTheEditedPackage(t *testing.T) {
	h := newPkgHTTP(t)
	p := h.stored(procurement.PackageDrafting, 2)
	h.store.EXPECT().Get(gomock.Any(), gomock.Any(), h.tender, p.ID).Return(p, nil).Times(2)
	h.store.EXPECT().GetForUpdate(gomock.Any(), gomock.Any(), h.tender, p.ID).Return(p, nil)
	h.store.EXPECT().Update(gomock.Any(), gomock.Any(), p.ID, int64(2), gomock.Any()).Return(nil)

	w := h.do(http.MethodPatch, "/packages/"+p.ID.String(), `{"record_version":2,"name":"Steel B"}`, false)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.EqualValues(t, 2, decodeItem(t, w)["record_version"])
}

func TestPackageUpdateWithAStaleVersionAnswers409(t *testing.T) {
	h := newPkgHTTP(t)
	p := h.stored(procurement.PackageDrafting, 5)
	h.store.EXPECT().Get(gomock.Any(), gomock.Any(), h.tender, p.ID).Return(p, nil)

	w := h.do(http.MethodPatch, "/packages/"+p.ID.String(), `{"record_version":2,"name":"Steel B"}`, false)

	assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", decodeItem(t, w)["errorCode"])
}

func TestPackageAbandonAnswers200WithTheAbandonedPackage(t *testing.T) {
	h := newPkgHTTP(t)
	p := h.stored(procurement.PackageIssued, 3)
	gone := p
	gone.State = procurement.PackageAbandoned
	h.store.EXPECT().Get(gomock.Any(), gomock.Any(), h.tender, p.ID).Return(p, nil)
	h.store.EXPECT().Get(gomock.Any(), gomock.Any(), h.tender, p.ID).Return(gone, nil)
	h.store.EXPECT().GetForUpdate(gomock.Any(), gomock.Any(), h.tender, p.ID).Return(p, nil)
	h.store.EXPECT().Abandon(gomock.Any(), gomock.Any(), p.ID).Return(nil)
	h.inv.EXPECT().WithdrawOpen(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), h.tender, []uuid.UUID{p.ID}).Return(nil)
	h.stages.EXPECT().EndPackageStages(gomock.Any(), gomock.Any(), h.tender, p.ID, gomock.Any(), procurement.CausePackageAbandoned).Return(nil)

	w := h.do(http.MethodPost, "/packages/"+p.ID.String()+"/abandon", `{"record_version":3}`, true, "Idempotency-Key", "k-3")

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "abandoned", decodeItem(t, w)["state"])
}

func TestPackageAbandonByACallerWhoIsNotATenderAdminAnswers403(t *testing.T) {
	h := newPkgHTTP(t)

	w := h.do(http.MethodPost, "/packages/"+uuid.NewString()+"/abandon", `{"record_version":3}`, false, "Idempotency-Key", "k-4")

	assert.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	assert.Equal(t, "ROLE_INSUFFICIENT", decodeItem(t, w)["errorCode"])
}

func TestPackageRetenderAnswers200WithThePackageInItsNextRound(t *testing.T) {
	h := newPkgHTTP(t)
	p := h.stored(procurement.PackageOffersReceived, 4)
	next := p
	next.State, next.Round = procurement.PackageDrafting, 2
	h.store.EXPECT().Get(gomock.Any(), gomock.Any(), h.tender, p.ID).Return(p, nil)
	h.store.EXPECT().Get(gomock.Any(), gomock.Any(), h.tender, p.ID).Return(next, nil)
	h.store.EXPECT().GetForUpdate(gomock.Any(), gomock.Any(), h.tender, p.ID).Return(p, nil)
	h.store.EXPECT().Retender(gomock.Any(), gomock.Any(), p.ID, gomock.Any()).Return(2, nil)

	w := h.do(http.MethodPost, "/packages/"+p.ID.String()+"/retender", `{"record_version":4}`, false, "Idempotency-Key", "k-5")

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got := decodeItem(t, w)
	assert.Equal(t, "drafting", got["state"])
	assert.EqualValues(t, 2, got["round"])
}

func TestIssuedPackageReadsThePackageAfterTheIssue(t *testing.T) {
	h := newPkgHTTP(t)
	p := h.stored(procurement.PackageIssued, 6)
	h.store.EXPECT().Get(gomock.Any(), gomock.Any(), h.tender, p.ID).Return(p, nil)
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil).WithContext(identity.With(context.Background(),
		identity.Identity{TenantID: h.tenant, UserID: uuid.New()}))

	out, err := IssuedPackage(h.svc)(c, h.tender, p.ID)

	require.NoError(t, err)
	assert.Equal(t, "issued", string(out["state"].(procurement.PackageState)), "§7.5.2 step 10")
	assert.Contains(t, out, "issues")

	h.store.EXPECT().Get(gomock.Any(), gomock.Any(), h.tender, p.ID).Return(procurement.Package{}, procurement.ErrNotFound)
	_, err = IssuedPackage(h.svc)(c, h.tender, p.ID)
	require.Error(t, err, "§7.5.2 step 10 a Package that cannot be read fails the issue's answer")
}
