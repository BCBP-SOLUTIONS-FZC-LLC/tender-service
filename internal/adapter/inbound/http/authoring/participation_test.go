package authoring

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
)

func TestParticipationRequestValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &participationHandlers{}
	cases := []struct {
		name       string
		handler    gin.HandlerFunc
		target     string
		body       string
		capability string
		question   string
		want       int
	}{
		{"an answer names input_required", h.answer, "/", `{"record_version":1}`, "", uuid.NewString(), http.StatusBadRequest},
		{"an answer names the record version", h.answer, "/", `{"input_required":true}`, "", uuid.NewString(), http.StatusBadRequest},
		{"a malformed question id is not found", h.answer, "/", `{}`, "", "x", http.StatusNotFound},
		{"a question list state is a question state", h.questions, "/?state=maybe", ``, "", "", http.StatusBadRequest},
		{"a preference names automation", h.setPreference, "/", `{}`, "offer_db", "", http.StatusBadRequest},
		{"a capability is at most 128 characters", h.setPreference, "/", `{"automation":true}`, strings.Repeat("c", 129), "", http.StatusBadRequest},
		{"an addendum cursor is one the route issued", h.addenda, "/?cursor=bad", ``, "", "", http.StatusBadRequest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(w)
			ctx.Request = httptest.NewRequest(http.MethodPost, c.target, strings.NewReader(c.body))
			ctx.Request.Header.Set("Idempotency-Key", "k")
			ctx.Request.Header.Set("Content-Type", "application/json")
			ctx.Params = gin.Params{
				{Key: "tender_id", Value: uuid.NewString()}, {Key: "question_id", Value: c.question}, {Key: "capability", Value: c.capability},
			}
			c.handler(ctx)
			assert.Equal(t, c.want, w.Code, w.Body.String())
		})
	}
}

func TestParticipationRouteRefusals(t *testing.T) {
	q := "/tenders/{tender_id}/participation-questions"
	serveRefusals(t, slices.Concat(
		family(http.MethodGet, q, false, false),
		family(http.MethodPost, q+"/{question_id}/answer", true, true),
		[]refusal{
			invalid("a question list in no state", http.MethodGet, q, "?state=maybe", "", "state"),
			invalid("a question list with a Stage that is no id", http.MethodGet, q, "?stage_id=x", "", "stage_id"),
			badCursor(q),
			invalid("an answer with no record version", http.MethodPost, q+"/{question_id}/answer", "", `{"input_required":true}`, "record_version", jsonKey...),
			invalid("a preference list with a limit out of range", http.MethodGet, "/drafting-preferences", "?limit=0", "", "limit"),
			badCursor("/drafting-preferences"),
			{name: "a preference on a capability that is too long", method: http.MethodPut, path: "/api/v1/drafting-preferences/" + strings.Repeat("c", 129),
				body: `{"automation":true}`, status: http.StatusBadRequest, code: "VALIDATION_FAILED", field: "capability"},
			{name: "a preference with a body that is not JSON", method: http.MethodPut, path: "/api/v1/drafting-preferences/offer_db", body: `x`,
				status: http.StatusUnsupportedMediaType, code: "UNSUPPORTED_MEDIA_TYPE", headers: text},
			{name: "a preference with an unknown field", method: http.MethodPut, path: "/api/v1/drafting-preferences/offer_db", body: `{"unexpected":1}`,
				status: http.StatusBadRequest, code: "VALIDATION_FAILED", field: "unexpected"},
			{name: "a removal of a capability that is too long", method: http.MethodDelete, path: "/api/v1/drafting-preferences/" + strings.Repeat("c", 129),
				status: http.StatusBadRequest, code: "VALIDATION_FAILED", field: "capability"},
			invalid("an addendum queue with a Tender that is no id", http.MethodGet, "/addendum-reviews", "?tender_id=x", "", "tender_id"),
			invalid("an addendum queue with a limit out of range", http.MethodGet, "/addendum-reviews", "?limit=0", "", "limit"),
		},
	))
}

func TestCapabilityIsRequired(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(w)
	ctx.Request = httptest.NewRequest(http.MethodPut, "/", strings.NewReader(`{"automation":true}`))
	_, ok := capabilityOf(ctx)
	assert.False(t, ok, "a route reached with no capability is refused")
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "capability")
}

// authoringQuestionsEnv serves the question list through the real router over strict fakes: a call a case does not
// expect fails the test.
type authoringQuestionsEnv struct {
	router *gin.Engine
	tender uuid.UUID
	store  *authoringmocks.MockStore
	loads  *lifecyclemocks.MockTenderAccess
	filter *portauth.QuestionFilter
}

func newAuthoringQuestionsEnv(t *testing.T) *authoringQuestionsEnv {
	t.Helper()
	ctrl := gomock.NewController(t)
	e := &authoringQuestionsEnv{
		tender: uuid.New(), store: authoringmocks.NewMockStore(ctrl), loads: lifecyclemocks.NewMockTenderAccess(ctrl),
	}
	svc := svcauth.New(svcauth.Deps{Store: e.store, Tenders: e.loads, Engine: lifecyclemocks.NewMockWorkflowEngine(ctrl)})
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Authoring: svc}),
	})
	require.NoError(t, err)
	e.router = router
	return e
}

func (e *authoringQuestionsEnv) loadsTender() {
	e.loads.EXPECT().Load(gomock.Any(), gomock.Any(), e.tender, access.LevelView, false).Return(lifecycle.Tender{ID: e.tender}, nil)
}

// storeReturns answers the list query with the rows and records the filter it was asked for.
func (e *authoringQuestionsEnv) storeReturns(rows []authoring.Question, err error) {
	e.store.EXPECT().Questions(gomock.Any(), gomock.Any(), e.tender, gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, f portauth.QuestionFilter) ([]authoring.Question, error) {
			e.filter = &f
			return rows, err
		})
}

func (e *authoringQuestionsEnv) get(query string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/tenders/"+e.tender.String()+"/participation-questions"+query, nil)
	req.Header.Set("x-tenant-id", uuid.NewString())
	req.Header.Set("x-user-id", uuid.NewString())
	w := httptest.NewRecorder()
	e.router.ServeHTTP(w, req)
	return w
}

func authoringQuestionRows(n int) []authoring.Question {
	rows := make([]authoring.Question, n)
	for i := range rows {
		rows[i] = authoring.Question{
			ID: uuid.New(), StageID: uuid.New(), DeliverableKey: "hse", DepartmentID: uuid.New(), NodeKey: "Fin/Ask",
			Plan: authoring.Plan{Title: "HSE plan"}, State: authoring.QuestionYes, RecordVersion: int64(i + 1),
		}
	}
	return rows
}

func TestParticipationQuestionsList_Page_ReturnsItemsAndCursor(t *testing.T) {
	zeroCursor := strings.Repeat("A", 22)
	last := authoringQuestionRows(3)
	cases := []struct {
		name      string
		query     string
		rows      []authoring.Question
		wantLimit int
		wantAfter uuid.UUID
		wantItems int
		wantNext  bool
	}{
		{name: "no limit asks for the default page of 50 and one more", rows: authoringQuestionRows(51), wantLimit: 51, wantItems: 50, wantNext: true},
		{name: "a limit of 1 is accepted", query: "?limit=1", rows: authoringQuestionRows(1), wantLimit: 2, wantItems: 1},
		{name: "a limit of 100 is accepted", query: "?limit=100", rows: authoringQuestionRows(1), wantLimit: 101, wantItems: 1},
		{name: "an exact fit has no next page", query: "?limit=3", rows: last, wantLimit: 4, wantItems: 3},
		{name: "a page cut at the limit is cursored on its last item", query: "?limit=2", rows: last, wantLimit: 3, wantItems: 2, wantNext: true},
		{name: "an empty Tender lists no items", rows: nil, wantLimit: 51, wantItems: 0},
		{name: "a cursor of 16 zero bytes decodes to the nil id and starts the first page", query: "?cursor=" + zeroCursor, rows: nil,
			wantLimit: 51, wantAfter: uuid.Nil, wantItems: 0},
		{name: "a cursor continues after its id", query: "?cursor=" + web.EncodeID(last[0].ID), rows: last[1:], wantLimit: 51, wantAfter: last[0].ID, wantItems: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringQuestionsEnv(t)
			e.loadsTender()
			e.storeReturns(tc.rows, nil)

			w := e.get(tc.query)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			require.NotNil(t, e.filter)
			assert.Equal(t, tc.wantLimit, e.filter.Limit)
			assert.Equal(t, tc.wantAfter, e.filter.After)
			var body struct {
				Items      []map[string]any `json:"items"`
				NextCursor *string          `json:"next_cursor"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			require.NotNil(t, body.Items, "an empty list is [] and never null")
			assert.Len(t, body.Items, tc.wantItems)
			if !tc.wantNext {
				assert.Nil(t, body.NextCursor, "the last page has no cursor")
				return
			}
			require.NotNil(t, body.NextCursor)
			assert.Equal(t, web.EncodeID(tc.rows[tc.wantItems-1].ID), *body.NextCursor, "the cursor is the last returned id")
		})
	}
}

func TestParticipationQuestionsList_Question_ListsEveryField(t *testing.T) {
	e := newAuthoringQuestionsEnv(t)
	e.loadsTender()
	q := authoringQuestionRows(1)[0]
	by, answered := uuid.New(), time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	q.AnsweredBy, q.AnsweredAt = &by, &answered
	e.storeReturns([]authoring.Question{q}, nil)

	w := e.get("")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body struct {
		Items      []map[string]any `json:"items"`
		NextCursor *string          `json:"next_cursor"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.Len(t, body.Items, 1)
	assert.Nil(t, body.NextCursor, "one page has no cursor")
	item := body.Items[0]
	assert.Equal(t, q.ID.String(), item["id"])
	assert.Equal(t, q.StageID.String(), item["stage_id"])
	assert.Equal(t, "hse", item["deliverable_key"])
	assert.Equal(t, "HSE plan", item["title"], "the title is read from the plan")
	assert.Equal(t, q.DepartmentID.String(), item["department_id"])
	assert.Equal(t, "yes", item["state"])
	assert.Equal(t, by.String(), item["answered_by_user_id"])
	assert.Equal(t, "2026-03-01T10:00:00Z", item["answered_at"])
	assert.EqualValues(t, 1, item["record_version"])
	for _, key := range []string{"package_id", "deliverable_id", "task_id", "due_at"} {
		assert.Contains(t, item, key)
		assert.Nil(t, item[key])
	}
}

func TestParticipationQuestionsList_Refusal_AnswersProblem(t *testing.T) {
	bad := strings.Repeat("A", 21)
	cases := []struct {
		name       string
		query      string
		setup      func(e *authoringQuestionsEnv)
		wantStatus int
		wantCode   string
		wantFields []string
	}{
		{name: "a limit of 0", query: "?limit=0", wantStatus: http.StatusBadRequest, wantCode: "VALIDATION_FAILED", wantFields: []string{"limit"}},
		{name: "a limit of 101", query: "?limit=101", wantStatus: http.StatusBadRequest, wantCode: "VALIDATION_FAILED", wantFields: []string{"limit"}},
		{name: "a limit of -1", query: "?limit=-1", wantStatus: http.StatusBadRequest, wantCode: "VALIDATION_FAILED", wantFields: []string{"limit"}},
		{name: "a limit that is no number", query: "?limit=abc", wantStatus: http.StatusBadRequest, wantCode: "VALIDATION_FAILED", wantFields: []string{"limit"}},
		{name: "a bad limit and a malformed cursor answer the cursor", query: "?limit=0&cursor=" + bad, wantStatus: http.StatusBadRequest,
			wantCode: "INVALID_CURSOR"},
		{name: "several bad query values are all listed", query: "?limit=0&stage_id=x&state=maybe", wantStatus: http.StatusBadRequest,
			wantCode: "VALIDATION_FAILED", wantFields: []string{"limit", "stage_id", "state"}},
		{name: "a Tender the caller cannot view", setup: func(e *authoringQuestionsEnv) {
			e.loads.EXPECT().Load(gomock.Any(), gomock.Any(), e.tender, access.LevelView, false).Return(lifecycle.Tender{}, errcode.New(errcode.TenderNotFound, ""))
		}, wantStatus: http.StatusNotFound, wantCode: "TENDER_NOT_FOUND"},
		{name: "a failed questions query", setup: func(e *authoringQuestionsEnv) {
			e.loadsTender()
			e.storeReturns(nil, errors.New("connection lost"))
		}, wantStatus: http.StatusInternalServerError, wantCode: "INTERNAL_ERROR"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringQuestionsEnv(t)
			if tc.setup != nil {
				tc.setup(e)
			}

			w := e.get(tc.query)
			require.Equal(t, tc.wantStatus, w.Code, w.Body.String())
			var problem struct {
				ErrorCode string `json:"errorCode"`
				Errors    []struct {
					Field   string `json:"field"`
					Message string `json:"message"`
				} `json:"validationErrors"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem), w.Body.String())
			assert.Equal(t, tc.wantCode, problem.ErrorCode)
			var fields []string
			for _, f := range problem.Errors {
				fields = append(fields, f.Field)
			}
			assert.Equal(t, tc.wantFields, fields, "a refusal without field errors lists none")
			if tc.name == "a limit of 0" {
				assert.Equal(t, "is not between 1 and 100", problem.Errors[0].Message)
			}
		})
	}
}

// authoringPutPreference serves PUT /drafting-preferences/{capability} through the real router over a strict store fake.
func authoringPutPreference(t *testing.T, capability, body string, store func(s *authoringmocks.MockStore)) *httptest.ResponseRecorder {
	t.Helper()
	ctrl := gomock.NewController(t)
	s := authoringmocks.NewMockStore(ctrl)
	if store != nil {
		store(s)
	}
	svc := svcauth.New(svcauth.Deps{Store: s, Tenders: lifecyclemocks.NewMockTenderAccess(ctrl), Engine: lifecyclemocks.NewMockWorkflowEngine(ctrl)})
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Authoring: svc}),
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPut, "/api/v1/drafting-preferences/"+capability, strings.NewReader(body))
	req.Header.Set("x-tenant-id", uuid.NewString())
	req.Header.Set("x-user-id", uuid.NewString())
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

// authoringGetPreferences serves GET /drafting-preferences through the real router over a strict store fake.
func authoringGetPreferences(t *testing.T, query string, store func(s *authoringmocks.MockStore)) *httptest.ResponseRecorder {
	t.Helper()
	ctrl := gomock.NewController(t)
	s := authoringmocks.NewMockStore(ctrl)
	if store != nil {
		store(s)
	}
	svc := svcauth.New(svcauth.Deps{Store: s, Tenders: lifecyclemocks.NewMockTenderAccess(ctrl), Engine: lifecyclemocks.NewMockWorkflowEngine(ctrl)})
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Authoring: svc}),
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/drafting-preferences"+query, nil)
	req.Header.Set("x-tenant-id", uuid.NewString())
	req.Header.Set("x-user-id", uuid.NewString())
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func TestPreferencesList_Page_ReturnsItemsAndNullCursor(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		query          string
		stored         int
		wantStoreLimit int
		wantCapability *string
		wantItems      int
	}{
		{name: "a caller with no preferences", query: "", stored: 0, wantStoreLimit: 51, wantItems: 0},
		{name: "exactly as many preferences as the limit", query: "?limit=2", stored: 2, wantStoreLimit: 3, wantItems: 2},
		{name: "a capability that is given but empty", query: "?capability=", stored: 0, wantStoreLimit: 51, wantCapability: new(string), wantItems: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var rows []authoring.Preference
			for i := 0; i < tc.stored; i++ {
				rows = append(rows, authoring.Preference{
					ID: uuid.New(), Capability: "cap_" + strconv.Itoa(i), Automation: true, RecordVersion: 1,
					UpdatedAt: time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC),
				})
			}

			w := authoringGetPreferences(t, tc.query, func(s *authoringmocks.MockStore) {
				s.EXPECT().Preferences(gomock.Any(), gomock.Any(), gomock.Any(), tc.wantCapability, uuid.Nil, tc.wantStoreLimit).Return(rows, nil)
			})

			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var raw map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &raw))
			assert.Equal(t, "null", string(raw["next_cursor"]))
			require.Contains(t, raw, "items")
			assert.NotEqual(t, "null", string(raw["items"]), "an empty page is an empty array")
			var items []map[string]any
			require.NoError(t, json.Unmarshal(raw["items"], &items))
			assert.Len(t, items, tc.wantItems)
		})
	}
}

func TestPreferencesList_BadCursorAndBadLimit_AnswersInvalidCursorWithNoFieldErrors(t *testing.T) {
	t.Parallel()
	w := authoringGetPreferences(t, "?cursor=bad&limit=0", nil)

	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	var problem map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem))
	assert.Equal(t, "INVALID_CURSOR", problem["errorCode"])
	assert.NotContains(t, problem, "validationErrors", "the cursor is reported alone, not with the limit")
}

func TestSetPreference_Refusal_AnswersValidationProblem(t *testing.T) {
	cases := []struct {
		name       string
		capability string
		body       string
		wantField  string
	}{
		{name: "an automation that is null", capability: "offer_db", body: `{"automation":null}`, wantField: "automation"},
		{name: "an empty body", capability: "offer_db", body: ``, wantField: ""},
		{name: "a capability holding a NUL", capability: "offer%00db", body: `{"automation":true}`, wantField: "capability"},
		{name: "a capability holding a bell", capability: "offer%07db", body: `{"automation":true}`, wantField: "capability"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := authoringPutPreference(t, tc.capability, tc.body, nil)

			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			var problem struct {
				ErrorCode string `json:"errorCode"`
				Errors    []struct {
					Field string `json:"field"`
				} `json:"validationErrors"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem), w.Body.String())
			assert.Equal(t, "VALIDATION_FAILED", problem.ErrorCode)
			require.NotEmpty(t, problem.Errors, w.Body.String())
			assert.Equal(t, tc.wantField, problem.Errors[0].Field)
		})
	}
}

func TestSetPreference_CapabilityOf128Characters_Answers200(t *testing.T) {
	capability := strings.Repeat("c", 128)
	w := authoringPutPreference(t, capability, `{"automation":true}`, func(s *authoringmocks.MockStore) {
		s.EXPECT().UpsertPreference(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, p authoring.Preference) (authoring.Preference, error) {
				p.RecordVersion, p.UpdatedAt = 1, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
				return p, nil
			})
	})

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, capability, body["capability"])
	assert.Equal(t, true, body["automation"])
}

// authoringDeletePreference serves DELETE /drafting-preferences/{capability} as the given caller through the real router
// over a strict store fake.
func authoringDeletePreference(t *testing.T, path string, tenant, user uuid.UUID, store func(s *authoringmocks.MockStore)) *httptest.ResponseRecorder {
	t.Helper()
	ctrl := gomock.NewController(t)
	s := authoringmocks.NewMockStore(ctrl)
	if store != nil {
		store(s)
	}
	svc := svcauth.New(svcauth.Deps{Store: s, Tenders: lifecyclemocks.NewMockTenderAccess(ctrl), Engine: lifecyclemocks.NewMockWorkflowEngine(ctrl)})
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Authoring: svc}),
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodDelete, path, nil)
	req.Header.Set("x-tenant-id", tenant.String())
	req.Header.Set("x-user-id", user.String())
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func TestRemovePreference_CapabilityOf128Characters_AnswersByWhetherSaved(t *testing.T) {
	t.Parallel()
	capability := strings.Repeat("c", 128)
	cases := []struct {
		name       string
		saved      bool
		wantStatus int
		wantCode   string
	}{
		{name: "a saved preference", saved: true, wantStatus: http.StatusNoContent},
		{name: "a preference never saved", saved: false, wantStatus: http.StatusNotFound, wantCode: "PREFERENCE_NOT_FOUND"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tenant, user := uuid.New(), uuid.New()
			w := authoringDeletePreference(t, "/api/v1/drafting-preferences/"+capability, tenant, user, func(s *authoringmocks.MockStore) {
				s.EXPECT().DeletePreference(gomock.Any(), tenant, user, capability).Return(tc.saved, nil)
			})

			require.Equal(t, tc.wantStatus, w.Code, w.Body.String())
			if tc.wantCode == "" {
				assert.Empty(t, w.Body.String())
				return
			}
			var problem struct {
				ErrorCode string `json:"errorCode"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem), w.Body.String())
			assert.Equal(t, tc.wantCode, problem.ErrorCode)
		})
	}
}

func TestRemovePreference_EmptyCapabilitySegment_IsNotRouted(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		path string
	}{
		{name: "a trailing slash and no capability", path: "/api/v1/drafting-preferences/"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := authoringDeletePreference(t, tc.path, uuid.New(), uuid.New(), nil)

			require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
		})
	}
}

func TestRemovePreference_CapabilitySavedOnlyInAnotherTenant_AnswersNotFound(t *testing.T) {
	t.Parallel()
	tenant, user, otherTenant := uuid.New(), uuid.New(), uuid.New()
	w := authoringDeletePreference(t, "/api/v1/drafting-preferences/offer_db", tenant, user, func(s *authoringmocks.MockStore) {
		s.EXPECT().DeletePreference(gomock.Any(), gomock.Any(), gomock.Any(), "offer_db").DoAndReturn(
			func(_ context.Context, tenantID, _ uuid.UUID, _ string) (bool, error) {
				return tenantID == otherTenant, nil
			})
	})

	require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
	var problem struct {
		ErrorCode string `json:"errorCode"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem), w.Body.String())
	assert.Equal(t, "PREFERENCE_NOT_FOUND", problem.ErrorCode)
}

// authoringAddendaEnv serves the addendum queue through the real router over a strict store fake; a call a case does
// not expect fails the test.
type authoringAddendaEnv struct {
	router *gin.Engine
	store  *authoringmocks.MockStore
	tenant uuid.UUID
}

func newAuthoringAddendaEnv(t *testing.T) *authoringAddendaEnv {
	t.Helper()
	ctrl := gomock.NewController(t)
	e := &authoringAddendaEnv{store: authoringmocks.NewMockStore(ctrl), tenant: uuid.New()}
	svc := svcauth.New(svcauth.Deps{Store: e.store, Tenders: lifecyclemocks.NewMockTenderAccess(ctrl), Engine: lifecyclemocks.NewMockWorkflowEngine(ctrl)})
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Authoring: svc}),
	})
	require.NoError(t, err)
	e.router = router
	return e
}

func (e *authoringAddendaEnv) get(query, roles string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/addendum-reviews"+query, nil)
	req.Header.Set("x-tenant-id", e.tenant.String())
	req.Header.Set("x-user-id", uuid.NewString())
	if roles != "" {
		req.Header.Set("x-tenant-roles", roles)
	}
	w := httptest.NewRecorder()
	e.router.ServeHTTP(w, req)
	return w
}

func authoringAddendumRows(n int) []authoring.AddendumItem {
	name := "addendum.pdf"
	base := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	rows := make([]authoring.AddendumItem, n)
	for i := range rows {
		rows[i] = authoring.AddendumItem{
			VersionID: uuid.New(), TenderID: uuid.New(), TenderTitle: "Bridge works", DocumentID: uuid.New(), VersionNo: 2, Name: &name,
			DocumentRole: "drawings", ReceivedAt: base.Add(time.Duration(i) * time.Minute), Reasons: []string{"deadline_moved"},
		}
	}
	return rows
}

type authoringAddendaBody struct {
	Items      []map[string]any `json:"items"`
	NextCursor *string          `json:"next_cursor"`
}

func TestAddendumReviews_Page_ReturnsItemsAndCursor(t *testing.T) {
	three := authoringAddendumRows(3)
	cases := []struct {
		name      string
		query     string
		rows      []authoring.AddendumItem
		wantLimit int
		wantItems int
		wantNext  bool
	}{
		{name: "no query lists the queue on one page", rows: three, wantLimit: 51, wantItems: 3},
		{name: "a limit of 1 is accepted", query: "?limit=1", rows: three[:1], wantLimit: 2, wantItems: 1},
		{name: "a limit of 100 is accepted", query: "?limit=100", rows: three[:1], wantLimit: 101, wantItems: 1},
		{name: "an exact fit has no next page", query: "?limit=3", rows: three, wantLimit: 4, wantItems: 3},
		{name: "one flagged version more than the limit gives a cursor", query: "?limit=2", rows: three, wantLimit: 3, wantItems: 2, wantNext: true},
		{name: "an empty queue lists no items", wantLimit: 51},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringAddendaEnv(t)
			e.store.EXPECT().AddendumQueue(gomock.Any(), e.tenant, (*uuid.UUID)(nil), time.Time{}, uuid.Nil, tc.wantLimit).Return(tc.rows, nil)

			w := e.get(tc.query, "tender_admin")
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var body authoringAddendaBody
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			require.NotNil(t, body.Items, "an empty queue is [] and never null")
			assert.Len(t, body.Items, tc.wantItems)
			if !tc.wantNext {
				assert.Nil(t, body.NextCursor, "the last page has no cursor")
				return
			}
			require.NotNil(t, body.NextCursor)
			assert.Equal(t, web.EncodeCursor(tc.rows[tc.wantItems-1].ReceivedAt, tc.rows[tc.wantItems-1].VersionID), *body.NextCursor)
		})
	}
}

func TestAddendumReviews_Item_ListsEveryField(t *testing.T) {
	e := newAuthoringAddendaEnv(t)
	row := authoringAddendumRows(1)[0]
	e.store.EXPECT().AddendumQueue(gomock.Any(), e.tenant, (*uuid.UUID)(nil), time.Time{}, uuid.Nil, 51).Return([]authoring.AddendumItem{row}, nil)

	w := e.get("", "tender_admin")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body authoringAddendaBody
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.Len(t, body.Items, 1)
	item := body.Items[0]
	assert.Equal(t, row.TenderID.String(), item["tender_id"])
	assert.Equal(t, "Bridge works", item["tender_title"])
	assert.Equal(t, row.DocumentID.String(), item["document_id"])
	assert.Equal(t, row.VersionID.String(), item["version_id"])
	assert.EqualValues(t, 2, item["version_no"])
	assert.Equal(t, "addendum.pdf", item["name"])
	assert.Equal(t, "drawings", item["document_role"])
	assert.Equal(t, "2026-03-01T10:00:00Z", item["received_at"])
	assert.Equal(t, []any{"deadline_moved"}, item["reasons"])
	assert.NotContains(t, item, "restricted", "the grant flag is not part of the item")
}

func TestAddendumReviews_Cursor_ResumesAfterItsPosition(t *testing.T) {
	e := newAuthoringAddendaEnv(t)
	at, id := time.Date(2026, 3, 1, 10, 5, 0, 0, time.UTC), uuid.New()
	e.store.EXPECT().AddendumQueue(gomock.Any(), e.tenant, (*uuid.UUID)(nil), at, id, 51).Return(nil, nil)

	w := e.get("?cursor="+web.EncodeCursor(at, id), "tender_admin")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
}

func TestAddendumReviews_TenderFilter_ReachesTheStore(t *testing.T) {
	e := newAuthoringAddendaEnv(t)
	tender := uuid.New()
	e.store.EXPECT().AddendumQueue(gomock.Any(), e.tenant, &tender, time.Time{}, uuid.Nil, 51).Return(nil, nil)

	w := e.get("?tender_id="+tender.String(), "tender_admin")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body authoringAddendaBody
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.NotNil(t, body.Items)
	assert.Empty(t, body.Items, "a Tender with no flagged version lists none")
}

func TestAddendumReviews_Refusal_AnswersProblem(t *testing.T) {
	cases := []struct {
		name       string
		query      string
		roles      string
		setup      func(e *authoringAddendaEnv)
		wantStatus int
		wantCode   string
		wantField  string
	}{
		{name: "a caller without the Tender Admin role", roles: "tender_member", wantStatus: http.StatusForbidden, wantCode: "ROLE_INSUFFICIENT"},
		{name: "a caller with no role", wantStatus: http.StatusForbidden, wantCode: "ROLE_INSUFFICIENT"},
		{name: "a bad limit answers 400 before the role is checked", query: "?limit=0", roles: "tender_member",
			wantStatus: http.StatusBadRequest, wantCode: "VALIDATION_FAILED", wantField: "limit"},
		{name: "a failed store query is an internal error with no list", roles: "tender_admin", setup: func(e *authoringAddendaEnv) {
			e.store.EXPECT().AddendumQueue(gomock.Any(), e.tenant, (*uuid.UUID)(nil), time.Time{}, uuid.Nil, 51).Return(nil, errors.New("connection lost"))
		}, wantStatus: http.StatusInternalServerError, wantCode: "INTERNAL_ERROR"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringAddendaEnv(t)
			if tc.setup != nil {
				tc.setup(e)
			}

			w := e.get(tc.query, tc.roles)
			require.Equal(t, tc.wantStatus, w.Code, w.Body.String())
			var problem map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem), w.Body.String())
			assert.Equal(t, tc.wantCode, problem["errorCode"])
			assert.NotContains(t, problem, "items", "a refusal carries no partial list")
			assert.NotContains(t, w.Body.String(), "connection lost", "an internal error leaks no detail")
			if tc.wantField != "" {
				fields, _ := problem["validationErrors"].([]any)
				require.NotEmpty(t, fields, w.Body.String())
				assert.Equal(t, tc.wantField, fields[0].(map[string]any)["field"])
			}
		})
	}
}
