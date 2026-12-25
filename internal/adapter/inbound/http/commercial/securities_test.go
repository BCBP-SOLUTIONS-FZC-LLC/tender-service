package commercial

import (
	"context"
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
	domaincomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	commercialmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/commercial"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func TestSecurityRequestsRefusedBeforeTheService(t *testing.T) {
	base := "/api/v1/tenders/" + uuid.NewString() + "/securities"
	item := base + "/" + uuid.NewString()
	key := []string{"Idempotency-Key", "k1"}
	long := strings.Repeat("x", 301)
	serveRefusals(t, []refusal{
		{name: "a creation without a key", method: http.MethodPost, path: base, body: `{"kind":"bid_bond"}`, status: 400, code: "IDEMPOTENCY_KEY_REQUIRED"},
		{name: "a creation without a kind", method: http.MethodPost, path: base, body: `{}`, status: 400, code: "VALIDATION_FAILED", field: "kind", headers: key},
		{name: "a creation of an unknown kind", method: http.MethodPost, path: base, body: `{"kind":"warranty"}`, status: 400, code: "VALIDATION_FAILED",
			field: "kind", headers: key},
		{name: "a creation with an amount that is no money", method: http.MethodPost, path: base, body: `{"kind":"bid_bond","amount":"1.234","currency":"AED"}`,
			status: 400, code: "VALIDATION_FAILED", field: "amount", headers: key},
		{name: "a creation with an amount of zero", method: http.MethodPost, path: base, body: `{"kind":"bid_bond","amount":"0.00","currency":"AED"}`,
			status: 400, code: "VALIDATION_FAILED", field: "amount", headers: key},
		{name: "a creation with a currency in lower case", method: http.MethodPost, path: base, body: `{"kind":"bid_bond","amount":"5.00","currency":"aed"}`,
			status: 400, code: "VALIDATION_FAILED", field: "currency", headers: key},
		{name: "a creation with a beneficiary over 300 characters", method: http.MethodPost, path: base,
			body: `{"kind":"bid_bond","beneficiary":"` + long + `"}`, status: 400, code: "VALIDATION_FAILED", field: "beneficiary", headers: key},
		{name: "a creation with an issuer over 300 characters", method: http.MethodPost, path: base,
			body: `{"kind":"bid_bond","issuer":"` + long + `"}`, status: 400, code: "VALIDATION_FAILED", field: "issuer", headers: key},
		{name: "a creation with a form over 300 characters", method: http.MethodPost, path: base,
			body: `{"kind":"bid_bond","required_form":"` + long + `"}`, status: 400, code: "VALIDATION_FAILED", field: "required_form", headers: key},
		{name: "a creation with a returnable key over 200 characters", method: http.MethodPost, path: base,
			body: `{"kind":"bid_bond","returnable_key":"` + long + `"}`, status: 400, code: "VALIDATION_FAILED", field: "returnable_key", headers: key},
		{name: "a creation with a date that is no date", method: http.MethodPost, path: base, body: `{"kind":"performance_bond","required_until":"2027-02-30"}`,
			status: 400, code: "VALIDATION_FAILED", field: "required_until", headers: key},
		{name: "a creation with a due date in another format", method: http.MethodPost, path: base, body: `{"kind":"performance_bond","due_on":"30/01/2027"}`,
			status: 400, code: "VALIDATION_FAILED", field: "due_on", headers: key},
		{name: "a creation with an unknown field", method: http.MethodPost, path: base, body: `{"kind":"bid_bond","colour":"red"}`, status: 400,
			code: "VALIDATION_FAILED", field: "colour", headers: key},
		{name: "an update with an unknown field", method: http.MethodPatch, path: item, body: `{"record_version":1,"colour":"red"}`, status: 400,
			code: "VALIDATION_FAILED", field: "colour"},
		{name: "a move with an unknown field", method: http.MethodPost, path: item + "/status", body: `{"record_version":1,"status":"submitted","colour":"red"}`,
			status: 400, code: "VALIDATION_FAILED", field: "colour"},
		{name: "a creation that names a status", method: http.MethodPost, path: base, body: `{"kind":"bid_bond","status":"received"}`, status: 400,
			code: "VALIDATION_FAILED", headers: key},
		{name: "an update without a version", method: http.MethodPatch, path: item, body: `{"issuer":"Bank"}`, status: 400, code: "VALIDATION_FAILED",
			field: "record_version"},
		{name: "an update with a currency that is no code", method: http.MethodPatch, path: item, body: `{"record_version":1,"currency":"DIRHAM"}`, status: 400,
			code: "VALIDATION_FAILED", field: "currency"},
		{name: "an update that moves the validity end", method: http.MethodPatch, path: item, body: `{"record_version":1,"valid_until":"2027-01-01"}`,
			status: 400, code: "VALIDATION_FAILED"},
		{name: "an update that names a status", method: http.MethodPatch, path: item, body: `{"record_version":1,"status":"released"}`, status: 400,
			code: "VALIDATION_FAILED"},
		{name: "an update with an amount of zero", method: http.MethodPatch, path: item, body: `{"record_version":1,"amount":"0.00","currency":"AED"}`,
			status: 400, code: "VALIDATION_FAILED", field: "amount"},
		{name: "an update with three decimals", method: http.MethodPatch, path: item, body: `{"record_version":1,"amount":"1.234","currency":"AED"}`,
			status: 400, code: "VALIDATION_FAILED", field: "amount"},
		{name: "an update with an issuer over 300 characters", method: http.MethodPatch, path: item, body: `{"record_version":1,"issuer":"` + long + `"}`,
			status: 400, code: "VALIDATION_FAILED", field: "issuer"},
		{name: "an update with a date that is no date", method: http.MethodPatch, path: item, body: `{"record_version":1,"due_on":"2027-02-30"}`,
			status: 400, code: "VALIDATION_FAILED", field: "due_on"},
		{name: "a move that is not JSON by its type", method: http.MethodPost, path: item + "/status", body: `{"record_version":1,"status":"submitted"}`,
			status: 415, code: "UNSUPPORTED_MEDIA_TYPE", headers: []string{"Content-Type", "text/plain"}},
		{name: "a malformed security on a read", method: http.MethodGet, path: base + "/x", status: 404, code: "SECURITY_NOT_FOUND"},
		{name: "a malformed Tender on a read", method: http.MethodGet, path: "/api/v1/tenders/x/securities/" + uuid.NewString(), status: 404,
			code: "TENDER_NOT_FOUND"},
		{name: "a malformed Tender on the coverage", method: http.MethodGet, path: "/api/v1/tenders/x/securities/coverage", status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a malformed Tender on the list", method: http.MethodGet, path: "/api/v1/tenders/x/securities", status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a malformed security on an update", method: http.MethodPatch, path: base + "/x", body: `{"record_version":1}`, status: 404,
			code: "SECURITY_NOT_FOUND"},
		{name: "a malformed security on a move", method: http.MethodPost, path: base + "/x/status", body: `{"record_version":1,"status":"submitted"}`,
			status: 404, code: "SECURITY_NOT_FOUND"},
		{name: "a list kind that is no kind", method: http.MethodGet, path: base + "?kind=warranty", status: 400, code: "VALIDATION_FAILED", field: "kind"},
		{name: "a list status that is no status", method: http.MethodGet, path: base + "?status=lost", status: 400, code: "VALIDATION_FAILED", field: "status"},
		{name: "a list limit above 100", method: http.MethodGet, path: base + "?limit=101", status: 400, code: "VALIDATION_FAILED", field: "limit"},
		{name: "a list cursor that is not an id", method: http.MethodGet, path: base + "?cursor=eA", status: 400, code: "INVALID_CURSOR"},
		{name: "a move without a version", method: http.MethodPost, path: item + "/status", body: `{"status":"submitted"}`, status: 400,
			code: "VALIDATION_FAILED", field: "record_version"},
		{name: "a move without a status", method: http.MethodPost, path: item + "/status", body: `{"record_version":1}`, status: 400,
			code: "VALIDATION_FAILED", field: "status"},
		{name: "a move to expired", method: http.MethodPost, path: item + "/status", body: `{"record_version":1,"status":"expired"}`, status: 400,
			code: "VALIDATION_FAILED", field: "status"},
		{name: "a move to requested", method: http.MethodPost, path: item + "/status", body: `{"record_version":1,"status":"requested"}`, status: 400,
			code: "VALIDATION_FAILED", field: "status"},
		{name: "a move with a validity end that is no date", method: http.MethodPost, path: item + "/status",
			body: `{"record_version":1,"status":"received","valid_until":"soon"}`, status: 400, code: "VALIDATION_FAILED", field: "valid_until"},
		{name: "a validity end on a move that files nothing", method: http.MethodPost, path: item + "/status",
			body: `{"record_version":1,"status":"released","valid_until":"2027-01-01"}`, status: 400, code: "VALIDATION_FAILED", field: "valid_until"},
		{name: "a document on a move that files nothing", method: http.MethodPost, path: item + "/status",
			body: `{"record_version":1,"status":"submitted","document_version_id":"` + uuid.NewString() + `"}`, status: 400, code: "VALIDATION_FAILED",
			field: "document_version_id"},
	})
}

// secHTTP is the security routes over a Securities service whose ports are mocks. Every transaction runs its function in
// place, no idempotency key is held, and the Tender is active and open to the caller.
type secHTTP struct {
	router  http.Handler
	store   *commercialmocks.MockSecurityStore
	docs    *commercialmocks.MockSecurityDocuments
	tender  uuid.UUID
	tenant  uuid.UUID
	sec     uuid.UUID
	updated time.Time
}

func newSecHTTP(t *testing.T) *secHTTP {
	t.Helper()
	ctrl := gomock.NewController(t)
	h := &secHTTP{
		store: commercialmocks.NewMockSecurityStore(ctrl), docs: commercialmocks.NewMockSecurityDocuments(ctrl), tender: uuid.New(), tenant: uuid.New(),
		sec: uuid.New(), updated: time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC),
	}
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	keys := mocks.NewMockIdempotencyStore(ctrl)
	keys.EXPECT().Lookup(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	keys.EXPECT().Claim(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	keys.EXPECT().Complete(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
	open := lifecycle.Tender{ID: h.tender, State: lifecycle.StateActive}
	tenders.EXPECT().Load(gomock.Any(), gomock.Any(), h.tender, gomock.Any(), gomock.Any()).Return(open, nil).AnyTimes()
	tenders.EXPECT().Lock(gomock.Any(), gomock.Any(), h.tender).Return(open, nil).AnyTimes()
	tenders.EXPECT().RequireTenderBDOrAdmin(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	tenders.EXPECT().WorkingDepartments(gomock.Any(), gomock.Any(), h.tender).Return([]uuid.UUID{uuid.New()}, nil).AnyTimes()
	log := mocks.NewMockEvidenceLog(ctrl)
	log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, _ evidence.Draft) (evidence.Entry, error) {
		return evidence.Entry{}, nil
	}).AnyTimes()
	outbox := mocks.NewMockOutbox(ctrl)
	outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	svc := svccomm.NewSecurities(svccomm.SecurityDeps{
		Tx: tx, Store: h.store, Documents: h.docs, Tenders: tenders, Evidence: log, Outbox: outbox, Writes: write.NewRunner(tx, keys),
	})
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: builtPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Securities: svc}),
	})
	require.NoError(t, err)
	h.router = router
	return h
}

func (h *secHTTP) record(status domaincomm.SecurityStatus, version int64) domaincomm.Security {
	str := func(s string) *string { return &s }
	doc := uuid.New()
	return domaincomm.Security{
		ID: h.sec, TenantID: h.tenant, TenderID: h.tender, Kind: domaincomm.SecurityBidBond, Status: status, Amount: str("1200.50"), Currency: str("AED"),
		Beneficiary: str("Client"), ValidUntil: str("2027-03-01"), DocumentVersionID: &doc, ReleaseDue: true, RecordVersion: version, UpdatedAt: h.updated,
	}
}

func (h *secHTTP) do(method, path, body string, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body))
	req.Header.Set("x-tenant-id", h.tenant.String())
	req.Header.Set("x-user-id", uuid.NewString())
	req.Header.Set("x-tenant-roles", "tender_admin")
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	h.router.ServeHTTP(w, req)
	return w
}

func (h *secHTTP) base() string { return "/tenders/" + h.tender.String() + "/securities" }

func TestSecurityListPagesByIdAndFilters(t *testing.T) {
	h := newSecHTTP(t)
	first, second := h.record(domaincomm.SecurityReceived, 1), h.record(domaincomm.SecurityReceived, 1)
	first.ID, second.ID = uuid.New(), uuid.New()
	h.store.EXPECT().ListSecurities(gomock.Any(), gomock.Any(), h.tender, gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, f portcomm.SecurityFilter) ([]domaincomm.Security, error) {
			assert.Equal(t, 2, f.Limit, "a page of 1 reads 2")
			require.NotNil(t, f.Kind)
			assert.Equal(t, domaincomm.SecurityBidBond, *f.Kind)
			require.NotNil(t, f.Status)
			assert.Equal(t, domaincomm.SecurityReceived, *f.Status)
			return []domaincomm.Security{first, second}, nil
		})

	w := h.do(http.MethodGet, h.base()+"?limit=1&kind=bid_bond&status=received", "")

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got := decodeBody(t, w)
	require.Len(t, got["items"].([]any), 1)
	assert.Equal(t, web.EncodeID(first.ID), got["next_cursor"], "§5.2.6.2.1 the cursor is the last record of the page")

	after := first.ID
	h.store.EXPECT().ListSecurities(gomock.Any(), gomock.Any(), h.tender, gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, f portcomm.SecurityFilter) ([]domaincomm.Security, error) {
			assert.Equal(t, after, f.After)
			assert.Equal(t, 51, f.Limit, "the default page is 50")
			return []domaincomm.Security{second}, nil
		})
	w = h.do(http.MethodGet, h.base()+"?cursor="+web.EncodeID(after), "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Nil(t, decodeBody(t, w)["next_cursor"])
}

func TestSecurityGetAnswers200WithTheRecordAndOmitsUnsetFields(t *testing.T) {
	h := newSecHTTP(t)
	rec := h.record(domaincomm.SecurityReceived, 3)
	h.store.EXPECT().GetSecurity(gomock.Any(), gomock.Any(), h.sec).Return(rec, nil)

	w := h.do(http.MethodGet, h.base()+"/"+h.sec.String(), "")

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got := decodeBody(t, w)
	assert.Equal(t, h.sec.String(), got["id"])
	assert.Equal(t, h.tender.String(), got["tender_id"])
	assert.Equal(t, "bid_bond", got["kind"])
	assert.Equal(t, "received", got["status"])
	assert.Equal(t, "1200.50", got["amount"])
	assert.Equal(t, "AED", got["currency"])
	assert.Equal(t, "2027-03-01", got["valid_until"])
	assert.Equal(t, rec.DocumentVersionID.String(), got["document_version_id"])
	assert.Equal(t, true, got["release_due"])
	assert.EqualValues(t, 3, got["record_version"])
	assert.Equal(t, "2026-12-01T09:30:00Z", got["updated_at"])
	for _, unset := range []string{"issuer", "required_form", "required_until", "due_on", "returnable_key"} {
		assert.NotContains(t, got, unset, "the spec does not make %s nullable", unset)
	}
}

func TestSecurityGetRefusalOfTheServiceIsRendered(t *testing.T) {
	h := newSecHTTP(t)
	h.store.EXPECT().GetSecurity(gomock.Any(), gomock.Any(), h.sec).Return(domaincomm.Security{}, domaincomm.ErrNotFound)

	w := h.do(http.MethodGet, h.base()+"/"+h.sec.String(), "")

	assert.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
	assert.Equal(t, "SECURITY_NOT_FOUND", decodeBody(t, w)["errorCode"])
}

func TestSecurityListAndCoverageRenderTheStoreFailure(t *testing.T) {
	h := newSecHTTP(t)
	h.store.EXPECT().ListSecurities(gomock.Any(), gomock.Any(), h.tender, gomock.Any()).Return(nil, errors.New("database down"))
	h.store.EXPECT().SecurityCoverage(gomock.Any(), gomock.Any(), h.tender).Return(nil, errors.New("database down"))

	for _, path := range []string{h.base(), h.base() + "/coverage"} {
		w := h.do(http.MethodGet, path, "")

		require.Equal(t, http.StatusInternalServerError, w.Code, path+": "+w.Body.String())
		assert.Equal(t, "INTERNAL_ERROR", decodeBody(t, w)["errorCode"], path)
	}
}

func TestSecurityCoverageAnswers200(t *testing.T) {
	h := newSecHTTP(t)
	until, cover := "2027-03-01", "2027-04-01"
	h.store.EXPECT().SecurityCoverage(gomock.Any(), gomock.Any(), h.tender).Return([]domaincomm.CoverageItem{
		{SecurityID: h.sec, Kind: domaincomm.SecurityBidBond, Status: domaincomm.SecurityReceived, ValidUntil: &until, MustCoverUntil: &cover, Covers: false,
			DaysRemaining: 77},
	}, nil)

	w := h.do(http.MethodGet, h.base()+"/coverage", "")

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got := decodeBody(t, w)
	assert.Equal(t, false, got["all_covered"])
	items := got["securities"].([]any)
	require.Len(t, items, 1)
	item := items[0].(map[string]any)
	assert.Equal(t, h.sec.String(), item["security_id"])
	assert.Equal(t, "bid_bond", item["kind"])
	assert.Equal(t, "received", item["status"])
	assert.Equal(t, "2027-03-01", item["valid_until"])
	assert.Equal(t, "2027-04-01", item["must_cover_until"])
	assert.Equal(t, false, item["covers"])
	assert.EqualValues(t, 77, item["days_remaining"])
}

func TestSecurityCoverageOfNoSecuritiesIsAnEmptyList(t *testing.T) {
	h := newSecHTTP(t)
	h.store.EXPECT().SecurityCoverage(gomock.Any(), gomock.Any(), h.tender).Return(nil, nil)

	w := h.do(http.MethodGet, h.base()+"/coverage", "")

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got := decodeBody(t, w)
	assert.Equal(t, true, got["all_covered"])
	assert.Equal(t, []any{}, got["securities"])
}

func TestSecurityCreateAnswers201(t *testing.T) {
	h := newSecHTTP(t)
	h.store.EXPECT().InsertSecurity(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, s domaincomm.Security) error {
		assert.Equal(t, domaincomm.SecurityPerformanceBond, s.Kind)
		assert.Equal(t, domaincomm.SecurityRequested, s.Status)
		require.NotNil(t, s.RequiredUntil)
		assert.Equal(t, "2028-01-31", *s.RequiredUntil)
		require.NotNil(t, s.Amount)
		assert.Equal(t, "250000.00", *s.Amount)
		return nil
	})
	created := h.record(domaincomm.SecurityRequested, 1)
	created.Kind = domaincomm.SecurityPerformanceBond
	h.store.EXPECT().GetSecurity(gomock.Any(), gomock.Any(), gomock.Any()).Return(created, nil)

	w := h.do(http.MethodPost, h.base(), `{"kind":"performance_bond","amount":"250000.00","currency":"AED","required_until":"2028-01-31"}`,
		"Idempotency-Key", "k-1")

	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	got := decodeBody(t, w)
	assert.Equal(t, "performance_bond", got["kind"])
	assert.Equal(t, "requested", got["status"])
}

func TestSecurityCreateRefusalOfTheServiceIsRendered(t *testing.T) {
	h := newSecHTTP(t)

	w := h.do(http.MethodPost, h.base(), `{"kind":"bid_bond","amount":"5.00"}`, "Idempotency-Key", "k-2")

	assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	body := decodeBody(t, w)
	assert.Equal(t, "VALIDATION_FAILED", body["errorCode"])
	assert.Contains(t, w.Body.String(), "currency", "an amount needs its currency")
}

func TestSecurityUpdateAnswers200(t *testing.T) {
	h := newSecHTTP(t)
	cur := h.record(domaincomm.SecurityReceived, 3)
	h.store.EXPECT().LockSecurity(gomock.Any(), gomock.Any(), h.sec).Return(cur, nil)
	h.store.EXPECT().UpdateSecurityDetails(gomock.Any(), gomock.Any(), int64(3), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, _ int64, s domaincomm.Security) error {
			require.NotNil(t, s.Issuer)
			assert.Equal(t, "Bank", *s.Issuer)
			return nil
		})
	h.store.EXPECT().GetSecurity(gomock.Any(), gomock.Any(), h.sec).Return(h.record(domaincomm.SecurityReceived, 4), nil)

	w := h.do(http.MethodPatch, h.base()+"/"+h.sec.String(), `{"record_version":3,"issuer":"Bank"}`)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.EqualValues(t, 4, decodeBody(t, w)["record_version"])
}

func TestSecurityUpdateRefusalOfTheServiceIsRendered(t *testing.T) {
	h := newSecHTTP(t)
	h.store.EXPECT().LockSecurity(gomock.Any(), gomock.Any(), h.sec).Return(h.record(domaincomm.SecurityReleased, 3), nil)

	w := h.do(http.MethodPatch, h.base()+"/"+h.sec.String(), `{"record_version":3,"issuer":"Bank"}`)

	assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Equal(t, "SECURITY_STATE_INVALID", decodeBody(t, w)["errorCode"])
}

func TestSecuritySetStatusAnswers200WithTheMovedRecord(t *testing.T) {
	h := newSecHTTP(t)
	doc := uuid.New()
	h.store.EXPECT().LockSecurity(gomock.Any(), gomock.Any(), h.sec).Return(h.record(domaincomm.SecurityRequested, 2), nil)
	h.docs.EXPECT().Get(gomock.Any(), gomock.Any(), doc).Return(documents.Version{ID: doc, TenderID: &h.tender, ScanState: documents.ScanClean}, nil)
	h.store.EXPECT().SetSecurityStatus(gomock.Any(), gomock.Any(), h.sec, int64(2), domaincomm.SecurityReceived, &doc, gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, _ int64, _ domaincomm.SecurityStatus, _ *uuid.UUID, valid *string) error {
			require.NotNil(t, valid)
			assert.Equal(t, "2099-01-31", *valid)
			return nil
		})
	h.docs.EXPECT().MarkCited(gomock.Any(), gomock.Any(), h.tender, []uuid.UUID{doc}).Return(nil)
	h.store.EXPECT().GetSecurity(gomock.Any(), gomock.Any(), h.sec).Return(h.record(domaincomm.SecurityReceived, 3), nil)

	w := h.do(http.MethodPost, h.base()+"/"+h.sec.String()+"/status",
		`{"record_version":2,"status":"received","document_version_id":"`+doc.String()+`","valid_until":"2099-01-31"}`)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "received", decodeBody(t, w)["status"])
}

func TestSecuritySetStatusRefusalOfTheServiceIsRendered(t *testing.T) {
	h := newSecHTTP(t)
	h.store.EXPECT().LockSecurity(gomock.Any(), gomock.Any(), h.sec).Return(h.record(domaincomm.SecurityRequested, 2), nil)

	w := h.do(http.MethodPost, h.base()+"/"+h.sec.String()+"/status", `{"record_version":2,"status":"received","valid_until":"2099-01-31"}`)

	assert.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())
	assert.Equal(t, "DOCUMENT_REFERENCE_INVALID", decodeBody(t, w)["errorCode"])
}
