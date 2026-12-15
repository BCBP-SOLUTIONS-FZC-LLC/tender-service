package procurement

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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	procmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/procurement"
	portproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/procurement"
	svcproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func TestPostBidRequestsRefusedBeforeTheService(t *testing.T) {
	base := "/api/v1/tenders/" + uuid.NewString() + "/post-bid-items"
	item := base + "/" + uuid.NewString()
	key := []string{"Idempotency-Key", "k1"}
	serveRefusals(t, []refusal{
		{name: "a list cursor that is malformed", method: http.MethodGet, path: base + "?cursor=eA", status: 400, code: "INVALID_CURSOR"},
		{name: "a list kind that is not a kind", method: http.MethodGet, path: base + "?kind=note", status: 400, code: "VALIDATION_FAILED", field: "kind"},
		{name: "a list submission that is not a UUID", method: http.MethodGet, path: base + "?submission_id=x", status: 400,
			code: "VALIDATION_FAILED", field: "submission_id"},
		{name: "a list limit of 0", method: http.MethodGet, path: base + "?limit=0", status: 400, code: "VALIDATION_FAILED", field: "limit"},
		{name: "a creation without a key", method: http.MethodPost, path: base, body: `{"kind":"grading","text":"B"}`, status: 400,
			code: "IDEMPOTENCY_KEY_REQUIRED"},
		{name: "a creation without a kind", method: http.MethodPost, path: base, body: `{"text":"B"}`, status: 400, code: "VALIDATION_FAILED",
			field: "kind", headers: key},
		{name: "a creation with a kind that is not one", method: http.MethodPost, path: base, body: `{"kind":"note","text":"B"}`, status: 400,
			code: "VALIDATION_FAILED", field: "kind", headers: key},
		{name: "a creation without text", method: http.MethodPost, path: base, body: `{"kind":"grading"}`, status: 400, code: "VALIDATION_FAILED",
			field: "text", headers: key},
		{name: "a creation with empty text", method: http.MethodPost, path: base, body: `{"kind":"grading","text":""}`, status: 400,
			code: "VALIDATION_FAILED", field: "text", headers: key},
		{name: "a creation text of 20001 characters", method: http.MethodPost, path: base,
			body: `{"kind":"grading","text":"` + strings.Repeat("a", 20001) + `"}`, status: 400, code: "VALIDATION_FAILED", field: "text", headers: key},
		{name: "a creation with a malformed date", method: http.MethodPost, path: base, body: `{"kind":"meeting","text":"m","occurred_on":"1 Dec"}`,
			status: 400, code: "VALIDATION_FAILED", field: "occurred_on", headers: key},
		{name: "a creation with a parent that is not a UUID", method: http.MethodPost, path: base,
			body: `{"kind":"answer","text":"a","parent_item_id":"x"}`, status: 400, code: "VALIDATION_FAILED", field: "parent_item_id", headers: key},
		{name: "a creation with an unknown field", method: http.MethodPost, path: base, body: `{"kind":"grading","text":"B","state":"open"}`,
			status: 400, code: "VALIDATION_FAILED", field: "state", headers: key},
		{name: "a creation that is not JSON", method: http.MethodPost, path: base, body: `x`, status: 415, code: "UNSUPPORTED_MEDIA_TYPE",
			headers: []string{"Idempotency-Key", "k1", "Content-Type", "text/plain"}},
		{name: "an update that is not JSON", method: http.MethodPatch, path: item, body: `x`, status: 415, code: "UNSUPPORTED_MEDIA_TYPE",
			headers: []string{"Content-Type", "text/plain"}},
		{name: "an update without a version", method: http.MethodPatch, path: item, body: `{"text":"B"}`, status: 400, code: "VALIDATION_FAILED",
			field: "record_version"},
		{name: "an update to empty text", method: http.MethodPatch, path: item, body: `{"record_version":1,"text":""}`, status: 400,
			code: "VALIDATION_FAILED", field: "text"},
		{name: "an update with a malformed date", method: http.MethodPatch, path: item, body: `{"record_version":1,"occurred_on":"soon"}`, status: 400,
			code: "VALIDATION_FAILED", field: "occurred_on"},
		{name: "an update that names the kind", method: http.MethodPatch, path: item, body: `{"record_version":1,"kind":"query"}`, status: 400,
			code: "VALIDATION_FAILED", field: "kind"},
		{name: "a malformed item", method: http.MethodGet, path: base + "/x", status: 404, code: "POST_BID_ITEM_NOT_FOUND"},
		{name: "a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/post-bid-items", status: 404, code: "TENDER_NOT_FOUND"},
	})
}

type pbHTTP struct {
	router  http.Handler
	store   *procmocks.MockPostBidStore
	tenders *lifecyclemocks.MockTenderAccess
	crypto  *mocks.MockEncrypter
	tender  uuid.UUID
	item    uuid.UUID
	tenant  uuid.UUID
}

var pbAt = time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)

func newPbHTTP(t *testing.T) *pbHTTP {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	keys := mocks.NewMockIdempotencyStore(ctrl)
	keys.EXPECT().Lookup(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	keys.EXPECT().Claim(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	keys.EXPECT().Complete(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	h := &pbHTTP{
		store: procmocks.NewMockPostBidStore(ctrl), tenders: lifecyclemocks.NewMockTenderAccess(ctrl), crypto: mocks.NewMockEncrypter(ctrl),
		tender: uuid.New(), item: uuid.New(), tenant: uuid.New(),
	}
	h.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), h.tender, gomock.Any(), gomock.Any()).Return(lifecycle.Tender{ID: h.tender, State: lifecycle.StateSubmitted}, nil).AnyTimes()
	h.tenders.EXPECT().Lock(gomock.Any(), gomock.Any(), h.tender).Return(lifecycle.Tender{ID: h.tender, State: lifecycle.StateSubmitted}, nil).AnyTimes()
	h.tenders.EXPECT().RequireTenderBDOrAdmin(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	log := mocks.NewMockEvidenceLog(ctrl)
	log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		assert.Equal(t, "PostBidItemRecorded", d.EntryType)
		return evidence.Entry{}, nil
	}).AnyTimes()
	svc := svcproc.NewPostBids(svcproc.PostBidDeps{Tx: tx, Store: h.store, Tenders: h.tenders, Crypto: h.crypto, Evidence: log, Writes: write.NewRunner(tx, keys)})
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: builtPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{PostBids: svc}),
	})
	require.NoError(t, err)
	h.router = router
	return h
}

func (h *pbHTTP) do(method, path, body string, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/v1/tenders/"+h.tender.String()+path, strings.NewReader(body))
	req.Header.Set("x-tenant-id", h.tenant.String())
	req.Header.Set("x-user-id", uuid.NewString())
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	h.router.ServeHTTP(w, req)
	return w
}

func (h *pbHTTP) stored(kind procurement.PostBidKind, version int64) procurement.PostBidItem {
	parent := uuid.New()
	return procurement.PostBidItem{
		ID: h.item, TenantID: h.tenant, TenderID: h.tender, Kind: kind, ParentItemID: &parent, RecordedBy: uuid.New(), RecordedAt: pbAt,
		Protected: "ct", RecordVersion: version, UpdatedAt: pbAt.Add(time.Minute),
	}
}

func decodeItem(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out), w.Body.String())
	return out
}

func TestPostBidGetAnswersTheItemWithItsText(t *testing.T) {
	h := newPbHTTP(t)
	it := h.stored(procurement.PostBidAnswer, 4)
	h.store.EXPECT().Get(gomock.Any(), gomock.Any(), h.tender, h.item).Return(it, nil)
	h.crypto.EXPECT().Decrypt(gomock.Any(), gomock.Any(), []port.Protected{{Table: "post_bid_item", RowID: h.item, Ciphertext: "ct"}}).Return([][]byte{[]byte("the answer")}, nil)

	w := h.do(http.MethodGet, "/post-bid-items/"+h.item.String(), "")

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got := decodeItem(t, w)
	assert.Equal(t, h.item.String(), got["id"])
	assert.Equal(t, h.tender.String(), got["tender_id"])
	assert.Equal(t, "answer", got["kind"])
	assert.Equal(t, it.ParentItemID.String(), got["parent_item_id"])
	assert.Nil(t, got["submission_id"])
	assert.Nil(t, got["occurred_on"])
	assert.Equal(t, "the answer", got["text"])
	assert.Equal(t, it.RecordedBy.String(), got["recorded_by_user_id"])
	assert.Equal(t, "2026-12-01T09:30:00Z", got["recorded_at"])
	assert.Equal(t, "2026-12-01T09:31:00Z", got["updated_at"])
	assert.EqualValues(t, 4, got["record_version"])
}

func TestPostBidGetOfAMissingItemAnswers404(t *testing.T) {
	h := newPbHTTP(t)
	h.store.EXPECT().Get(gomock.Any(), gomock.Any(), h.tender, h.item).Return(procurement.PostBidItem{}, procurement.ErrNotFound)
	w := h.do(http.MethodGet, "/post-bid-items/"+h.item.String(), "")
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Equal(t, "POST_BID_ITEM_NOT_FOUND", decodeItem(t, w)["errorCode"])
}

func TestPostBidListPagesByRecordedTimeAndId(t *testing.T) {
	h := newPbHTTP(t)
	first, second := h.stored(procurement.PostBidGrading, 1), h.stored(procurement.PostBidGrading, 1)
	first.ID, second.ID = uuid.New(), uuid.New()
	first.ParentItemID, second.ParentItemID = nil, nil
	sub := uuid.New()
	h.store.EXPECT().List(gomock.Any(), gomock.Any(), h.tender, gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, f portproc.PostBidFilter) ([]procurement.PostBidItem, error) {
			assert.Equal(t, 2, f.Limit, "a page of 1 reads 2")
			require.NotNil(t, f.Kind)
			assert.Equal(t, procurement.PostBidGrading, *f.Kind)
			assert.Equal(t, &sub, f.SubmissionID)
			return []procurement.PostBidItem{first, second}, nil
		})
	h.crypto.EXPECT().Decrypt(gomock.Any(), gomock.Any(), gomock.Len(1)).Return([][]byte{[]byte("one")}, nil)

	w := h.do(http.MethodGet, "/post-bid-items?limit=1&kind=grading&submission_id="+sub.String(), "")

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got := decodeItem(t, w)
	items := got["items"].([]any)
	require.Len(t, items, 1)
	assert.Equal(t, "one", items[0].(map[string]any)["text"])
	cursor, _ := got["next_cursor"].(string)
	require.NotEmpty(t, cursor)

	h.store.EXPECT().List(gomock.Any(), gomock.Any(), h.tender, gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, f portproc.PostBidFilter) ([]procurement.PostBidItem, error) {
			require.NotNil(t, f.AfterAt)
			require.NotNil(t, f.AfterID)
			assert.True(t, f.AfterAt.Equal(first.RecordedAt))
			assert.Equal(t, first.ID, *f.AfterID, "the cursor is the last item of the previous page")
			return nil, nil
		})
	w = h.do(http.MethodGet, "/post-bid-items?cursor="+cursor, "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Nil(t, decodeItem(t, w)["next_cursor"])
}

func TestPostBidCreateAnswers201WithTheRecordedItem(t *testing.T) {
	h := newPbHTTP(t)
	h.crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), "post_bid_item", gomock.Any(), []byte("Technical B")).Return("ct", nil)
	h.store.EXPECT().Insert(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, it procurement.PostBidItem) error {
		assert.Equal(t, procurement.PostBidGrading, it.Kind)
		return nil
	})
	h.store.EXPECT().Get(gomock.Any(), gomock.Any(), h.tender, gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _, id uuid.UUID) (procurement.PostBidItem, error) {
			it := h.stored(procurement.PostBidGrading, 1)
			it.ID, it.ParentItemID = id, nil
			return it, nil
		})

	w := h.do(http.MethodPost, "/post-bid-items", `{"kind":"grading","text":"Technical B"}`, "Idempotency-Key", "k-1")

	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	got := decodeItem(t, w)
	assert.Equal(t, "Technical B", got["text"])
	assert.Equal(t, "grading", got["kind"])
	assert.EqualValues(t, 1, got["record_version"])
	assert.NotEmpty(t, got["id"])
}

func TestPostBidCreateRefusalOfTheServiceIsRendered(t *testing.T) {
	h := newPbHTTP(t)
	w := h.do(http.MethodPost, "/post-bid-items", `{"kind":"answer","text":"a"}`, "Idempotency-Key", "k-2")
	assert.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())
	assert.Equal(t, "POST_BID_REFERENCE_INVALID", decodeItem(t, w)["errorCode"])
	assert.Contains(t, w.Body.String(), "parent_item_id")
}

func TestPostBidUpdateAnswers200WithTheEditedItem(t *testing.T) {
	h := newPbHTTP(t)
	cur := h.stored(procurement.PostBidGrading, 2)
	cur.ParentItemID = nil
	h.store.EXPECT().Get(gomock.Any(), gomock.Any(), h.tender, h.item).Return(cur, nil).Times(3)
	h.crypto.EXPECT().Decrypt(gomock.Any(), gomock.Any(), gomock.Any()).Return([][]byte{[]byte("old")}, nil)
	h.crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), "post_bid_item", h.item, []byte("new")).Return("ct2", nil)
	h.store.EXPECT().Update(gomock.Any(), gomock.Any(), h.item, int64(2), gomock.Any()).Return(nil)

	w := h.do(http.MethodPatch, "/post-bid-items/"+h.item.String(), `{"record_version":2,"text":"new"}`)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "new", decodeItem(t, w)["text"])
}

func TestPostBidUpdateWithAStaleVersionAnswers409(t *testing.T) {
	h := newPbHTTP(t)
	cur := h.stored(procurement.PostBidGrading, 5)
	cur.ParentItemID = nil
	h.store.EXPECT().Get(gomock.Any(), gomock.Any(), h.tender, h.item).Return(cur, nil)
	h.crypto.EXPECT().Decrypt(gomock.Any(), gomock.Any(), gomock.Any()).Return([][]byte{[]byte("old")}, nil)

	w := h.do(http.MethodPatch, "/post-bid-items/"+h.item.String(), `{"record_version":2,"text":"new"}`)

	assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", decodeItem(t, w)["errorCode"])
	assert.Contains(t, w.Body.String(), "current_record_version")
}

func TestPostBidListRefusalOfTheServiceIsRendered(t *testing.T) {
	h := newPbHTTP(t)
	h.store.EXPECT().List(gomock.Any(), gomock.Any(), h.tender, gomock.Any()).Return(nil, errcode.New(errcode.TenderNotFound, ""))

	w := h.do(http.MethodGet, "/post-bid-items", "")

	assert.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
	assert.Equal(t, "TENDER_NOT_FOUND", decodeItem(t, w)["errorCode"])
}

func TestPostBidUpdateOfAMeetingDateAnswers200WithTheNewDate(t *testing.T) {
	h := newPbHTTP(t)
	cur := h.stored(procurement.PostBidMeeting, 2)
	cur.ParentItemID = nil
	on := "2026-12-01"
	cur.OccurredOn = &on
	h.store.EXPECT().Get(gomock.Any(), gomock.Any(), h.tender, h.item).Return(cur, nil).Times(3)
	h.crypto.EXPECT().Decrypt(gomock.Any(), gomock.Any(), gomock.Any()).Return([][]byte{[]byte("minutes")}, nil)
	h.store.EXPECT().Update(gomock.Any(), gomock.Any(), h.item, int64(2), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, _ int64, ch portproc.PostBidChange) error {
			require.NotNil(t, ch.OccurredOn)
			assert.Equal(t, "2026-12-02", *ch.OccurredOn, "§7.5.9 step 7 the new date reaches the store")
			return nil
		})

	w := h.do(http.MethodPatch, "/post-bid-items/"+h.item.String(), `{"record_version":2,"occurred_on":"2026-12-02"}`)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "minutes", decodeItem(t, w)["text"])
}
