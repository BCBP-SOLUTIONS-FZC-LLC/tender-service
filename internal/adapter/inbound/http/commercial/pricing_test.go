package commercial

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	libenv "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/keys"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	domaincomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	commercialmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/commercial"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/test/datakey"
)

func TestPricingRequestsRefusedBeforeTheService(t *testing.T) {
	base := "/api/v1/tenders/" + uuid.NewString() + "/pricing-handoffs"
	item := base + "/" + uuid.NewString() + "/result"
	key := []string{"Idempotency-Key", "k1"}
	boq := uuid.NewString()
	full := `{"record_version":1,"priced_deliverable_id":"` + uuid.NewString() + `","direct_cost":"10.00","indirect_cost":"2.00","risk_cost":"0.00","currency":"AED"}`
	swap := func(from, to string) string { return strings.Replace(full, from, to, 1) }
	serveRefusals(t, []refusal{
		{name: "a list limit of 0", method: http.MethodGet, path: base + "?limit=0", status: 400, code: "VALIDATION_FAILED", field: "limit"},
		{name: "a list limit that is not a number", method: http.MethodGet, path: base + "?limit=abc", status: 400, code: "VALIDATION_FAILED",
			field: "limit"},
		{name: "a creation without a key", method: http.MethodPost, path: base, body: `{"boq_document_version_id":"` + boq + `"}`, status: 400,
			code: "IDEMPOTENCY_KEY_REQUIRED"},
		{name: "a creation without a bill of quantities", method: http.MethodPost, path: base, body: `{}`, status: 400, code: "VALIDATION_FAILED",
			field: "boq_document_version_id", headers: key},
		{name: "a creation with a bill of quantities that is no id", method: http.MethodPost, path: base, body: `{"boq_document_version_id":"x"}`, status: 400,
			code: "VALIDATION_FAILED", headers: key},
		{name: "a creation with an estimate that is no id", method: http.MethodPost, path: base,
			body: `{"boq_document_version_id":"` + boq + `","resource_estimate_document_version_id":"x"}`, status: 400, code: "VALIDATION_FAILED", headers: key},
		{name: "a result without a version", method: http.MethodPut, path: item, body: swap(`"record_version":1,`, ""), status: 400, code: "VALIDATION_FAILED",
			field: "record_version"},
		{name: "a result without a Deliverable", method: http.MethodPut, path: item, body: `{"record_version":1,"direct_cost":"1.00","indirect_cost":"1.00","risk_cost":"1.00","currency":"AED"}`,
			status: 400, code: "VALIDATION_FAILED", field: "priced_deliverable_id"},
		{name: "a result with a cost that is no money", method: http.MethodPut, path: item, body: swap(`"10.00"`, `"10.001"`), status: 400,
			code: "VALIDATION_FAILED", field: "direct_cost"},
		{name: "a result with a negative cost", method: http.MethodPut, path: item, body: swap(`"2.00"`, `"-2.00"`), status: 400, code: "VALIDATION_FAILED",
			field: "indirect_cost"},
		{name: "a result without a risk cost", method: http.MethodPut, path: item, body: swap(`"risk_cost":"0.00",`, ""), status: 400, code: "VALIDATION_FAILED",
			field: "risk_cost"},
		{name: "a result with a currency in lower case", method: http.MethodPut, path: item, body: swap(`"AED"`, `"aed"`), status: 400, code: "VALIDATION_FAILED",
			field: "currency"},
		{name: "a result without a currency", method: http.MethodPut, path: item, body: swap(`,"currency":"AED"`, ""), status: 400, code: "VALIDATION_FAILED",
			field: "currency"},
		{name: "a malformed Tender on the list", method: http.MethodGet, path: "/api/v1/tenders/x/pricing-handoffs", status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a malformed Tender on a creation", method: http.MethodPost, path: "/api/v1/tenders/x/pricing-handoffs", body: `{}`, status: 404, code: "TENDER_NOT_FOUND",
			headers: key},
		{name: "a malformed Tender on a read", method: http.MethodGet, path: "/api/v1/tenders/x/pricing-handoffs/" + uuid.NewString(), status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a malformed Tender on the status", method: http.MethodGet, path: "/api/v1/tenders/x/pricing-handoffs/status", status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a malformed Tender on a result", method: http.MethodPut, path: "/api/v1/tenders/x/pricing-handoffs/" + uuid.NewString() + "/result", body: full,
			status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a creation naming a field outside the body", method: http.MethodPost, path: base,
			body: `{"boq_document_version_id":"` + boq + `","extra":1}`, status: 400, code: "VALIDATION_FAILED", headers: key},
		{name: "a result naming a field outside the body", method: http.MethodPut, path: item, body: swap(`"record_version":1,`, `"record_version":1,"extra":1,`),
			status: 400, code: "VALIDATION_FAILED"},
		{name: "a malformed hand-off on a read", method: http.MethodGet, path: base + "/x", status: 404, code: "PRICING_HANDOFF_NOT_FOUND"},
		{name: "a malformed hand-off on a result", method: http.MethodPut, path: base + "/x/result", body: full, status: 404, code: "PRICING_HANDOFF_NOT_FOUND"},
		{name: "a creation that is not JSON", method: http.MethodPost, path: base, body: `x`, status: 415, code: "UNSUPPORTED_MEDIA_TYPE",
			headers: []string{"Idempotency-Key", "k1", "Content-Type", "text/plain"}},
		{name: "a result that is not JSON", method: http.MethodPut, path: item, body: `x`, status: 415, code: "UNSUPPORTED_MEDIA_TYPE",
			headers: []string{"Content-Type", "text/plain"}},
		{name: "a result whose version is no number", method: http.MethodPut, path: item, body: swap(`"record_version":1`, `"record_version":"x"`), status: 400,
			code: "VALIDATION_FAILED"},
		{name: "a list limit above 100", method: http.MethodGet, path: base + "?limit=101", status: 400, code: "VALIDATION_FAILED", field: "limit"},
		{name: "a list cursor that is not a cursor", method: http.MethodGet, path: base + "?cursor=eA", status: 400, code: "INVALID_CURSOR"},
	})
}

// prRecords issues and opens real data keys.
type prRecords struct{ src *datakey.Source }

func (k *prRecords) RecordsDataKey(_ context.Context, _ uuid.UUID, _ string, row uuid.UUID) (*libenv.DataKey, error) {
	return k.src.Key(row), nil
}

func (k *prRecords) UnwrapRecordsDataKey(_ context.Context, _ uuid.UUID, _ string, row uuid.UUID, wrapped string) (*libenv.DataKey, error) {
	return k.src.Unwrap(row, keys.WrappedKey(wrapped)), nil
}

// prHTTP is the pricing routes over a Pricing service whose ports are mocks. Every transaction runs its function in place,
// no idempotency key is held, and the Tender is active and open to the caller.
type prHTTP struct {
	router  http.Handler
	store   *commercialmocks.MockPricingStore
	docs    *commercialmocks.MockPricingDocuments
	ktis    *commercialmocks.MockKeyVersions
	objects *mocks.MockObjectStore
	keys    *prRecords
	tender  uuid.UUID
	tenant  uuid.UUID
	handoff uuid.UUID
	sent    time.Time
}

func newPrHTTP(t *testing.T) *prHTTP {
	t.Helper()
	ctrl := gomock.NewController(t)
	h := &prHTTP{
		store: commercialmocks.NewMockPricingStore(ctrl), docs: commercialmocks.NewMockPricingDocuments(ctrl), ktis: commercialmocks.NewMockKeyVersions(ctrl),
		objects: mocks.NewMockObjectStore(ctrl), tender: uuid.New(), tenant: uuid.New(), handoff: uuid.New(), sent: time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC),
		keys: &prRecords{src: datakey.NewSource(t)},
	}
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	keys := mocks.NewMockIdempotencyStore(ctrl)
	keys.EXPECT().Lookup(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	keys.EXPECT().Claim(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	keys.EXPECT().SetPending(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	keys.EXPECT().Complete(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
	open := lifecycle.Tender{ID: h.tender, State: lifecycle.StateActive}
	tenders.EXPECT().Load(gomock.Any(), gomock.Any(), h.tender, gomock.Any(), gomock.Any()).Return(open, nil).AnyTimes()
	tenders.EXPECT().Lock(gomock.Any(), gomock.Any(), h.tender).Return(open, nil).AnyTimes()
	tenders.EXPECT().RequireTenderBDOrAdmin(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	log := mocks.NewMockEvidenceLog(ctrl)
	log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, _ evidence.Draft) (evidence.Entry, error) {
		return evidence.Entry{}, nil
	}).AnyTimes()
	locks := commercialmocks.NewMockVersionLocks(ctrl)
	locks.EXPECT().LockCitable(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	svc := svccomm.NewPricing(svccomm.PricingDeps{
		Tx: tx, Store: h.store, Documents: h.docs, Cited: locks, Keys: h.ktis, RecordKeys: h.keys, Objects: h.objects, Tenders: tenders, Evidence: log,
		Writes: write.NewRunner(tx, keys), Lease: time.Minute,
	})
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: builtPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Pricing: svc}),
	})
	require.NoError(t, err)
	h.router = router
	return h
}

func (h *prHTTP) sentRecord() domaincomm.Handoff {
	str := func(s string) *string { return &s }
	return domaincomm.Handoff{
		ID: h.handoff, TenantID: h.tenant, TenderID: h.tender, SentAt: h.sent, SentByID: uuid.New(), KTIVersionID: uuid.New(),
		VendorPrices: []domaincomm.VendorPrice{{PackageID: uuid.New(), Amount: str("500.00"), Currency: str("AED")}}, BundleObjectKey: "tenants/x/pricing/y/bundle.zip",
		BundleHash: strings.Repeat("a", 64), RecordVersion: 1,
	}
}

func (h *prHTTP) do(method, path, body string, headers ...string) *httptest.ResponseRecorder {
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

func (h *prHTTP) base() string { return "/tenders/" + h.tender.String() + "/pricing-handoffs" }

func TestPricingListPagesBySendTime(t *testing.T) {
	h := newPrHTTP(t)
	first, second := h.sentRecord(), h.sentRecord()
	second.ID, second.SentAt = uuid.New(), h.sent.Add(-time.Hour)
	h.store.EXPECT().ListHandoffs(gomock.Any(), gomock.Any(), h.tender, nil, 2).Return([]domaincomm.Handoff{first, second}, nil)

	w := h.do(http.MethodGet, h.base()+"?limit=1", "")

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got := decodeBody(t, w)
	items := got["items"].([]any)
	require.Len(t, items, 1)
	assert.NotContains(t, items[0], "bundle_download_url", "the link is on the single read only")
	assert.Equal(t, web.EncodeCursor(first.SentAt, first.ID), got["next_cursor"])

	h.store.EXPECT().ListHandoffs(gomock.Any(), gomock.Any(), h.tender, &portcomm.HandoffCursor{SentAt: first.SentAt, ID: first.ID}, 51).
		Return([]domaincomm.Handoff{second}, nil)
	w = h.do(http.MethodGet, h.base()+"?cursor="+web.EncodeCursor(first.SentAt, first.ID), "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Nil(t, decodeBody(t, w)["next_cursor"])
}

func TestPricingListRefusalOfTheServiceIsRendered(t *testing.T) {
	h := newPrHTTP(t)
	h.store.EXPECT().ListHandoffs(gomock.Any(), gomock.Any(), h.tender, nil, 51).Return(nil, domaincomm.ErrNotFound)

	w := h.do(http.MethodGet, h.base(), "")

	assert.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
}

func TestPricingGetAnswers200WithTheRecordAndTheDownloadLink(t *testing.T) {
	h := newPrHTTP(t)
	rec := h.sentRecord()
	h.store.EXPECT().GetHandoff(gomock.Any(), gomock.Any(), h.handoff).Return(rec, nil)

	w := h.do(http.MethodGet, h.base()+"/"+h.handoff.String(), "")

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got := decodeBody(t, w)
	assert.Equal(t, h.handoff.String(), got["id"])
	assert.Equal(t, "sent", got["state"])
	assert.Equal(t, "2026-12-01T09:30:00Z", got["sent_at"])
	assert.Equal(t, "/api/v1/tenders/"+h.tender.String()+"/pricing-handoffs/"+h.handoff.String()+"/content", got["bundle_download_url"],
		"the content route of the service, never a link to the object store")
	assert.Equal(t, rec.BundleHash, got["bundle_hash"])
	assert.EqualValues(t, 1, got["record_version"])
	prices := got["vendor_prices"].([]any)
	require.Len(t, prices, 1)
	assert.Equal(t, "500.00", prices[0].(map[string]any)["amount"])
	for _, unset := range []string{"returned_at", "priced_deliverable_id", "direct_cost", "indirect_cost", "risk_cost", "currency"} {
		assert.NotContains(t, got, unset)
	}
}

func TestPricingGetOfAReturnedHandoffCarriesTheResult(t *testing.T) {
	h := newPrHTTP(t)
	rec := h.sentRecord()
	at, deliverable, cost, cur := h.sent.Add(time.Hour), uuid.New(), "10.00", "AED"
	rec.ReturnedAt, rec.PricedDeliverableID, rec.DirectCost, rec.IndirectCost, rec.RiskCost, rec.Currency = &at, &deliverable, &cost, &cost, &cost, &cur
	h.store.EXPECT().GetHandoff(gomock.Any(), gomock.Any(), h.handoff).Return(rec, nil)

	got := decodeBody(t, h.do(http.MethodGet, h.base()+"/"+h.handoff.String(), ""))

	assert.Equal(t, "returned", got["state"])
	assert.Equal(t, "2026-12-01T10:30:00Z", got["returned_at"])
	assert.Equal(t, deliverable.String(), got["priced_deliverable_id"])
	assert.Equal(t, "10.00", got["risk_cost"])
	assert.Equal(t, "AED", got["currency"])
}

func TestPricingGetRefusalOfTheServiceIsRendered(t *testing.T) {
	h := newPrHTTP(t)
	h.store.EXPECT().GetHandoff(gomock.Any(), gomock.Any(), h.handoff).Return(domaincomm.Handoff{}, domaincomm.ErrNotFound)

	w := h.do(http.MethodGet, h.base()+"/"+h.handoff.String(), "")

	assert.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
	assert.Equal(t, "PRICING_HANDOFF_NOT_FOUND", decodeBody(t, w)["errorCode"])
}

// packed expects one content read of a record whose package holds plain.
func (h *prHTTP) packed(t *testing.T, plain []byte) domaincomm.Handoff {
	t.Helper()
	key := h.keys.src.Key(h.handoff)
	sealed, err := envelope.SealAll(key, plain)
	require.NoError(t, err)
	sum := sha256.Sum256(plain)
	rec := h.sentRecord()
	rec.BundleSizeBytes, rec.BundleHash = int64(len(plain)), hex.EncodeToString(sum[:])
	h.store.EXPECT().GetHandoff(gomock.Any(), gomock.Any(), h.handoff).Return(rec, nil)
	h.objects.EXPECT().Head(gomock.Any(), rec.BundleObjectKey).Return(port.ObjectInfo{Metadata: map[string]string{"wrapped-data-key": string(key.Wrapped())}}, nil)
	h.objects.EXPECT().Get(gomock.Any(), rec.BundleObjectKey, "").Return(io.NopCloser(bytes.NewReader(sealed)), nil)
	return rec
}

func TestPricingContentStreamsTheDecryptedPackage(t *testing.T) {
	h := newPrHTTP(t)
	plain := []byte("PK a package with the vendor prices")
	h.packed(t, plain)

	w := h.do(http.MethodGet, h.base()+"/"+h.handoff.String()+"/content", "")

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, string(plain), w.Body.String())
	assert.Equal(t, "application/zip", w.Header().Get("Content-Type"))
	assert.Equal(t, strconv.Itoa(len(plain)), w.Header().Get("Content-Length"))
	assert.Equal(t, `attachment; filename="pricing-`+h.handoff.String()+`.zip"`, w.Header().Get("Content-Disposition"))
}

func TestPricingContentRefusalsAreRendered(t *testing.T) {
	h := newPrHTTP(t)
	for path, want := range map[string]string{
		"/tenders/x/pricing-handoffs/" + uuid.NewString() + "/content": "TENDER_NOT_FOUND",
		h.base() + "/x/content": "PRICING_HANDOFF_NOT_FOUND",
	} {
		w := h.do(http.MethodGet, path, "")
		assert.Equal(t, http.StatusNotFound, w.Code, path)
		assert.Equal(t, want, decodeBody(t, w)["errorCode"], path)
	}
	h.store.EXPECT().GetHandoff(gomock.Any(), gomock.Any(), h.handoff).Return(domaincomm.Handoff{}, domaincomm.ErrNotFound)
	w := h.do(http.MethodGet, h.base()+"/"+h.handoff.String()+"/content", "")
	assert.Equal(t, "PRICING_HANDOFF_NOT_FOUND", decodeBody(t, w)["errorCode"])
}

func TestPricingStatusAnswers200(t *testing.T) {
	h := newPrHTTP(t)
	latest, decision, pkg := uuid.New(), uuid.New(), uuid.New()
	changed, sealed := h.sent.Add(time.Hour), h.sent
	str := func(s string) *string { return &s }
	h.store.EXPECT().ReadPricingFlags(gomock.Any(), gomock.Any(), h.tender).Return(domaincomm.PricingFlags{
		HasHandoff: true, LatestHandoffID: &latest, LatestChange: &changed,
		Differing: []domaincomm.StalePrice{{PackageID: pkg, PriceSent: str("500.00"), CurrencySent: str("AED"), PriceSelected: str("450.00"), CurrencySelected: str("AED")}},
	}, nil)
	h.store.EXPECT().CurrentPriceDecision(gomock.Any(), gomock.Any(), h.tender).Return(&decision, &sealed, nil)

	w := h.do(http.MethodGet, h.base()+"/status", "")

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got := decodeBody(t, w)
	assert.Equal(t, true, got["has_handoff"])
	assert.Equal(t, true, got["stale"])
	assert.Equal(t, latest.String(), got["latest_handoff_id"])
	assert.Equal(t, decision.String(), got["latest_price_decision_id"])
	assert.Equal(t, "2026-12-01T10:30:00Z", got["latest_price_change_at"])
	assert.Equal(t, true, got["price_decision_resting_on_superseded_prices"])
	items := got["items"].([]any)
	require.Len(t, items, 1)
	assert.Equal(t, "450.00", items[0].(map[string]any)["price_selected"])
	assert.Equal(t, pkg.String(), items[0].(map[string]any)["package_id"])
}

func TestPricingStatusOfATenderThatWasNeverPricedIsEmpty(t *testing.T) {
	h := newPrHTTP(t)
	h.store.EXPECT().ReadPricingFlags(gomock.Any(), gomock.Any(), h.tender).Return(domaincomm.PricingFlags{}, nil)
	h.store.EXPECT().CurrentPriceDecision(gomock.Any(), gomock.Any(), h.tender).Return(nil, nil, nil)

	w := h.do(http.MethodGet, h.base()+"/status", "")

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got := decodeBody(t, w)
	assert.Equal(t, false, got["has_handoff"])
	assert.Equal(t, false, got["stale"])
	assert.Equal(t, []any{}, got["items"])
	for _, unset := range []string{"latest_handoff_id", "latest_price_decision_id", "latest_price_change_at"} {
		assert.NotContains(t, got, unset)
	}
}

func TestPricingStatusRefusalOfTheServiceIsRendered(t *testing.T) {
	h := newPrHTTP(t)
	h.store.EXPECT().ReadPricingFlags(gomock.Any(), gomock.Any(), h.tender).Return(domaincomm.PricingFlags{}, domaincomm.ErrNotFound)

	w := h.do(http.MethodGet, h.base()+"/status", "")

	assert.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
}

func TestPricingCreateAnswers201(t *testing.T) {
	h := newPrHTTP(t)
	boq, kti := uuid.New(), uuid.New()
	h.ktis.EXPECT().LatestKeyVersion(gomock.Any(), gomock.Any(), h.tender).Return(documents.KeyVersion{ID: kti}, nil)
	key := "vault:v1:k"
	version := documents.Version{ID: boq, TenderID: &h.tender, ScanState: documents.ScanClean, WrappedDataKey: &key}
	h.docs.EXPECT().Get(gomock.Any(), gomock.Any(), boq).Return(version, nil)
	h.docs.EXPECT().Open(gomock.Any(), gomock.Any(), version).DoAndReturn(func(context.Context, uuid.UUID, documents.Version) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("boq")), nil
	})
	h.store.EXPECT().SelectedVendorPrices(gomock.Any(), gomock.Any(), h.tender).Return(nil, nil)
	h.objects.EXPECT().StartUpload(gomock.Any(), gomock.Any(), gomock.Any()).Return("up", nil)
	h.objects.EXPECT().UploadPart(gomock.Any(), gomock.Any(), "up", int32(1), gomock.Any()).Return(nil)
	h.objects.EXPECT().CompleteUpload(gomock.Any(), gomock.Any(), "up").Return("v1", nil)
	h.store.EXPECT().InsertHandoff(gomock.Any(), gomock.Any()).Return(nil)
	rec := h.sentRecord()
	h.store.EXPECT().GetHandoff(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, id uuid.UUID) (domaincomm.Handoff, error) { rec.ID = id; return rec, nil })

	w := h.do(http.MethodPost, h.base(), `{"boq_document_version_id":"`+boq.String()+`"}`, "Idempotency-Key", "k1")

	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	got := decodeBody(t, w)
	assert.Equal(t, "sent", got["state"])
	assert.NotContains(t, got, "bundle_download_url", "the create response is the record without the link")
}

func TestPricingCreateRefusalOfTheServiceIsRendered(t *testing.T) {
	h := newPrHTTP(t)
	h.ktis.EXPECT().LatestKeyVersion(gomock.Any(), gomock.Any(), h.tender).Return(documents.KeyVersion{}, documents.ErrNotFound)

	w := h.do(http.MethodPost, h.base(), `{"boq_document_version_id":"`+uuid.NewString()+`"}`, "Idempotency-Key", "k1")

	assert.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())
	assert.Equal(t, "PRICING_INPUT_MISSING", decodeBody(t, w)["errorCode"])
}

func TestPricingResultAnswers200(t *testing.T) {
	h := newPrHTTP(t)
	deliverable := uuid.New()
	cost, cur := "10.00", "AED"
	sent, returned := h.sentRecord(), h.sentRecord()
	at := h.sent.Add(time.Hour)
	returned.ReturnedAt, returned.PricedDeliverableID, returned.DirectCost, returned.IndirectCost, returned.RiskCost, returned.Currency = &at, &deliverable, &cost, &cost, &cost, &cur
	returned.RecordVersion = 2
	h.store.EXPECT().LockHandoff(gomock.Any(), gomock.Any(), h.handoff).Return(sent, nil)
	h.store.EXPECT().IsNativeFileDeliverable(gomock.Any(), gomock.Any(), h.tender, deliverable).Return(true, nil)
	h.store.EXPECT().ReturnHandoff(gomock.Any(), gomock.Any(), h.handoff, int64(1), gomock.Any(), domaincomm.PricedResult{
		DeliverableID: deliverable, DirectCost: cost, IndirectCost: cost, RiskCost: cost, Currency: cur,
	}).Return(nil)
	h.store.EXPECT().GetHandoff(gomock.Any(), gomock.Any(), h.handoff).Return(returned, nil)

	w := h.do(http.MethodPut, h.base()+"/"+h.handoff.String()+"/result",
		`{"record_version":1,"priced_deliverable_id":"`+deliverable.String()+`","direct_cost":"10.00","indirect_cost":"10.00","risk_cost":"10.00","currency":"AED"}`)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got := decodeBody(t, w)
	assert.Equal(t, "returned", got["state"])
	assert.EqualValues(t, 2, got["record_version"])
}

func TestPricingResultRefusalOfTheServiceIsRendered(t *testing.T) {
	h := newPrHTTP(t)
	h.store.EXPECT().LockHandoff(gomock.Any(), gomock.Any(), h.handoff).Return(domaincomm.Handoff{}, domaincomm.ErrNotFound)

	w := h.do(http.MethodPut, h.base()+"/"+h.handoff.String()+"/result",
		`{"record_version":1,"priced_deliverable_id":"`+uuid.NewString()+`","direct_cost":"1.00","indirect_cost":"1.00","risk_cost":"1.00","currency":"AED"}`)

	assert.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
	assert.Equal(t, "PRICING_HANDOFF_NOT_FOUND", decodeBody(t, w)["errorCode"])
}
