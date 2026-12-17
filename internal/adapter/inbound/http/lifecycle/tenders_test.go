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
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

type tenderAPI struct {
	router *gin.Engine
	store  *lifecyclemocks.MockStore
	keys   *mocks.MockIdempotencyStore
	log    *mocks.MockEvidenceLog
	out    *mocks.MockOutbox
	crypto *mocks.MockEncrypter
}

func newTenderAPI(t *testing.T) *tenderAPI {
	t.Helper()
	ctrl := gomock.NewController(t)
	a := &tenderAPI{store: lifecyclemocks.NewMockStore(ctrl), keys: mocks.NewMockIdempotencyStore(ctrl),
		log: mocks.NewMockEvidenceLog(ctrl), out: mocks.NewMockOutbox(ctrl), crypto: mocks.NewMockEncrypter(ctrl)}
	depts := mocks.NewMockSystemDepartments(ctrl)
	depts.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(access.SystemDepartments{}, nil).AnyTimes()
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	a.store.EXPECT().LiveStages(gomock.Any(), gomock.Any(), gomock.Any()).Return(map[uuid.UUID][]lifecycle.LiveStage{}, nil).AnyTimes()
	a.store.EXPECT().BidCostItems(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	a.store.EXPECT().TenantBidCostCategories(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	tenders := svclc.NewTenders(svclc.NewAccess(depts, mocks.NewMockGrants(ctrl), a.store), a.store, a.log, a.out, write.NewRunner(tx, a.keys), a.crypto)
	r, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "dev", DeployedPhase: 1, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Tenders: tenders}),
	})
	require.NoError(t, err)
	a.router = r
	return a
}

var adminHeaders = map[string]string{
	"x-tenant-id": uuid.NewString(), "x-user-id": uuid.NewString(), "x-tenant-roles": "tender_admin",
	"Content-Type": "application/json",
}

func (a *tenderAPI) do(method, path, body string, extra map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for k, v := range adminHeaders {
		req.Header.Set(k, v)
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	a.router.ServeHTTP(w, req)
	return w
}

func errorCode(w *httptest.ResponseRecorder) string {
	var p map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &p)
	s, _ := p["errorCode"].(string)
	return s
}

func TestCreateTenderRoute(t *testing.T) {
	a := newTenderAPI(t)
	tenant := uuid.MustParse(adminHeaders["x-tenant-id"])
	var created lifecycle.Tender
	a.keys.EXPECT().Lookup(gomock.Any(), tenant, "k1").Return(nil, nil)
	a.keys.EXPECT().Claim(gomock.Any(), tenant, "k1", gomock.Any(), nil).Return(nil, nil)
	a.store.EXPECT().Insert(gomock.Any(), gomock.Any(), tenant, gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, id, tn uuid.UUID, in lifecycle.NewTender, at time.Time) (lifecycle.Tender, error) {
			created = lifecycle.Tender{ID: id, TenantID: tn, Title: in.Title, State: lifecycle.StateReceived, ReceivedAt: at}
			return created, nil
		})
	a.log.EXPECT().CreateTenderChain(gomock.Any(), tenant, gomock.Any()).Return(nil)
	a.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{Seq: 1}, nil)
	a.out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(nil)
	a.keys.EXPECT().Complete(gomock.Any(), tenant, "k1", gomock.Any()).Return(nil)
	a.store.EXPECT().Get(gomock.Any(), tenant, gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) (lifecycle.Tender, error) { return created, nil })

	w := a.do(http.MethodPost, "/api/v1/tenders", `{"title":"Bridge works"}`, map[string]string{"Idempotency-Key": "k1"})
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	assert.Equal(t, "/api/v1/tenders/"+created.ID.String(), w.Header().Get("Location"))
	var body map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, "received", body["state"])
	assert.Equal(t, "Received", body["headline"])
	assert.Contains(t, body, "live_stages")
}

func TestCreateTenderRoute_NegativeEstimatedValue_IsStoredAndAnswers201(t *testing.T) {
	a := newTenderAPI(t)
	tenant := uuid.MustParse(adminHeaders["x-tenant-id"])
	var stored lifecycle.NewTender
	var created lifecycle.Tender
	a.keys.EXPECT().Lookup(gomock.Any(), tenant, "k1").Return(nil, nil)
	a.keys.EXPECT().Claim(gomock.Any(), tenant, "k1", gomock.Any(), nil).Return(nil, nil)
	a.store.EXPECT().Insert(gomock.Any(), gomock.Any(), tenant, gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, id, tn uuid.UUID, in lifecycle.NewTender, at time.Time) (lifecycle.Tender, error) {
			stored = in
			created = lifecycle.Tender{ID: id, TenantID: tn, Title: in.Title, State: lifecycle.StateReceived, ReceivedAt: at,
				EstimatedValue: in.EstimatedValue, EstimatedValueCurrency: in.EstimatedValueCurrency}
			return created, nil
		})
	a.log.EXPECT().CreateTenderChain(gomock.Any(), tenant, gomock.Any()).Return(nil)
	a.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{Seq: 1}, nil)
	a.out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(nil)
	a.keys.EXPECT().Complete(gomock.Any(), tenant, "k1", gomock.Any()).Return(nil)
	a.store.EXPECT().Get(gomock.Any(), tenant, gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) (lifecycle.Tender, error) { return created, nil })

	w := a.do(http.MethodPost, "/api/v1/tenders", `{"title":"Bridge works","estimated_value":"-5.00","estimated_value_currency":"USD"}`,
		map[string]string{"Idempotency-Key": "k1"})

	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	require.NotNil(t, stored.EstimatedValue)
	assert.Equal(t, "-5.00", *stored.EstimatedValue)
	var body map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, "-5.00", body["estimated_value"])
}

func TestBidCostRoute_TenantAdminWithoutTheTenderAdminRole_Answers403(t *testing.T) {
	a := newTenderAPI(t)

	w := a.do(http.MethodPut, "/api/v1/tenders/"+uuid.NewString()+"/bid-cost", `{"record_version":1,"categories":{"staff_time":"10.00"},"currency":"USD"}`,
		map[string]string{"x-tenant-roles": "tenant_admin"})

	require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	assert.Equal(t, "ROLE_INSUFFICIENT", errorCode(w))
}

func TestEditTenderRoute_BDOwnerOfAnyUUID_IsStoredWithoutAMembershipRead(t *testing.T) {
	a := newTenderAPI(t)
	tenant, tid, owner := uuid.MustParse(adminHeaders["x-tenant-id"]), uuid.New(), uuid.New()
	open := lifecycle.Tender{ID: tid, TenantID: tenant, State: lifecycle.StateAssessing, Title: "New", RecordVersion: 2}
	a.store.EXPECT().Get(gomock.Any(), tenant, tid).Return(open, nil)
	a.store.EXPECT().GetForUpdate(gomock.Any(), tenant, tid).Return(open, nil)
	var patched lifecycle.Patch
	a.store.EXPECT().UpdateMetadata(gomock.Any(), tenant, tid, gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, p lifecycle.Patch) (lifecycle.Tender, error) {
			patched = p
			updated := open
			updated.BDOwnerUserID = p.BDOwnerUserID.Value
			return updated, nil
		})
	a.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{Seq: 5}, nil)
	a.out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(nil)

	w := a.do(http.MethodPatch, "/api/v1/tenders/"+tid.String(), `{"record_version":1,"bd_owner_user_id":"`+owner.String()+`"}`, nil)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.True(t, patched.BDOwnerUserID.Set)
	assert.Equal(t, owner, *patched.BDOwnerUserID.Value)
	var body map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, owner.String(), body["bd_owner_user_id"])
}

func TestTenderWriteRoutes_RequestShapeIsJudgedBeforeTheRole(t *testing.T) {
	member := map[string]string{"x-tenant-roles": "tenant_member"}
	withKey := func(extra map[string]string) map[string]string {
		out := map[string]string{"Idempotency-Key": "k1"}
		for k, v := range member {
			out[k] = v
		}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	path := "/api/v1/tenders/" + uuid.NewString()
	cases := []struct {
		name, method, path, body string
		headers                  map[string]string
		status                   int
		code                     string
	}{
		{name: "an acceptance with no key", method: http.MethodPost, path: path + "/acceptance", body: `{}`, headers: member, status: 400, code: "IDEMPOTENCY_KEY_REQUIRED"},
		{name: "an acceptance with an empty note", method: http.MethodPost, path: path + "/acceptance", body: `{"note":""}`, headers: withKey(nil), status: 400, code: "VALIDATION_FAILED"},
		{name: "an acceptance of another media type", method: http.MethodPost, path: path + "/acceptance", body: `{}`, headers: withKey(map[string]string{"Content-Type": "text/plain"}), status: 415, code: "UNSUPPORTED_MEDIA_TYPE"},
		{name: "a classification with a regime over 100 characters", method: http.MethodPut, path: path + "/classification", body: `{"regime":"` + strings.Repeat("r", 101) + `"}`, headers: member, status: 400, code: "VALIDATION_FAILED"},
		{name: "a bid cost with no version", method: http.MethodPut, path: path + "/bid-cost", body: `{}`, headers: member, status: 400, code: "VALIDATION_FAILED"},
		{name: "an edit with an unknown field", method: http.MethodPatch, path: path, body: `{"record_version":1,"colour":"red"}`, headers: member, status: 400, code: "VALIDATION_FAILED"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newTenderAPI(t).do(tc.method, tc.path, tc.body, tc.headers)

			assert.Equal(t, tc.status, w.Code, w.Body.String())
			assert.Equal(t, tc.code, errorCode(w))
		})
	}
}

func TestTenderRouteRefusals(t *testing.T) {
	tests := []struct {
		name, method, path, body string
		extra                    map[string]string
		status                   int
		code                     string
	}{
		{name: "create without a key (§10.3 rule 1)", method: http.MethodPost, path: "/api/v1/tenders", body: `{"title":"x"}`, status: 400, code: "IDEMPOTENCY_KEY_REQUIRED"},
		{name: "create with an unknown field", method: http.MethodPost, path: "/api/v1/tenders", body: `{"title":"x","colour":"red"}`, extra: map[string]string{"Idempotency-Key": "k"}, status: 400, code: "VALIDATION_FAILED"},
		{name: "create with another media type", method: http.MethodPost, path: "/api/v1/tenders", body: `{}`, extra: map[string]string{"Content-Type": "text/plain"}, status: 415, code: "UNSUPPORTED_MEDIA_TYPE"},
		{name: "a malformed path id is not found", method: http.MethodGet, path: "/api/v1/tenders/not-a-uuid", status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a list limit over 100", method: http.MethodGet, path: "/api/v1/tenders?limit=101", status: 400, code: "VALIDATION_FAILED"},
		{name: "a list with an unknown state", method: http.MethodGet, path: "/api/v1/tenders?state=open", status: 400, code: "VALIDATION_FAILED"},
		{name: "a list q of one character", method: http.MethodGet, path: "/api/v1/tenders?q=a", status: 400, code: "VALIDATION_FAILED"},
		{name: "a malformed cursor", method: http.MethodGet, path: "/api/v1/tenders?cursor=not.a.cursor", status: 400, code: "INVALID_CURSOR"},
		{name: "edit without record_version", method: http.MethodPatch, path: "/api/v1/tenders/" + uuid.NewString(), body: `{"title":"x"}`, status: 400, code: "VALIDATION_FAILED"},
		{name: "edit with an unknown field", method: http.MethodPatch, path: "/api/v1/tenders/" + uuid.NewString(), body: `{"record_version":1,"colour":"red"}`, status: 400, code: "VALIDATION_FAILED"},
		{name: "a regime longer than 100 characters", method: http.MethodPut, path: "/api/v1/tenders/" + uuid.NewString() + "/classification", body: `{"regime":"` + strings.Repeat("r", 101) + `"}`, status: 400, code: "VALIDATION_FAILED"},
		{name: "bid cost without record_version", method: http.MethodPut, path: "/api/v1/tenders/" + uuid.NewString() + "/bid-cost", body: `{}`, status: 400, code: "VALIDATION_FAILED"},
		{name: "acceptance with a note holding NUL", method: http.MethodPost, path: "/api/v1/tenders/" + uuid.NewString() + "/acceptance", body: `{"note":"a\u0000"}`, extra: map[string]string{"Idempotency-Key": "k"}, status: 400, code: "VALIDATION_FAILED"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newTenderAPI(t).do(tt.method, tt.path, tt.body, tt.extra)
			assert.Equal(t, tt.status, w.Code, w.Body.String())
			assert.Equal(t, tt.code, errorCode(w))
		})
	}
}

func TestAcceptRoute_NoteEmptyOrOver2000Characters_Returns400NamingTheField(t *testing.T) {
	path, key := "/api/v1/tenders/"+uuid.NewString()+"/acceptance", []string{"Idempotency-Key", "k1"}
	serveRefusals(t, []refusal{
		{name: "an empty note", method: http.MethodPost, path: path, body: `{"note":""}`, status: 400, code: "VALIDATION_FAILED", field: "note", headers: key},
		{name: "a note of 2001 characters", method: http.MethodPost, path: path, body: `{"note":"` + strings.Repeat("n", 2001) + `"}`,
			status: 400, code: "VALIDATION_FAILED", field: "note", headers: key},
	})
}

func TestClassifyRoute_NoteOver2000Characters_Returns400NamingTheField(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{name: "a note of 2001 characters", body: `{"regime":"public","note":"` + strings.Repeat("n", 2001) + `"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newTenderAPI(t).do(http.MethodPut, "/api/v1/tenders/"+uuid.NewString()+"/classification", tc.body, nil)
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			var problem struct {
				ErrorCode string `json:"errorCode"`
				Errors    []struct {
					Field string `json:"field"`
				} `json:"validationErrors"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem))
			assert.Equal(t, "VALIDATION_FAILED", problem.ErrorCode)
			require.Len(t, problem.Errors, 1)
			assert.Equal(t, "note", problem.Errors[0].Field)
		})
	}
}

func TestClassifyRoute_BodyNamingNeitherAxis_AuthorizesBeforeItJudgesTheBody(t *testing.T) {
	t.Run("a caller who is neither Tender/BD nor Tender Admin answers 403", func(t *testing.T) {
		w := newTenderAPI(t).do(http.MethodPut, "/api/v1/tenders/"+uuid.NewString()+"/classification", `{}`,
			map[string]string{"x-tenant-roles": "tenant_member"})

		require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
		assert.Equal(t, "ROLE_INSUFFICIENT", errorCode(w))
	})
	t.Run("a Tender Admin on a Tender in reach answers 422 after the Tender is read", func(t *testing.T) {
		a := newTenderAPI(t)
		tenant, tid := uuid.MustParse(adminHeaders["x-tenant-id"]), uuid.New()
		a.store.EXPECT().Get(gomock.Any(), tenant, tid).Return(lifecycle.Tender{ID: tid, TenantID: tenant, State: lifecycle.StateAssessing}, nil)

		w := a.do(http.MethodPut, "/api/v1/tenders/"+tid.String()+"/classification", `{}`, nil)

		require.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())
		assert.Equal(t, "CLASSIFICATION_EMPTY", errorCode(w))
	})
}

func TestListTenderRoute(t *testing.T) {
	a := newTenderAPI(t)
	first, second := uuid.New(), uuid.New()
	at := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	cursor := web.EncodeCursor(at, first)
	a.store.EXPECT().List(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, f portlc.ListFilter) ([]lifecycle.Tender, error) {
		assert.Equal(t, 3, f.Limit)
		assert.Equal(t, []lifecycle.State{lifecycle.StateReceived, lifecycle.StateActive}, f.States)
		require.NotNil(t, f.AfterID)
		assert.Equal(t, first, *f.AfterID, "the cursor resumes after the last row")
		return []lifecycle.Tender{{ID: second, ReceivedAt: at, State: lifecycle.StateActive}, {ID: uuid.New(), ReceivedAt: at}, {ID: uuid.New(), ReceivedAt: at}}, nil
	})
	w := a.do(http.MethodGet, "/api/v1/tenders?limit=2&state=received&state=active&q=br&cursor="+cursor, "", nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body struct {
		Items      []map[string]any `json:"items"`
		NextCursor *string          `json:"next_cursor"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Len(t, body.Items, 2)
	assert.Equal(t, "Active", body.Items[0]["headline"])
	require.NotNil(t, body.NextCursor)
	assert.NotEmpty(t, *body.NextCursor)
}

func TestListTenderRouteAnswersAStoreFailureAsAServerError(t *testing.T) {
	a := newTenderAPI(t)
	a.store.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil, errors.New("database down"))
	w := a.do(http.MethodGet, "/api/v1/tenders", "", nil)
	assert.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
}

type listProblem struct {
	ErrorCode string `json:"errorCode"`
	Errors    []struct {
		Field string `json:"field"`
	} `json:"validationErrors"`
	Items json.RawMessage `json:"items"`
}

func decodeListProblem(t *testing.T, w *httptest.ResponseRecorder) listProblem {
	t.Helper()
	var p listProblem
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &p), w.Body.String())
	return p
}

func (p listProblem) fields() []string {
	out := make([]string, 0, len(p.Errors))
	for _, e := range p.Errors {
		out = append(out, e.Field)
	}
	return out
}

func TestListTenderRoute_SearchTextWithAControlCharacterOrBadUTF8_Returns400NamingQ(t *testing.T) {
	cases := []struct {
		name  string
		query string
	}{
		{name: "a bell character", query: "q=%07%07"},
		{name: "a NUL between letters", query: "q=a%00b"},
		{name: "bytes that are not UTF-8", query: "q=%ff%fe"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newTenderAPI(t).do(http.MethodGet, "/api/v1/tenders?"+tc.query, "", nil)
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			p := decodeListProblem(t, w)
			assert.Equal(t, "VALIDATION_FAILED", p.ErrorCode)
			assert.Equal(t, []string{"q"}, p.fields())
		})
	}
}

func TestListTenderRoute_SeveralBadFilters_Returns400ListingEveryField(t *testing.T) {
	cases := []struct {
		name   string
		query  string
		fields []string
	}{
		{name: "every filter bad", query: "state=open&limit=0&client_id=x&bd_owner_user_id=y&q=a",
			fields: []string{"limit", "state", "client_id", "bd_owner_user_id", "q"}},
		{name: "two states bad and a limit", query: "state=open&state=closed&limit=101", fields: []string{"limit", "state", "state"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newTenderAPI(t).do(http.MethodGet, "/api/v1/tenders?"+tc.query, "", nil)
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			p := decodeListProblem(t, w)
			assert.Equal(t, "VALIDATION_FAILED", p.ErrorCode)
			assert.ElementsMatch(t, tc.fields, p.fields())
		})
	}
}

func TestListTenderRoute_BadFilterWithABadCursor_AnswersTheFilterError(t *testing.T) {
	cases := []struct {
		name  string
		query string
		code  string
	}{
		{name: "bad limit and bad cursor", query: "limit=0&cursor=not.a.cursor", code: "VALIDATION_FAILED"},
		{name: "bad search text and bad cursor", query: "q=a&cursor=not.a.cursor", code: "VALIDATION_FAILED"},
		{name: "good filters and a bad cursor", query: "limit=5&cursor=not.a.cursor", code: "INVALID_CURSOR"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newTenderAPI(t).do(http.MethodGet, "/api/v1/tenders?"+tc.query, "", nil)
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			assert.Equal(t, tc.code, decodeListProblem(t, w).ErrorCode)
		})
	}
}

// lifecycleLiveStagesDown fails the live-stage read of a page and passes every other read to the mock.
type lifecycleLiveStagesDown struct{ *lifecyclemocks.MockStore }

func (lifecycleLiveStagesDown) LiveStages(context.Context, uuid.UUID, []uuid.UUID) (map[uuid.UUID][]lifecycle.LiveStage, error) {
	return nil, errors.New("live stage read failed")
}

func lifecycleListRouter(t *testing.T, store portlc.Store, grants *mocks.MockGrants) *gin.Engine {
	t.Helper()
	ctrl := gomock.NewController(t)
	depts := mocks.NewMockSystemDepartments(ctrl)
	depts.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(access.SystemDepartments{}, nil).AnyTimes()
	tenders := svclc.NewTenders(svclc.NewAccess(depts, grants, store), store, nil, nil, nil, nil)
	r, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "dev", DeployedPhase: 1, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Tenders: tenders}),
	})
	require.NoError(t, err)
	return r
}

func lifecycleServeList(r *gin.Engine, query string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/tenders?"+query, nil)
	req.Header.Set("x-tenant-id", uuid.NewString())
	req.Header.Set("x-user-id", uuid.NewString())
	req.Header.Set("x-tenant-roles", "tender_admin")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestListTenderRoute_LiveStageReadFails_Returns500WithoutAPartialPage(t *testing.T) {
	ctrl := gomock.NewController(t)
	store := lifecyclemocks.NewMockStore(ctrl)
	at := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	store.EXPECT().List(gomock.Any(), gomock.Any()).Return([]lifecycle.Tender{{ID: uuid.New(), ReceivedAt: at}, {ID: uuid.New(), ReceivedAt: at}}, nil)
	r := lifecycleListRouter(t, lifecycleLiveStagesDown{store}, mocks.NewMockGrants(ctrl))

	w := lifecycleServeList(r, "limit=5")
	require.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
	p := decodeListProblem(t, w)
	assert.Equal(t, "INTERNAL_ERROR", p.ErrorCode)
	assert.Empty(t, p.Items, "no row of the page is answered")
}

func TestListTenderRoute_ARoundAfterTheFirstFails_AbortsThePage(t *testing.T) {
	cases := []struct {
		name      string
		failRound int
		acl       bool
		status    int
		code      string
	}{
		{name: "store read fails in round 2", failRound: 2, status: 500, code: "INTERNAL_ERROR"},
		{name: "store read fails in round 3", failRound: 3, status: 500, code: "INTERNAL_ERROR"},
		{name: "access check fails in round 2", failRound: 2, acl: true, status: 503, code: "TENDER_ACL_UNAVAILABLE"},
		{name: "access check fails in round 3", failRound: 3, acl: true, status: 503, code: "TENDER_ACL_UNAVAILABLE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			store, grants := lifecyclemocks.NewMockStore(ctrl), mocks.NewMockGrants(ctrl)
			at := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
			reads, checks := 0, 0
			wantChecks := tc.failRound - 1
			if tc.acl {
				wantChecks++
			}
			store.EXPECT().List(gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, portlc.ListFilter) ([]lifecycle.Tender, error) {
				reads++
				if reads == tc.failRound && !tc.acl {
					return nil, errors.New("list read failed")
				}
				return []lifecycle.Tender{{ID: uuid.New(), Restricted: true, ReceivedAt: at}, {ID: uuid.New(), Restricted: true, ReceivedAt: at}}, nil
			}).Times(tc.failRound)
			grants.EXPECT().BatchCheck(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
				func(_ context.Context, _ uuid.UUID, pairs []port.GrantPair) ([]access.Grant, error) {
					checks++
					if checks == tc.failRound {
						return nil, errcode.New(errcode.TenderACLUnavailable, "")
					}
					return make([]access.Grant, len(pairs)), nil
				}).Times(wantChecks)
			r := lifecycleListRouter(t, store, grants)

			w := lifecycleServeList(r, "limit=1")
			require.Equal(t, tc.status, w.Code, w.Body.String())
			p := decodeListProblem(t, w)
			assert.Equal(t, tc.code, p.ErrorCode)
			assert.Empty(t, p.Items, "rows read in earlier rounds are not answered")
			assert.Equal(t, tc.failRound, reads, "the failing round was reached")
		})
	}
}

func TestEditTenderRoute_LiveStageOfAnOrdinaryStage_ListsItWithPackageCountZero(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, log := lifecyclemocks.NewMockStore(ctrl), mocks.NewMockEvidenceLog(ctrl)
	depts := mocks.NewMockSystemDepartments(ctrl)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	tenders := svclc.NewTenders(svclc.NewAccess(depts, mocks.NewMockGrants(ctrl), store), store, log, mocks.NewMockOutbox(ctrl),
		write.NewRunner(tx, mocks.NewMockIdempotencyStore(ctrl)), mocks.NewMockEncrypter(ctrl))
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "dev", DeployedPhase: 1, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Tenders: tenders}),
	})
	require.NoError(t, err)
	tenant, tid, stageID := uuid.MustParse(adminHeaders["x-tenant-id"]), uuid.New(), uuid.New()
	open := lifecycle.Tender{ID: tid, TenantID: tenant, State: lifecycle.StateAssessing, Title: "New", RecordVersion: 2}
	store.EXPECT().Get(gomock.Any(), tenant, tid).Return(open, nil)
	store.EXPECT().GetForUpdate(gomock.Any(), tenant, tid).Return(open, nil)
	store.EXPECT().UpdateMetadata(gomock.Any(), tenant, tid, gomock.Any()).Return(open, nil)
	log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{Seq: 5}, nil)
	store.EXPECT().LiveStages(gomock.Any(), tenant, []uuid.UUID{tid}).Return(map[uuid.UUID][]lifecycle.LiveStage{
		tid: {{ID: stageID, TenderID: tid, Type: "bid_preparation", State: "in_progress", WorkflowEnded: true}},
	}, nil)
	store.EXPECT().BidCostItems(gomock.Any(), tenant, tid).Return([]lifecycle.BidCostItem{
		{Category: lifecycle.BidCostStaffTime, Amount: "100.00"}, {Category: lifecycle.BidCostBonds, Amount: "0.00"},
	}, nil)
	store.EXPECT().TenantBidCostCategories(gomock.Any(), tenant).Return([]lifecycle.TenantBidCostCategory{{Key: "legal", Label: "Legal", Active: true}}, nil)
	a := &tenderAPI{router: router}

	w := a.do(http.MethodPatch, "/api/v1/tenders/"+tid.String(), `{"record_version":1,"title":"New"}`, nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body struct {
		LiveStages []map[string]any  `json:"live_stages"`
		Categories map[string]string `json:"categories"`
		Offered    []map[string]any  `json:"bid_cost_categories"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, map[string]string{"staff_time": "100.00", "bonds": "0.00"}, body.Categories, "the detail carries the set categories")
	require.Len(t, body.Offered, 8, "the seven standard categories and the tenant's active one")
	assert.Equal(t, map[string]any{"key": "staff_time", "label": nil, "standard": true, "required": true, "active": true}, body.Offered[0])
	assert.Equal(t, map[string]any{"key": "other", "label": nil, "standard": true, "required": false, "active": true}, body.Offered[6])
	assert.Equal(t, map[string]any{"key": "legal", "label": "Legal", "standard": false, "required": false, "active": true}, body.Offered[7])
	require.Len(t, body.LiveStages, 1)
	assert.Equal(t, map[string]any{
		"stage_id": stageID.String(), "stage_type": "bid_preparation", "state": "in_progress", "package_count": float64(0), "workflow_ended": true,
	}, body.LiveStages[0])
}

func TestEditTenderRoute_LiveStageOfAPackage_ListsItWithPackageCountOne(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, log := lifecyclemocks.NewMockStore(ctrl), mocks.NewMockEvidenceLog(ctrl)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	tenders := svclc.NewTenders(svclc.NewAccess(mocks.NewMockSystemDepartments(ctrl), mocks.NewMockGrants(ctrl), store), store, log,
		mocks.NewMockOutbox(ctrl), write.NewRunner(tx, mocks.NewMockIdempotencyStore(ctrl)), mocks.NewMockEncrypter(ctrl))
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "dev", DeployedPhase: 1, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Tenders: tenders}),
	})
	require.NoError(t, err)
	tenant, tid, stageID, packageID := uuid.MustParse(adminHeaders["x-tenant-id"]), uuid.New(), uuid.New(), uuid.New()
	open := lifecycle.Tender{ID: tid, TenantID: tenant, State: lifecycle.StateAssessing, Title: "New", RecordVersion: 2}
	store.EXPECT().Get(gomock.Any(), tenant, tid).Return(open, nil)
	store.EXPECT().GetForUpdate(gomock.Any(), tenant, tid).Return(open, nil)
	store.EXPECT().UpdateMetadata(gomock.Any(), tenant, tid, gomock.Any()).Return(open, nil)
	log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{Seq: 5}, nil)
	store.EXPECT().LiveStages(gomock.Any(), tenant, []uuid.UUID{tid}).Return(map[uuid.UUID][]lifecycle.LiveStage{
		tid: {{ID: stageID, TenderID: tid, Type: "subcontractor_procurement", State: "in_progress", PackageID: &packageID}},
	}, nil)
	store.EXPECT().BidCostItems(gomock.Any(), tenant, tid).Return(nil, nil)
	store.EXPECT().TenantBidCostCategories(gomock.Any(), tenant).Return(nil, nil)
	a := &tenderAPI{router: router}

	w := a.do(http.MethodPatch, "/api/v1/tenders/"+tid.String(), `{"record_version":1,"title":"New"}`, nil)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body struct {
		LiveStages []map[string]any `json:"live_stages"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.Len(t, body.LiveStages, 1)
	assert.Equal(t, float64(1), body.LiveStages[0]["package_count"])
}

func TestEditTenderRoute_TitleSetToNull_Returns400NamingTheTitle(t *testing.T) {
	serveRefusals(t, []refusal{
		{name: "a title that is null", method: http.MethodPatch, path: "/api/v1/tenders/" + uuid.NewString(), body: `{"record_version":1,"title":null}`,
			status: 400, code: "VALIDATION_FAILED", field: "title"},
		{name: "a null title beside a field that changes", method: http.MethodPatch, path: "/api/v1/tenders/" + uuid.NewString(),
			body: `{"record_version":1,"title":null,"sector":"roads"}`, status: 400, code: "VALIDATION_FAILED", field: "title"},
	})
}

func TestEditTenderRoute_ClosedTenderWithAClientThatIsMissing_AnswersTenderClosed(t *testing.T) {
	a := newTenderAPI(t)
	tenant, tid := uuid.MustParse(adminHeaders["x-tenant-id"]), uuid.New()
	a.store.EXPECT().Get(gomock.Any(), tenant, tid).Return(lifecycle.Tender{ID: tid, TenantID: tenant, State: lifecycle.StateLost, RecordVersion: 2}, nil)

	w := a.do(http.MethodPatch, "/api/v1/tenders/"+tid.String(), `{"record_version":2,"client_id":"`+uuid.NewString()+`"}`, nil)

	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Equal(t, "TENDER_CLOSED", errorCode(w))
}

func TestDecodePatch(t *testing.T) {
	p, err := decodePatch([]byte(`{"record_version":3,"client_id":null,"sector":"roads","win_probability_pct":40}`))
	require.NoError(t, err)
	assert.Equal(t, int64(3), p.RecordVersion)
	assert.True(t, p.ClientID.Set)
	assert.Nil(t, p.ClientID.Value, "null clears the field")
	assert.Equal(t, "roads", *p.Sector.Value)
	assert.Equal(t, 40, *p.WinProbabilityPct.Value)
	assert.False(t, p.Region.Set, "an absent field is left as it is")

	_, err = decodePatch([]byte(`{"record_version":"three"}`))
	assert.Error(t, err)
}

func TestBidCostRoute_FieldOutsideThePattern_Returns400NamingTheField(t *testing.T) {
	cases := []struct {
		name  string
		body  string
		field string
	}{
		{name: "category with a decimal comma", body: `{"record_version":1,"categories":{"staff_time":"12,5"},"currency":"AED"}`, field: "categories.staff_time"},
		{name: "category with three decimals", body: `{"record_version":1,"categories":{"bonds":"1.234"},"currency":"AED"}`, field: "categories.bonds"},
		{name: "category that is below zero", body: `{"record_version":1,"categories":{"consultants":"-1"},"currency":"AED"}`, field: "categories.consultants"},
		{name: "category that is not a number", body: `{"record_version":1,"categories":{"printing_courier":"abc"},"currency":"AED"}`, field: "categories.printing_courier"},
		{name: "category key outside the key form", body: `{"record_version":1,"categories":{"Travel":"10"},"currency":"AED"}`, field: "categories.Travel"},
		{name: "category amount of fifteen integer digits", body: `{"record_version":1,"categories":{"bonds":"100000000000000"},"currency":"AED"}`, field: "categories.bonds"},
		{name: "category with no currency", body: `{"record_version":1,"categories":{"staff_time":"10"}}`, field: "currency"},
		{name: "the removed amount field", body: `{"record_version":1,"amount":"10","currency":"AED"}`, field: "amount"},
		{name: "currency in lower case", body: `{"record_version":1,"currency":"usd"}`, field: "currency"},
		{name: "currency of two letters", body: `{"record_version":1,"currency":"US"}`, field: "currency"},
		{name: "currency of four letters", body: `{"record_version":1,"currency":"USDD"}`, field: "currency"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newTenderAPI(t).do(http.MethodPut, "/api/v1/tenders/"+uuid.NewString()+"/bid-cost", tc.body, nil)
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			var problem struct {
				ErrorCode string `json:"errorCode"`
				Errors    []struct {
					Field string `json:"field"`
				} `json:"validationErrors"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem))
			assert.Equal(t, "VALIDATION_FAILED", problem.ErrorCode)
			require.Len(t, problem.Errors, 1)
			assert.Equal(t, tc.field, problem.Errors[0].Field)
		})
	}
}

func TestBidCostRoute_UnknownKey_Returns400NamingTheKeyAndWritesNothing(t *testing.T) {
	a := newTenderAPI(t)
	tenant, tid := uuid.MustParse(adminHeaders["x-tenant-id"]), uuid.New()
	open := lifecycle.Tender{ID: tid, TenantID: tenant, State: lifecycle.StateActive, RecordVersion: 1}
	a.store.EXPECT().Get(gomock.Any(), tenant, tid).Return(open, nil)
	a.store.EXPECT().GetForUpdate(gomock.Any(), tenant, tid).Return(open, nil)
	a.store.EXPECT().ShareTenantBidCostCategories(gomock.Any(), tenant).Return(nil, nil)
	// No SetBidCostItems or UpdateBidCost expectation: a write before the refusal fails the test.

	w := a.do(http.MethodPut, "/api/v1/tenders/"+tid.String()+"/bid-cost", `{"record_version":1,"categories":{"travel":"10"},"currency":"AED"}`, nil)

	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	assert.Equal(t, "VALIDATION_FAILED", errorCode(w))
	assert.Contains(t, w.Body.String(), "categories.travel")
}

func TestTenderPathAndBodyRefusals(t *testing.T) {
	var rows []refusal
	rows = append(rows, refusal{name: "a read of a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x", status: 404, code: "TENDER_NOT_FOUND"})
	rows = append(rows, pathRefusals("an edit", http.MethodPatch, "/api/v1/tenders/%s", false, `{}`)...)
	rows = append(rows, pathRefusals("a bid cost", http.MethodPut, "/api/v1/tenders/%s/bid-cost", false, `{}`)...)
	rows = append(rows, pathRefusals("a classification", http.MethodPut, "/api/v1/tenders/%s/classification", false, `{}`)...)
	rows = append(rows, pathRefusals("an acceptance", http.MethodPost, "/api/v1/tenders/%s/acceptance", true, `{}`)...)
	rows = append(rows,
		refusal{name: "a filing with a body that is not JSON", method: http.MethodPost, path: "/api/v1/tenders", body: "x", status: 415,
			code: "UNSUPPORTED_MEDIA_TYPE", headers: []string{"Content-Type", "text/plain"}},
		refusal{name: "a filing without a key", method: http.MethodPost, path: "/api/v1/tenders", body: `{"title":"Bridge"}`, status: 400,
			code: "IDEMPOTENCY_KEY_REQUIRED"},
		refusal{name: "an edit whose body is not an object", method: http.MethodPatch, path: "/api/v1/tenders/" + uuid.NewString(), body: `[]`, status: 400,
			code: "VALIDATION_FAILED"},
		refusal{name: "an acceptance without a key", method: http.MethodPost, path: "/api/v1/tenders/" + uuid.NewString() + "/acceptance", body: `{}`,
			status: 400, code: "IDEMPOTENCY_KEY_REQUIRED"},
	)
	serveRefusals(t, rows)
}
