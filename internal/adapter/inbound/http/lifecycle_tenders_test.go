package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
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
	tenders := svclc.NewTenders(svclc.NewAccess(depts, mocks.NewMockGrants(ctrl), a.store), a.store, a.log, a.out, write.NewRunner(tx, a.keys), a.crypto)
	r, err := NewRouter(Config{Gin: ginConfig(), AppEnv: "dev", DeployedPhase: 1, DB: okPing(),
		Routes: ServiceRoutes(&Handlers{Tenders: &TenderHandlers{Tenders: tenders}})})
	require.NoError(t, err)
	a.router = r
	return a
}

var adminHeaders = map[string]string{
	headerTenantID: uuid.NewString(), headerUserID: uuid.NewString(), headerTenantRoles: "tender_admin",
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
	tenant := uuid.MustParse(adminHeaders[headerTenantID])
	var created lifecycle.Tender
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

func TestListTenderRoute(t *testing.T) {
	a := newTenderAPI(t)
	first, second := uuid.New(), uuid.New()
	at := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	cursor := encodeCursor(at, first)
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
	_, _, ok := decodeCursor(*body.NextCursor)
	assert.True(t, ok)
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

func TestCursorRoundTrip(t *testing.T) {
	at, id := time.Date(2026, 12, 3, 9, 0, 0, 123, time.UTC), uuid.New()
	gotAt, gotID, ok := decodeCursor(encodeCursor(at, id))
	require.True(t, ok)
	assert.True(t, at.Equal(gotAt))
	assert.Equal(t, id, gotID)
	for _, bad := range []string{"", "!!", "e30"} {
		_, _, ok := decodeCursor(bad)
		assert.False(t, ok, bad)
	}
}

func TestHoldRoute(t *testing.T) {
	a := newTenderAPI(t)
	tenant := uuid.MustParse(adminHeaders[headerTenantID])
	tid := uuid.New()
	cur := lifecycle.Tender{ID: tid, TenantID: tenant, State: lifecycle.StateActive}
	a.store.EXPECT().Get(gomock.Any(), tenant, tid).Return(cur, nil).Times(2)
	a.crypto.EXPECT().Encrypt(gomock.Any(), tenant, "evidence_entry_text", gomock.Any(), gomock.Any()).Return("vault:v1:x", nil)
	a.keys.EXPECT().Claim(gomock.Any(), tenant, "k1", gomock.Any(), nil).Return(nil, nil)
	a.store.EXPECT().GetForUpdate(gomock.Any(), tenant, tid).Return(cur, nil)
	a.store.EXPECT().Move(gomock.Any(), tenant, tid, lifecycle.StateActive, lifecycle.StateOnHold).Return(lifecycle.Tender{ID: tid, TenantID: tenant, State: lifecycle.StateOnHold}, nil)
	a.store.EXPECT().SetStagesWanted(gomock.Any(), tenant, tid, lifecycle.PosturePaused).Return(nil)
	a.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{Seq: 3}, nil)
	a.out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(nil)
	a.keys.EXPECT().Complete(gomock.Any(), tenant, "k1", gomock.Any()).Return(nil)
	a.store.EXPECT().PendingEngineCalls(gomock.Any(), tenant, tid).Return(1, nil)

	w := a.do(http.MethodPost, "/api/v1/tenders/"+tid.String()+"/hold", `{"reason":"client asked","at_counterparty_request":true}`, map[string]string{"Idempotency-Key": "k1"})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, float64(1), body["engine_calls_pending"])
	assert.Contains(t, body, "tender")
}

func TestMoveRouteRefusals(t *testing.T) {
	tid := uuid.NewString()
	key := map[string]string{"Idempotency-Key": "k"}
	tests := []struct {
		name, path, body string
		extra            map[string]string
		code             string
	}{
		{name: "hold without a key", path: "hold", body: `{"reason":"x"}`, code: "IDEMPOTENCY_KEY_REQUIRED"},
		{name: "hold without a reason", path: "hold", body: `{}`, extra: key, code: "VALIDATION_FAILED"},
		{name: "resume with a reason over 2000", path: "resume", body: `{"reason":"` + strings.Repeat("a", 2001) + `"}`, extra: key, code: "VALIDATION_FAILED"},
		{name: "withdrawal without a party", path: "counterparty-withdrawal", body: `{"reason":"x"}`, extra: key, code: "VALIDATION_FAILED"},
		{name: "lapse with an empty reason", path: "lapse", body: `{"reason":""}`, extra: key, code: "VALIDATION_FAILED"},
		{name: "contract execution without a date", path: "contract-execution", body: `{}`, extra: key, code: "VALIDATION_FAILED"},
		{name: "contract execution with a bad date", path: "contract-execution", body: `{"executed_on":"1/12/2026"}`, extra: key, code: "VALIDATION_FAILED"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newTenderAPI(t).do(http.MethodPost, "/api/v1/tenders/"+tid+"/"+tt.path, tt.body, tt.extra)
			assert.Equal(t, tt.code, errorCode(w), w.Body.String())
		})
	}
}
