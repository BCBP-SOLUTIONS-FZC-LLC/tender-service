package commercial

import (
	"context"
	"encoding/json"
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
	domaincomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	commercialmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/commercial"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	procmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/procurement"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func TestInvitationRequestsRefusedBeforeTheService(t *testing.T) {
	base := "/api/v1/tenders/" + uuid.NewString() + "/packages/" + uuid.NewString() + "/invitations"
	item := base + "/" + uuid.NewString()
	history := "/api/v1/invitations?vendor_id=" + uuid.NewString()
	key := []string{"Idempotency-Key", "k1"}
	serveRefusals(t, []refusal{
		{name: "a history without a vendor", method: http.MethodGet, path: "/api/v1/invitations", status: 400, code: "VALIDATION_FAILED",
			field: "vendor_id"},
		{name: "a history vendor that is not a UUID", method: http.MethodGet, path: "/api/v1/invitations?vendor_id=x", status: 400,
			code: "VALIDATION_FAILED", field: "vendor_id"},
		{name: "a history limit above 50", method: http.MethodGet, path: history + "&limit=51", status: 400, code: "VALIDATION_FAILED",
			field: "limit"},
		{name: "a history cursor that is not an id", method: http.MethodGet, path: history + "&cursor=eA", status: 400, code: "INVALID_CURSOR"},
		{name: "a list round below 1", method: http.MethodGet, path: base + "?round=0", status: 400, code: "VALIDATION_FAILED", field: "round"},
		{name: "a list round that is not a number", method: http.MethodGet, path: base + "?round=x", status: 400, code: "VALIDATION_FAILED",
			field: "round"},
		{name: "a list status that is not an invitation status", method: http.MethodGet, path: base + "?status=selected", status: 400,
			code: "VALIDATION_FAILED", field: "status"},
		{name: "a list limit above 100", method: http.MethodGet, path: base + "?limit=101", status: 400, code: "VALIDATION_FAILED", field: "limit"},
		{name: "a list limit of 0", method: http.MethodGet, path: base + "?limit=0", status: 400, code: "VALIDATION_FAILED", field: "limit"},
		{name: "a list limit that is not a number", method: http.MethodGet, path: base + "?limit=abc", status: 400, code: "VALIDATION_FAILED",
			field: "limit"},
		{name: "a list cursor that is not an id", method: http.MethodGet, path: base + "?cursor=eA", status: 400, code: "INVALID_CURSOR"},
		{name: "a malformed Package on the list", method: http.MethodGet, path: "/api/v1/tenders/" + uuid.NewString() + "/packages/x/invitations",
			status: 404, code: "PACKAGE_NOT_FOUND"},
		{name: "a creation without a key", method: http.MethodPost, path: base, body: `{"vendor_id":"` + uuid.NewString() + `"}`, status: 400,
			code: "IDEMPOTENCY_KEY_REQUIRED"},
		{name: "a creation without a vendor", method: http.MethodPost, path: base, body: `{}`, status: 400, code: "VALIDATION_FAILED",
			field: "vendor_id", headers: key},
		{name: "an offer without a version", method: http.MethodPatch, path: item, body: `{"offer_amount":"10.00","offer_currency":"AED"}`,
			status: 400, code: "VALIDATION_FAILED", field: "record_version"},
		{name: "an offer without an amount", method: http.MethodPatch, path: item, body: `{"record_version":1,"offer_currency":"AED"}`,
			status: 400, code: "VALIDATION_FAILED", field: "offer_amount"},
		{name: "an offer without a currency", method: http.MethodPatch, path: item, body: `{"record_version":1,"offer_amount":"10.00"}`,
			status: 400, code: "VALIDATION_FAILED", field: "offer_currency"},
		{name: "a malformed invitation", method: http.MethodDelete, path: base + "/x", status: 404, code: "INVITATION_NOT_FOUND"},
		{name: "a malformed Package on an invitation", method: http.MethodDelete,
			path: "/api/v1/tenders/" + uuid.NewString() + "/packages/x/invitations/" + uuid.NewString(), status: 404, code: "INVITATION_NOT_FOUND"},
		{name: "a move without a version", method: http.MethodPost, path: item + "/status", body: `{"status":"acknowledged"}`, status: 400,
			code: "VALIDATION_FAILED", field: "record_version"},
		{name: "a move to a status the route does not make", method: http.MethodPost, path: item + "/status",
			body: `{"record_version":1,"status":"no_response"}`, status: 400, code: "VALIDATION_FAILED", field: "status"},
		{name: "a withdrawal without a reason", method: http.MethodPost, path: item + "/status", body: `{"record_version":1,"status":"withdrawn"}`,
			status: 400, code: "VALIDATION_FAILED", field: "withdrawn_reason"},
		{name: "a withdrawal for an abandoned Package", method: http.MethodPost, path: item + "/status",
			body: `{"record_version":1,"status":"withdrawn","withdrawn_reason":"package_abandoned"}`, status: 400, code: "VALIDATION_FAILED",
			field: "withdrawn_reason"},
		{name: "a reason on another move", method: http.MethodPost, path: item + "/status",
			body: `{"record_version":1,"status":"acknowledged","withdrawn_reason":"vendor_withdrew"}`, status: 400, code: "VALIDATION_FAILED",
			field: "withdrawn_reason"},
		{name: "an offer received without its document", method: http.MethodPost, path: item + "/status",
			body: `{"record_version":1,"status":"offer_received"}`, status: 400, code: "VALIDATION_FAILED", field: "document_version_id"},
	})
}

// invHTTP is the invitation routes over an Invitations service whose ports are mocks. Every transaction runs its
// function in place, no idempotency key is held, the Tender is Submitted and the caller is in Procurement.
type invHTTP struct {
	router  http.Handler
	store   *commercialmocks.MockInvitationStore
	pkgs    *procmocks.MockPackageStore
	tender  uuid.UUID
	pkg     uuid.UUID
	tenant  uuid.UUID
	dept    uuid.UUID
	vendor  uuid.UUID
	invID   uuid.UUID
	updated time.Time
}

func newInvHTTP(t *testing.T) *invHTTP {
	t.Helper()
	ctrl := gomock.NewController(t)
	h := &invHTTP{
		store: commercialmocks.NewMockInvitationStore(ctrl), pkgs: procmocks.NewMockPackageStore(ctrl), tender: uuid.New(), pkg: uuid.New(),
		tenant: uuid.New(), dept: uuid.New(), vendor: uuid.New(), invID: uuid.New(), updated: time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC),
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
	log := mocks.NewMockEvidenceLog(ctrl)
	log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, _ evidence.Draft) (evidence.Entry, error) {
		return evidence.Entry{}, nil
	}).AnyTimes()
	h.pkgs.EXPECT().Get(gomock.Any(), gomock.Any(), h.tender, h.pkg).Return(h.issued(), nil).AnyTimes()
	h.pkgs.EXPECT().GetForUpdate(gomock.Any(), gomock.Any(), h.tender, h.pkg).Return(h.issued(), nil).AnyTimes()
	svc := svccomm.NewInvitations(svccomm.InvitationDeps{
		Tx: tx, Store: h.store, Packages: h.pkgs, Documents: commercialmocks.NewMockOfferDocuments(ctrl), Tenders: tenders, SysDepts: sys,
		Evidence: log, Writes: write.NewRunner(tx, keys),
	})
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: builtPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Invitations: svc}),
	})
	require.NoError(t, err)
	h.router = router
	return h
}

func (h *invHTTP) issued() procurement.Package {
	return procurement.Package{ID: h.pkg, TenantID: h.tenant, TenderID: h.tender, State: procurement.PackageIssued, Round: 1}
}

func (h *invHTTP) invitation(status domaincomm.InvitationStatus, version int64) domaincomm.Invitation {
	amount, currency := "1200.50", "USD"
	issued := uuid.New()
	return domaincomm.Invitation{
		ID: h.invID, TenantID: h.tenant, PackageID: h.pkg, VendorID: h.vendor, VendorName: "Vendor", Round: 1, Status: status,
		IssuedSubmissionID: &issued, OfferAmount: &amount, OfferCurrency: &currency, RecordVersion: version, UpdatedAt: h.updated,
	}
}

func (h *invHTTP) do(method, path, body string, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body))
	req.Header.Set("x-tenant-id", h.tenant.String())
	req.Header.Set("x-user-id", uuid.NewString())
	req.Header.Set("x-departments", h.dept.String()+":approver")
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	h.router.ServeHTTP(w, req)
	return w
}

func (h *invHTTP) base() string {
	return "/tenders/" + h.tender.String() + "/packages/" + h.pkg.String() + "/invitations"
}

func decodeBody(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out), w.Body.String())
	return out
}

func TestInvitationListPagesByIdAndFiltersByRoundAndStatus(t *testing.T) {
	h := newInvHTTP(t)
	first, second := h.invitation(domaincomm.InvitationInvited, 1), h.invitation(domaincomm.InvitationInvited, 1)
	first.ID, second.ID = uuid.New(), uuid.New()
	h.store.EXPECT().ListInvitations(gomock.Any(), gomock.Any(), h.tender, h.pkg, gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _, _ uuid.UUID, f portcomm.InvitationFilter) ([]domaincomm.Invitation, error) {
			assert.Equal(t, 2, f.Limit, "a page of 1 reads 2")
			assert.Equal(t, 1, f.Round)
			require.NotNil(t, f.Status)
			assert.Equal(t, domaincomm.InvitationInvited, *f.Status, "§5.2.6.1.3 the status filter reaches the store")
			return []domaincomm.Invitation{first, second}, nil
		})

	w := h.do(http.MethodGet, h.base()+"?limit=1&round=1&status=invited", "")

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got := decodeBody(t, w)
	require.Len(t, got["items"].([]any), 1)
	cursor, _ := got["next_cursor"].(string)
	assert.Equal(t, web.EncodeID(first.ID), cursor, "§5.2.6.1.3 the cursor is the last invitation of the page")
}

func TestInvitationListRefusalOfTheServiceIsRendered(t *testing.T) {
	h := newInvHTTP(t)
	missing := uuid.New()
	h.pkgs.EXPECT().Get(gomock.Any(), gomock.Any(), h.tender, missing).Return(procurement.Package{}, procurement.ErrNotFound)

	w := h.do(http.MethodGet, "/tenders/"+h.tender.String()+"/packages/"+missing.String()+"/invitations", "")

	assert.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
	assert.Equal(t, "PACKAGE_NOT_FOUND", decodeBody(t, w)["errorCode"])
}

func TestInvitationCreateAnswers201WithTheBidder(t *testing.T) {
	h := newInvHTTP(t)
	h.store.EXPECT().Vendor(gomock.Any(), gomock.Any(), h.vendor).Return(domaincomm.Vendor{ID: h.vendor, Name: "Vendor"}, nil).AnyTimes()
	h.store.EXPECT().InsertInvitation(gomock.Any(), gomock.Any(), gomock.Any(), h.pkg, h.vendor, 1).Return(nil)
	h.store.EXPECT().GetInvitation(gomock.Any(), gomock.Any(), h.tender, h.pkg, gomock.Any()).Return(h.invitation(domaincomm.InvitationInvited, 1), nil)

	w := h.do(http.MethodPost, h.base(), `{"vendor_id":"`+h.vendor.String()+`"}`, "Idempotency-Key", "k-1")

	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	got := decodeBody(t, w)
	assert.Equal(t, "invited", got["status"])
	assert.Equal(t, h.vendor.String(), got["vendor_id"])
}

func TestInvitationCreateRefusalOfTheServiceIsRendered(t *testing.T) {
	h := newInvHTTP(t)
	h.store.EXPECT().Vendor(gomock.Any(), gomock.Any(), h.vendor).Return(domaincomm.Vendor{}, domaincomm.ErrNotFound)

	w := h.do(http.MethodPost, h.base(), `{"vendor_id":"`+h.vendor.String()+`"}`, "Idempotency-Key", "k-2")

	assert.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
	assert.Equal(t, errcode.VendorNotFound.Name(), decodeBody(t, w)["errorCode"])
}

func TestInvitationSetOfferAnswers200WithTheOffer(t *testing.T) {
	h := newInvHTTP(t)
	inv := h.invitation(domaincomm.InvitationInvited, 3)
	h.store.EXPECT().LockInvitation(gomock.Any(), gomock.Any(), h.invID).Return(inv, nil)
	h.store.EXPECT().SetInvitationOffer(gomock.Any(), gomock.Any(), h.invID, int64(3), "1200.50", "USD").Return(nil)
	h.store.EXPECT().GetInvitation(gomock.Any(), gomock.Any(), h.tender, h.pkg, h.invID).Return(inv, nil)

	w := h.do(http.MethodPatch, h.base()+"/"+h.invID.String(), `{"record_version":3,"offer_amount":"1200.50","offer_currency":"USD"}`)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "1200.50", decodeBody(t, w)["offer_amount"])
}

func TestInvitationSetOfferRefusalOfTheServiceIsRendered(t *testing.T) {
	h := newInvHTTP(t)

	w := h.do(http.MethodPatch, h.base()+"/"+h.invID.String(), `{"record_version":3,"offer_amount":"0","offer_currency":"USD"}`)

	assert.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())
	assert.Equal(t, errcode.OfferAmountInvalid.Name(), decodeBody(t, w)["errorCode"])
}

func TestInvitationRemoveAnswers204(t *testing.T) {
	h := newInvHTTP(t)
	h.store.EXPECT().LockInvitation(gomock.Any(), gomock.Any(), h.invID).Return(h.invitation(domaincomm.InvitationInvited, 1), nil)
	h.store.EXPECT().DeleteInvitation(gomock.Any(), gomock.Any(), h.invID).Return(nil)

	w := h.do(http.MethodDelete, h.base()+"/"+h.invID.String(), "")

	assert.Equal(t, http.StatusNoContent, w.Code, w.Body.String())
	assert.Empty(t, w.Body.String())
}

func TestInvitationRemoveRefusalOfTheServiceIsRendered(t *testing.T) {
	h := newInvHTTP(t)
	h.store.EXPECT().LockInvitation(gomock.Any(), gomock.Any(), h.invID).Return(h.invitation(domaincomm.InvitationInvited, 1), nil)
	h.store.EXPECT().DeleteInvitation(gomock.Any(), gomock.Any(), h.invID).Return(domaincomm.ErrNotFound)

	w := h.do(http.MethodDelete, h.base()+"/"+h.invID.String(), "")

	assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Equal(t, errcode.InvitationNotRemovable.Name(), decodeBody(t, w)["errorCode"])
}

func TestInvitationSetStatusAnswers200WithTheMovedInvitation(t *testing.T) {
	h := newInvHTTP(t)
	before, after := h.invitation(domaincomm.InvitationInvited, 2), h.invitation(domaincomm.InvitationAcknowledged, 3)
	h.store.EXPECT().LockInvitation(gomock.Any(), gomock.Any(), h.invID).Return(before, nil)
	h.store.EXPECT().SetInvitationStatus(gomock.Any(), gomock.Any(), h.invID, int64(2), domaincomm.InvitationAcknowledged, nil).Return(nil)
	h.store.EXPECT().GetInvitation(gomock.Any(), gomock.Any(), h.tender, h.pkg, h.invID).Return(after, nil)

	w := h.do(http.MethodPost, h.base()+"/"+h.invID.String()+"/status", `{"record_version":2,"status":"acknowledged"}`)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "acknowledged", decodeBody(t, w)["status"])
}

func TestInvitationSetStatusRefusalOfTheServiceIsRendered(t *testing.T) {
	h := newInvHTTP(t)
	h.store.EXPECT().LockInvitation(gomock.Any(), gomock.Any(), h.invID).Return(h.invitation(domaincomm.InvitationInvited, 9), nil)

	w := h.do(http.MethodPost, h.base()+"/"+h.invID.String()+"/status", `{"record_version":2,"status":"acknowledged"}`)

	assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", decodeBody(t, w)["errorCode"])
}

func TestInvitationHistoryPagesNewestFirst(t *testing.T) {
	h := newInvHTTP(t)
	selected := h.updated
	row := func() domaincomm.HistoryItem {
		amount, currency := "10", "USD"
		return domaincomm.HistoryItem{
			InvitationID: uuid.New(), TenderID: h.tender, TenderTitle: "Bridge", PackageID: h.pkg, PackageName: "Steel", Round: 1,
			Status: domaincomm.InvitationOfferReceived, OfferAmount: &amount, OfferCurrency: &currency, SelectedAt: &selected,
		}
	}
	rows := []domaincomm.HistoryItem{row(), row()}
	h.store.EXPECT().Vendor(gomock.Any(), gomock.Any(), h.vendor).Return(domaincomm.Vendor{ID: h.vendor}, nil)
	h.store.EXPECT().VendorHistory(gomock.Any(), gomock.Any(), h.vendor, nil, 2).Return(rows, nil)

	w := h.do(http.MethodGet, "/invitations?vendor_id="+h.vendor.String()+"&limit=1", "")

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got := decodeBody(t, w)
	items := got["items"].([]any)
	require.Len(t, items, 1)
	assert.Equal(t, "Bridge", items[0].(map[string]any)["tender_title"])
	assert.Equal(t, "2026-12-01T09:30:00Z", items[0].(map[string]any)["selected_at"])
	assert.Equal(t, web.EncodeID(rows[0].InvitationID), got["next_cursor"], "§5.2.6.1.6 the cursor is the last invitation of the page")

	after := rows[0].InvitationID
	h.store.EXPECT().Vendor(gomock.Any(), gomock.Any(), h.vendor).Return(domaincomm.Vendor{ID: h.vendor}, nil)
	h.store.EXPECT().VendorHistory(gomock.Any(), gomock.Any(), h.vendor, &after, 51).Return(rows[1:], nil)
	w = h.do(http.MethodGet, "/invitations?vendor_id="+h.vendor.String()+"&cursor="+web.EncodeID(after), "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Nil(t, decodeBody(t, w)["next_cursor"])
}

func TestInvitationHistoryRefusalOfTheServiceIsRendered(t *testing.T) {
	h := newInvHTTP(t)
	h.store.EXPECT().Vendor(gomock.Any(), gomock.Any(), h.vendor).Return(domaincomm.Vendor{}, domaincomm.ErrNotFound)

	w := h.do(http.MethodGet, "/invitations?vendor_id="+h.vendor.String(), "")

	assert.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
	assert.Equal(t, errcode.VendorNotFound.Name(), decodeBody(t, w)["errorCode"])
}
