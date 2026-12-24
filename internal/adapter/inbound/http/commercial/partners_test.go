package commercial

import (
	"context"
	"encoding/json"
	"fmt"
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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	commercialmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/commercial"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func TestPartnerBodyRefusals(t *testing.T) {
	base := "/api/v1/tenders/" + uuid.NewString() + "/partners"
	item := base + "/" + uuid.NewString()
	key := []string{"Idempotency-Key", "k1"}
	text := []string{"Content-Type", "text/plain"}
	valid := `"organisation":"Acme","share_pct":40,"lead":true`
	serveRefusals(t, []refusal{
		{name: "create without a key", method: http.MethodPost, path: base, body: `{` + valid + `}`, status: 400, code: "IDEMPOTENCY_KEY_REQUIRED"},
		{name: "create with a body that is not JSON", method: http.MethodPost, path: base, body: `x`, status: 415, code: "UNSUPPORTED_MEDIA_TYPE",
			headers: append(key, text...)},
		{name: "create with an unknown field", method: http.MethodPost, path: base, body: `{` + valid + `,"colour":"red"}`, status: 400,
			code: "VALIDATION_FAILED", field: "colour", headers: key},
		{name: "create without an organisation", method: http.MethodPost, path: base, body: `{"share_pct":40,"lead":true}`, status: 400,
			code: "VALIDATION_FAILED", field: "organisation", headers: key},
		{name: "create without a share", method: http.MethodPost, path: base, body: `{"organisation":"A","lead":true}`, status: 400,
			code: "VALIDATION_FAILED", field: "share_pct", headers: key},
		{name: "create without the lead flag", method: http.MethodPost, path: base, body: `{"organisation":"A","share_pct":1}`, status: 400,
			code: "VALIDATION_FAILED", field: "lead", headers: key},
		{name: "create with a share above 100", method: http.MethodPost, path: base, body: `{"organisation":"A","share_pct":100.5,"lead":false}`,
			status: 400, code: "VALIDATION_FAILED", field: "share_pct", headers: key},
		{name: "create with a negative share", method: http.MethodPost, path: base, body: `{"organisation":"A","share_pct":-1,"lead":false}`,
			status: 400, code: "VALIDATION_FAILED", field: "share_pct", headers: key},
		{name: "create with a share that is text", method: http.MethodPost, path: base, body: `{"organisation":"A","share_pct":"40","lead":false}`,
			status: 400, code: "VALIDATION_FAILED", field: "share_pct", headers: key},
		{name: "create with a share written with an exponent", method: http.MethodPost, path: base,
			body: `{"organisation":"A","share_pct":1e-999999,"lead":false}`, status: 400, code: "VALIDATION_FAILED", field: "share_pct", headers: key},
		{name: "create with a share of five decimals", method: http.MethodPost, path: base,
			body: `{"organisation":"A","share_pct":40.00001,"lead":false}`, status: 400, code: "VALIDATION_FAILED", field: "share_pct", headers: key},
		{name: "create with an organisation of 301 characters", method: http.MethodPost, path: base,
			body: `{"organisation":"` + strings.Repeat("a", 301) + `","share_pct":1,"lead":false}`, status: 400, code: "VALIDATION_FAILED",
			field: "organisation", headers: key},
		{name: "create with a contact of 201 characters", method: http.MethodPost, path: base,
			body: `{"organisation":"A","share_pct":1,"lead":false,"contact_name":"` + strings.Repeat("a", 201) + `"}`, status: 400,
			code: "VALIDATION_FAILED", field: "contact_name", headers: key},
		{name: "create with a contribution that names nothing", method: http.MethodPost, path: base,
			body: `{"organisation":"A","share_pct":1,"lead":false,"contributions":[{}]}`, status: 400, code: "VALIDATION_FAILED",
			field: "contributions[0]", headers: key},
		{name: "create with a malformed Deliverable", method: http.MethodPost, path: base,
			body: `{"organisation":"A","share_pct":1,"lead":false,"contributions":[{"deliverable_id":"x"}]}`, status: 400, code: "VALIDATION_FAILED",
			field: "contributions", headers: key},
		{name: "create on a malformed Tender", method: http.MethodPost, path: "/api/v1/tenders/x/partners", body: `{` + valid + `}`, status: 404,
			code: "TENDER_NOT_FOUND", headers: key},
		{name: "update without an entry version", method: http.MethodPatch, path: item, body: `{"lead":false}`, status: 400, code: "VALIDATION_FAILED",
			field: "entry_version"},
		{name: "update with a blank organisation", method: http.MethodPatch, path: item, body: `{"entry_version":1,"organisation":""}`, status: 400,
			code: "VALIDATION_FAILED", field: "organisation"},
		{name: "update with a blank contact", method: http.MethodPatch, path: item, body: `{"entry_version":1,"contact_name":""}`, status: 400,
			code: "VALIDATION_FAILED", field: "contact_name"},
		{name: "update with a share above 100", method: http.MethodPatch, path: item, body: `{"entry_version":1,"share_pct":101}`, status: 400,
			code: "VALIDATION_FAILED", field: "share_pct"},
		{name: "update with an unknown field", method: http.MethodPatch, path: item, body: `{"entry_version":1,"colour":"red"}`, status: 400,
			code: "VALIDATION_FAILED", field: "colour"},
		{name: "update with a body that is not JSON", method: http.MethodPatch, path: item, body: `x`, status: 415, code: "UNSUPPORTED_MEDIA_TYPE",
			headers: text},
		{name: "update of a malformed partner", method: http.MethodPatch, path: base + "/x", body: `{"entry_version":1}`, status: 404,
			code: "PARTNER_NOT_FOUND"},
		{name: "removal without an entry version", method: http.MethodDelete, path: item, status: 400, code: "VALIDATION_FAILED", field: "entry_version"},
		{name: "removal with an entry version that is no number", method: http.MethodDelete, path: item + "?entry_version=abc", status: 400,
			code: "VALIDATION_FAILED", field: "entry_version"},
		{name: "removal of a malformed partner", method: http.MethodDelete, path: base + "/x?entry_version=1", status: 404, code: "PARTNER_NOT_FOUND"},
		{name: "create with an empty organisation", method: http.MethodPost, path: base, body: `{"organisation":"","share_pct":1,"lead":false}`,
			status: 400, code: "VALIDATION_FAILED", field: "organisation", headers: key},
		{name: "create with an empty contact", method: http.MethodPost, path: base,
			body: `{"organisation":"A","share_pct":1,"lead":false,"contact_name":""}`, status: 400, code: "VALIDATION_FAILED", field: "contact_name",
			headers: key},
		{name: "create with JSON that does not parse", method: http.MethodPost, path: base, body: `{"organisation":`, status: 400,
			code: "VALIDATION_FAILED", headers: key},
		{name: "create with two JSON values", method: http.MethodPost, path: base, body: `{` + valid + `}{}`, status: 400, code: "VALIDATION_FAILED",
			headers: key},
		{name: "update with JSON that does not parse", method: http.MethodPatch, path: item, body: `{"entry_version":`, status: 400,
			code: "VALIDATION_FAILED"},
		{name: "update with an entry version below 1", method: http.MethodPatch, path: item, body: `{"entry_version":0,"lead":false}`, status: 400,
			code: "VALIDATION_FAILED", field: "entry_version"},
		{name: "removal with an entry version below 1", method: http.MethodDelete, path: item + "?entry_version=0", status: 400,
			code: "VALIDATION_FAILED", field: "entry_version"},
		{name: "update on a malformed Tender", method: http.MethodPatch, path: "/api/v1/tenders/x/partners/" + uuid.NewString(),
			body: `{"entry_version":1}`, status: 404, code: "TENDER_NOT_FOUND"},
		{name: "removal on a malformed Tender", method: http.MethodDelete, path: "/api/v1/tenders/x/partners/" + uuid.NewString() + "?entry_version=1",
			status: 404, code: "TENDER_NOT_FOUND"},
		{name: "list of a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/partners", status: 404, code: "TENDER_NOT_FOUND"},
	})
}

func TestPartnerPatch_ContactName_NullClearsAbsentKeepsValueSets(t *testing.T) {
	patchOf := func(body string) commercial.PartnerPatch {
		var req partnerUpdateBody
		require.NoError(t, json.Unmarshal([]byte(body), &req))
		return partnerPatch([]byte(body), req)
	}
	cleared := patchOf(`{"entry_version":1,"contact_name":null}`)
	assert.True(t, cleared.ClearContactName)
	assert.Nil(t, cleared.ContactName)
	assert.True(t, cleared.Touches())

	absent := patchOf(`{"entry_version":1,"lead":true}`)
	assert.False(t, absent.ClearContactName)
	assert.Nil(t, absent.ContactName)

	set := patchOf(`{"entry_version":1,"contact_name":"Sam"}`)
	assert.False(t, set.ClearContactName)
	assert.Equal(t, "Sam", *set.ContactName)
}

func TestPartnerPatch_SharePct_KeptAsWritten(t *testing.T) {
	for _, share := range []string{"50.0", "33.333333333333333333", "0.10"} {
		body := `{"entry_version":1,"share_pct":` + share + `}`
		var req partnerUpdateBody
		require.NoError(t, json.Unmarshal([]byte(body), &req))
		got := partnerPatch([]byte(body), req)
		require.NotNil(t, got.SharePct, share)
		assert.Equal(t, share, got.SharePct.String(), "the share is stored as written")
	}
}

func TestPartnerRoutesBelongToPhase2(t *testing.T) {
	var seen int
	for _, rt := range (&partnerHandlers{}).routes() {
		seen++
		assert.Equal(t, 2, rt.Phase, "%s %s (§1.3 puts joint-venture partners in release phase 2)", rt.Method, rt.Path)
	}
	assert.Equal(t, 4, seen)
}

func TestPartnerJSON(t *testing.T) {
	deliverable, user := uuid.New(), uuid.New()
	removedAt := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)

	bare := commercial.Partner{ID: uuid.New(), Organisation: "Acme", SharePct: "40.5", Contributions: []commercial.Contribution{}, EntryVersion: 1}
	raw, err := json.Marshal(partnerJSON(bare))
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal(raw, &got))
	assert.EqualValues(t, 40.5, got["share_pct"], "the share is a JSON number")
	assert.Equal(t, []any{}, got["contributions"], "no contribution is an empty list, not null")
	for _, absent := range []string{"contact_name", "removed_at", "removed_by_user_id"} {
		assert.NotContains(t, got, absent)
	}

	full := bare
	full.ContactName, full.RemovedAt, full.RemovedBy = new("Sam"), &removedAt, &user
	full.Contributions = []commercial.Contribution{{DeliverableID: &deliverable}}
	raw, err = json.Marshal(partnerJSON(full))
	require.NoError(t, err)
	got = map[string]any{}
	require.NoError(t, json.Unmarshal(raw, &got))
	assert.Equal(t, "Sam", got["contact_name"])
	assert.Equal(t, "2026-12-01T09:30:00Z", got["removed_at"])
	assert.Equal(t, user.String(), got["removed_by_user_id"])
	assert.Equal(t, []any{map[string]any{"deliverable_id": deliverable.String()}}, got["contributions"])
}

// ptHTTP is the partner routes over a Partners service whose ports are mocks. Every transaction runs its function in
// place, no idempotency key is held, and the caller is a Tender Admin. A test says which Tender the access port loads
// and which list the store holds.
type ptHTTP struct {
	router  http.Handler
	store   *commercialmocks.MockPartnerStore
	crypto  *mocks.MockEncrypter
	tenders *lifecyclemocks.MockTenderAccess
	tender  uuid.UUID
	tenant  uuid.UUID
}

func newPtHTTP(t *testing.T) *ptHTTP {
	t.Helper()
	ctrl := gomock.NewController(t)
	h := &ptHTTP{
		store: commercialmocks.NewMockPartnerStore(ctrl), crypto: mocks.NewMockEncrypter(ctrl),
		tenders: lifecyclemocks.NewMockTenderAccess(ctrl), tender: uuid.New(), tenant: uuid.New(),
	}
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	keys := mocks.NewMockIdempotencyStore(ctrl)
	keys.EXPECT().Lookup(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	keys.EXPECT().Claim(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	keys.EXPECT().SetPending(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	keys.EXPECT().Complete(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	h.tenders.EXPECT().Lock(gomock.Any(), gomock.Any(), h.tender).Return(lifecycle.Tender{ID: h.tender, State: lifecycle.StateActive}, nil).AnyTimes()
	h.tenders.EXPECT().RequireTenderBDOrAdmin(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	log := mocks.NewMockEvidenceLog(ctrl)
	log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, _ evidence.Draft) (evidence.Entry, error) {
		return evidence.Entry{}, nil
	}).AnyTimes()
	h.crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), commercial.TablePartners, h.tender, gomock.Any()).Return("sealed", nil).AnyTimes()
	h.store.EXPECT().Replace(gomock.Any(), gomock.Any(), h.tender, gomock.Any(), "sealed").Return(nil).AnyTimes()
	h.store.EXPECT().Unknown(gomock.Any(), gomock.Any(), h.tender, gomock.Any(), gomock.Any()).Return(nil, nil, nil).AnyTimes()
	svc := svccomm.NewPartners(svccomm.PartnerDeps{Tx: tx, Store: h.store, Tenders: h.tenders, Crypto: h.crypto, Evidence: log, Writes: write.NewRunner(tx, keys)})
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: builtPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Partners: svc}),
	})
	require.NoError(t, err)
	h.router = router
	return h
}

// loads makes the access port answer the Tender in the given state, or the refusal.
func (h *ptHTTP) loads(state lifecycle.State, refusal error) {
	h.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), h.tender, gomock.Any(), gomock.Any()).
		Return(lifecycle.Tender{ID: h.tender, State: state}, refusal).AnyTimes()
}

// holds makes the store keep the list as ciphertext that decrypts to it, or no list at all.
func (h *ptHTTP) holds(t *testing.T, list commercial.Partners) {
	t.Helper()
	if list == nil {
		h.store.EXPECT().Protected(gomock.Any(), gomock.Any(), h.tender).Return(nil, nil).AnyTimes()
		return
	}
	plain, err := json.Marshal(list)
	require.NoError(t, err)
	stored := "stored"
	h.store.EXPECT().Protected(gomock.Any(), gomock.Any(), h.tender).Return(&stored, nil).AnyTimes()
	h.crypto.EXPECT().Decrypt(gomock.Any(), gomock.Any(), []port.Protected{{Table: commercial.TablePartners, RowID: h.tender, Ciphertext: stored}}).
		Return([][]byte{plain}, nil).AnyTimes()
}

func (h *ptHTTP) do(method, path, body string, headers ...string) *httptest.ResponseRecorder {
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

func (h *ptHTTP) base() string { return "/tenders/" + h.tender.String() + "/partners" }

func (h *ptHTTP) item(id uuid.UUID) string { return h.base() + "/" + id.String() }

func ptPartner(share string, lead bool) commercial.Partner {
	return commercial.Partner{
		ID: uuid.New(), Organisation: "Acme", SharePct: json.Number(share), Lead: lead, Contributions: []commercial.Contribution{}, EntryVersion: 1,
	}
}

func TestPartnerListAnswersThePartnersAndTheCompanyShare(t *testing.T) {
	h := newPtHTTP(t)
	deliverable := uuid.New()
	partner := ptPartner("40.5", true)
	partner.Contributions = []commercial.Contribution{{DeliverableID: &deliverable}}
	h.loads(lifecycle.StateActive, nil)
	h.holds(t, commercial.Partners{partner})

	w := h.do(http.MethodGet, h.base(), "")

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got := decodeBody(t, w)
	assert.EqualValues(t, 59.5, got["company_share_pct"])
	items := got["partners"].([]any)
	require.Len(t, items, 1)
	first := items[0].(map[string]any)
	assert.Equal(t, partner.ID.String(), first["id"])
	assert.EqualValues(t, 40.5, first["share_pct"])
	assert.Equal(t, []any{map[string]any{"deliverable_id": deliverable.String()}}, first["contributions"])
}

func TestPartnerListOfATenderWithoutPartnersAnswersAnEmptyList(t *testing.T) {
	h := newPtHTTP(t)
	h.loads(lifecycle.StateActive, nil)
	h.holds(t, nil)

	w := h.do(http.MethodGet, h.base(), "")

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got := decodeBody(t, w)
	assert.Equal(t, []any{}, got["partners"])
	assert.EqualValues(t, 100, got["company_share_pct"])
}

func TestPartnerListRendersTheRefusalOfTheService(t *testing.T) {
	h := newPtHTTP(t)
	h.loads(lifecycle.StateActive, errcode.New(errcode.TenderNotFound, ""))

	w := h.do(http.MethodGet, h.base(), "")

	require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
	assert.Equal(t, "TENDER_NOT_FOUND", decodeBody(t, w)["errorCode"])
}

func TestPartnerAddAnswers201WithTheNewPartner(t *testing.T) {
	h := newPtHTTP(t)
	deliverable, section := uuid.New(), uuid.New()
	h.loads(lifecycle.StateActive, nil)
	h.holds(t, nil)
	body := fmt.Sprintf(`{"organisation":"Acme","share_pct":25.5,"lead":true,"contact_name":"Sam","contributions":[{"deliverable_id":"%s"},{"section_id":"%s"}]}`,
		deliverable, section)

	w := h.do(http.MethodPost, h.base(), body, "Idempotency-Key", "k-"+uuid.NewString())

	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	got := decodeBody(t, w)
	assert.Equal(t, "Acme", got["organisation"])
	assert.EqualValues(t, 25.5, got["share_pct"])
	assert.Equal(t, true, got["lead"])
	assert.Equal(t, "Sam", got["contact_name"])
	assert.EqualValues(t, 1, got["entry_version"])
	assert.Equal(t, []any{map[string]any{"deliverable_id": deliverable.String()}, map[string]any{"section_id": section.String()}}, got["contributions"])
}

func TestPartnerAddRendersTheRefusalOfTheService(t *testing.T) {
	existing := ptPartner("10", true)
	for _, tc := range []struct {
		name   string
		state  lifecycle.State
		status int
		code   string
	}{
		{name: "a second lead", state: lifecycle.StateActive, status: http.StatusUnprocessableEntity, code: "PARTNER_RULE_VIOLATED"},
		{name: "a closed Tender", state: lifecycle.StateLost, status: http.StatusConflict, code: "TENDER_CLOSED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newPtHTTP(t)
			h.loads(tc.state, nil)
			h.holds(t, commercial.Partners{existing})

			w := h.do(http.MethodPost, h.base(), `{"organisation":"Beta","share_pct":20,"lead":true}`, "Idempotency-Key", "k-"+uuid.NewString())

			require.Equal(t, tc.status, w.Code, w.Body.String())
			assert.Equal(t, tc.code, decodeBody(t, w)["errorCode"])
		})
	}
}

func TestPartnerUpdateAnswers200WithTheChangedPartner(t *testing.T) {
	h := newPtHTTP(t)
	deliverable := uuid.New()
	existing := ptPartner("10", false)
	h.loads(lifecycle.StateActive, nil)
	h.holds(t, commercial.Partners{existing})
	body := fmt.Sprintf(`{"entry_version":1,"organisation":"Beta","share_pct":30,"lead":true,"contributions":[{"deliverable_id":"%s"}]}`, deliverable)

	w := h.do(http.MethodPatch, h.item(existing.ID), body)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got := decodeBody(t, w)
	assert.Equal(t, existing.ID.String(), got["id"])
	assert.Equal(t, "Beta", got["organisation"])
	assert.EqualValues(t, 30, got["share_pct"])
	assert.Equal(t, true, got["lead"])
	assert.EqualValues(t, 2, got["entry_version"])
	assert.Equal(t, []any{map[string]any{"deliverable_id": deliverable.String()}}, got["contributions"])
}

func TestPartnerUpdateAndRemoveRenderTheRefusalOfTheService(t *testing.T) {
	live := ptPartner("10", false)
	gone := ptPartner("10", false)
	at := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)
	gone.RemovedAt = &at
	for _, tc := range []struct {
		name   string
		method string
		id     uuid.UUID
		body   string
		query  string
		status int
		code   string
	}{
		{name: "update of an unknown partner", method: http.MethodPatch, id: uuid.New(), body: `{"entry_version":1,"lead":true}`,
			status: http.StatusNotFound, code: "PARTNER_NOT_FOUND"},
		{name: "update of a removed partner", method: http.MethodPatch, id: gone.ID, body: `{"entry_version":1,"lead":true}`,
			status: http.StatusConflict, code: "PARTNER_REMOVED"},
		{name: "removal of an unknown partner", method: http.MethodDelete, id: uuid.New(), query: "?entry_version=1",
			status: http.StatusNotFound, code: "PARTNER_NOT_FOUND"},
		{name: "removal of a removed partner", method: http.MethodDelete, id: gone.ID, query: "?entry_version=1",
			status: http.StatusConflict, code: "PARTNER_REMOVED"},
		{name: "removal at a version that is not current", method: http.MethodDelete, id: live.ID, query: "?entry_version=7",
			status: http.StatusConflict, code: "OPTIMISTIC_LOCK_CONFLICT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newPtHTTP(t)
			h.loads(lifecycle.StateActive, nil)
			h.holds(t, commercial.Partners{live, gone})

			w := h.do(tc.method, h.item(tc.id)+tc.query, tc.body)

			require.Equal(t, tc.status, w.Code, w.Body.String())
			assert.Equal(t, tc.code, decodeBody(t, w)["errorCode"])
		})
	}
}

func TestPartnerRemoveAnswers200WithTheRemovedPartner(t *testing.T) {
	h := newPtHTTP(t)
	existing := ptPartner("10", false)
	h.loads(lifecycle.StateActive, nil)
	h.holds(t, commercial.Partners{existing})

	w := h.do(http.MethodDelete, h.item(existing.ID)+"?entry_version=1", "")

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got := decodeBody(t, w)
	assert.Equal(t, existing.ID.String(), got["id"])
	assert.EqualValues(t, 2, got["entry_version"])
	assert.NotEmpty(t, got["removed_at"])
	assert.NotEmpty(t, got["removed_by_user_id"])
}

func TestPartnerBodyWithMoreThan500ContributionsIsRefused(t *testing.T) {
	h := newPtHTTP(t)
	contributions := strings.TrimSuffix(strings.Repeat(`{"section_id":"`+uuid.NewString()+`"},`, 501), ",")
	existing := ptPartner("10", false)

	add := h.do(http.MethodPost, h.base(), `{"organisation":"A","share_pct":1,"lead":false,"contributions":[`+contributions+`]}`, "Idempotency-Key", "k1")
	update := h.do(http.MethodPatch, h.item(existing.ID), `{"entry_version":1,"contributions":[`+contributions+`]}`)

	for name, w := range map[string]*httptest.ResponseRecorder{"add": add, "update": update} {
		require.Equal(t, http.StatusBadRequest, w.Code, name+": "+w.Body.String())
		assert.Equal(t, "VALIDATION_FAILED", decodeBody(t, w)["errorCode"], name)
		assert.Contains(t, w.Body.String(), "contributions", name)
	}
}
