package sealing

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	sealingmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/sealing"
	portseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/sealing"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
)

func call(fn gin.HandlerFunc, method, query, body string, key bool, params ...gin.Param) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(method, "/x"+query, strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	if key {
		c.Request.Header.Set("Idempotency-Key", "k")
	}
	c.Params = params
	fn(c)
	return w
}

func code(w *httptest.ResponseRecorder) string {
	var p map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &p)
	s, _ := p["errorCode"].(string)
	return s
}

func TestDecisionRouteRefusals(t *testing.T) {
	h := &decisionHandlers{}
	tender := gin.Param{Key: "tender_id", Value: uuid.NewString()}
	decision := gin.Param{Key: "decision_id", Value: uuid.NewString()}
	long := strings.Repeat("a", 10001)
	tests := []struct {
		name string
		w    *httptest.ResponseRecorder
		code string
	}{
		{"take without a key", call(h.take, http.MethodPost, "", `{"kind":"bid","outcome":"bid","rationale":"r"}`, false, tender), "IDEMPOTENCY_KEY_REQUIRED"},
		{"take with an unknown kind", call(h.take, http.MethodPost, "", `{"kind":"maybe","outcome":"bid","rationale":"r"}`, true, tender), "VALIDATION_FAILED"},
		{"take without an outcome", call(h.take, http.MethodPost, "", `{"kind":"bid","rationale":"r"}`, true, tender), "VALIDATION_FAILED"},
		{"take without a rationale", call(h.take, http.MethodPost, "", `{"kind":"bid","outcome":"bid"}`, true, tender), "VALIDATION_FAILED"},
		{"take with a blank rationale", call(h.take, http.MethodPost, "", `{"kind":"bid","outcome":"bid","rationale":" \t "}`, true, tender), "VALIDATION_FAILED"},
		{"take with a rationale over 10000", call(h.take, http.MethodPost, "", `{"kind":"bid","outcome":"bid","rationale":"`+long+`"}`, true, tender), "VALIDATION_FAILED"},
		{"take on a malformed Tender", call(h.take, http.MethodPost, "", `{}`, true, gin.Param{Key: "tender_id", Value: "x"}), "TENDER_NOT_FOUND"},
		{"cancel without a version", call(h.cancel, http.MethodPost, "", `{}`, true, tender, decision), "VALIDATION_FAILED"},
		{"get a malformed decision", call(h.get, http.MethodGet, "", "", false, tender, gin.Param{Key: "decision_id", Value: "x"}), "DECISION_NOT_FOUND"},
		{"list with an unknown kind", call(h.list, http.MethodGet, "?kind=maybe", "", false, tender), "VALIDATION_FAILED"},
		{"list with an unknown state", call(h.list, http.MethodGet, "?state=open", "", false, tender), "VALIDATION_FAILED"},
		{"approve without a key", call(h.approve, http.MethodPost, "", `{"record_version":1}`, false, tender, decision), "IDEMPOTENCY_KEY_REQUIRED"},
		{"approve without a version", call(h.approve, http.MethodPost, "", `{}`, true, tender, decision), "VALIDATION_FAILED"},
		{"approve a malformed slot", call(h.approve, http.MethodPost, "", `{"slot_id":"x","record_version":1}`, true, tender, decision), "VALIDATION_FAILED"},
		{"waiting with a bad cursor", call(h.waiting, http.MethodGet, "?cursor=@@", "", false), "INVALID_CURSOR"},
		{"waiting with a bad limit", call(h.waiting, http.MethodGet, "?limit=0", "", false), "VALIDATION_FAILED"},
		{"list with a bad cursor", call(h.list, http.MethodGet, "?cursor=@@", "", false, tender), "INVALID_CURSOR"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.code, code(tt.w), tt.w.Body.String())
		})
	}
}

func TestDecisionRequestsRefusedBeforeTheService(t *testing.T) {
	tender := "/api/v1/tenders/" + uuid.NewString() + "/decisions"
	decision := tender + "/" + uuid.NewString()
	text := []string{"Content-Type", "text/plain"}
	key := []string{"Idempotency-Key", "k1"}
	refs := strings.TrimSuffix(strings.Repeat(`{"kind":"document_version","id":"`+uuid.NewString()+`"},`, 51), ",")
	base := func(extra string) string { return `{"kind":"bid","outcome":"bid","rationale":"r"` + extra + `}` }
	oversize := `{"kind":"bid","outcome":"bid","rationale":"` + strings.Repeat("a", 1<<20) + `"}`
	serveRefusals(t, []refusal{
		{name: "a decision with broken JSON", method: http.MethodPost, path: tender, body: `{"kind":`, status: 400, code: "VALIDATION_FAILED", headers: key},
		{name: "a decision with a kind that is a number", method: http.MethodPost, path: tender, status: 400, code: "VALIDATION_FAILED", field: "kind",
			body: `{"kind":1,"outcome":"bid","rationale":"r"}`, headers: key},
		{name: "a decision followed by a second JSON value", method: http.MethodPost, path: tender, body: base("") + base(""), status: 400,
			code: "VALIDATION_FAILED", headers: key},
		{name: "a decision with a stage_id that is not a UUID", method: http.MethodPost, path: tender, body: base(`,"stage_id":"abc"`), status: 400,
			code: "VALIDATION_FAILED", headers: key},
		{name: "a decision with a deliverable_id that is not a UUID", method: http.MethodPost, path: tender, body: base(`,"deliverable_id":"abc"`), status: 400,
			code: "VALIDATION_FAILED", headers: key},
		{name: "a decision with a control character in the rationale", method: http.MethodPost, path: tender, status: 400, code: "VALIDATION_FAILED",
			field: "rationale", body: `{"kind":"bid","outcome":"bid","rationale":"a\u0001b"}`, headers: key},
		{name: "a decision with an empty step key", method: http.MethodPost, path: tender, body: base(`,"step_key":""`), status: 400,
			code: "VALIDATION_FAILED", field: "step_key", headers: key},
		{name: "a decision with a step key over 255 characters", method: http.MethodPost, path: tender,
			body: base(`,"step_key":"` + strings.Repeat("a", 256) + `"`), status: 400, code: "VALIDATION_FAILED", field: "step_key", headers: key},
		{name: "a decision with a body over the limit", method: http.MethodPost, path: tender, body: oversize, status: 413, code: "PAYLOAD_TOO_LARGE",
			headers: key},
		{name: "a list for a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/decisions", status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a decision with a body that is not JSON", method: http.MethodPost, path: tender, body: `x`, status: 415, code: "UNSUPPORTED_MEDIA_TYPE", headers: text},
		{name: "a decision citing more than 50 inputs", method: http.MethodPost, path: tender, status: 400, code: "VALIDATION_FAILED", field: "input_refs",
			body: `{"kind":"bid","outcome":"bid","rationale":"r","input_refs":[` + refs + `]}`, headers: key},
		{name: "a cancellation of a malformed Tender", method: http.MethodPost, path: "/api/v1/tenders/x/decisions/" + uuid.NewString() + "/cancel",
			body: `{}`, status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a cancellation of a malformed decision", method: http.MethodPost, path: tender + "/x/cancel", body: `{}`, status: 404, code: "DECISION_NOT_FOUND"},
		{name: "a cancellation with a body that is not JSON", method: http.MethodPost, path: decision + "/cancel", body: `x`, status: 415,
			code: "UNSUPPORTED_MEDIA_TYPE", headers: text},
		{name: "a cancellation without a key", method: http.MethodPost, path: decision + "/cancel", body: `{"record_version":1}`, status: 400,
			code: "IDEMPOTENCY_KEY_REQUIRED"},
		{name: "a cancellation with an unknown field", method: http.MethodPost, path: decision + "/cancel", body: `{"extra":1}`, status: 400,
			code: "VALIDATION_FAILED", field: "extra", headers: key},
		{name: "an approval of a malformed decision", method: http.MethodPost, path: tender + "/x/approvals", body: `{}`, status: 404, code: "DECISION_NOT_FOUND"},
		{name: "an approval with a body that is not JSON", method: http.MethodPost, path: decision + "/approvals", body: `x`, status: 415,
			code: "UNSUPPORTED_MEDIA_TYPE", headers: text},
		{name: "an approval with a record version that is a string", method: http.MethodPost, path: decision + "/approvals",
			body: `{"record_version":"1"}`, status: 400, code: "VALIDATION_FAILED", field: "record_version", headers: key},
		{name: "an approval with a record version that is a fraction", method: http.MethodPost, path: decision + "/approvals",
			body: `{"record_version":1.5}`, status: 400, code: "VALIDATION_FAILED", field: "record_version", headers: key},
		{name: "an approval with a record version over int64", method: http.MethodPost, path: decision + "/approvals",
			body: `{"record_version":9223372036854775808}`, status: 400, code: "VALIDATION_FAILED", field: "record_version", headers: key},
		{name: "an approval with an empty body", method: http.MethodPost, path: decision + "/approvals", body: ``, status: 400,
			code: "VALIDATION_FAILED", headers: key},
		{name: "an approval with broken JSON", method: http.MethodPost, path: decision + "/approvals", body: `{"record_version":`, status: 400,
			code: "VALIDATION_FAILED", headers: key},
		{name: "an approval followed by a second JSON value", method: http.MethodPost, path: decision + "/approvals",
			body: `{"record_version":1}{"record_version":1}`, status: 400, code: "VALIDATION_FAILED", headers: key},
		{name: "an approval with a body over the limit", method: http.MethodPost, path: decision + "/approvals",
			body: `{"record_version":1,"x":"` + strings.Repeat("a", 1<<20) + `"}`, status: 413, code: "PAYLOAD_TOO_LARGE", headers: key},
	})
}

func TestDecisionTake_InvalidFields_ListsEveryOne(t *testing.T) {
	h := &decisionHandlers{}
	tender := gin.Param{Key: "tender_id", Value: uuid.NewString()}
	cases := []struct {
		name   string
		body   string
		fields []string
	}{
		{"outcome and rationale missing and an unknown kind", `{"kind":"x"}`, []string{"outcome", "rationale", "kind"}},
		{"an empty step key beside a missing kind", `{"outcome":"bid","rationale":"r","step_key":""}`,
			[]string{"step_key", "kind"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := call(h.take, http.MethodPost, "", tc.body, true, tender)
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			var problem struct {
				ErrorCode        string `json:"errorCode"`
				ValidationErrors []struct {
					Field string `json:"field"`
				} `json:"validationErrors"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem))
			assert.Equal(t, "VALIDATION_FAILED", problem.ErrorCode)
			got := make([]string, len(problem.ValidationErrors))
			for i, e := range problem.ValidationErrors {
				got[i] = e.Field
			}
			assert.Equal(t, tc.fields, got, "all failures are collected before the service is called")
		})
	}
}

func TestDecisionWaiting_BadCursorAndZeroLimit_AnswersInvalidCursorWithoutFieldList(t *testing.T) {
	h := &decisionHandlers{}
	cases := []struct {
		name  string
		query string
	}{
		{"a bad cursor beside a zero limit", "?cursor=@@&limit=0"},
		{"a zero limit named before the bad cursor", "?limit=0&cursor=@@"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := call(h.waiting, http.MethodGet, tc.query, "", false)
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			var problem map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem))
			assert.Equal(t, "INVALID_CURSOR", problem["errorCode"])
			assert.NotContains(t, problem, "validationErrors", "the cursor refusal wins and carries no field list")
		})
	}
}

func TestDecisionWaiting_BadLimit_NamesTheRangeOfTheRouteOnce(t *testing.T) {
	h := &decisionHandlers{}
	for _, limit := range []string{"0", "abc", "51", "101"} {
		t.Run(limit, func(t *testing.T) {
			w := call(h.waiting, http.MethodGet, "?limit="+limit, "", false)

			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			var problem struct {
				ValidationErrors []struct{ Field, Message string } `json:"validationErrors"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem))
			require.Len(t, problem.ValidationErrors, 1)
			assert.Equal(t, "limit", problem.ValidationErrors[0].Field)
			assert.Equal(t, "is not between 1 and 50", problem.ValidationErrors[0].Message)
		})
	}
}

func TestDecisionSlotWithoutWarningsListsNone(t *testing.T) {
	d := svcseal.Decision{Decision: sealing.Decision{ID: uuid.New(), TenantID: uuid.New(), Slots: []sealing.Slot{{ID: uuid.New()}}}}
	out := decisionJSON(d)
	assert.Equal(t, []string{}, out["slots"].([]gin.H)[0]["warnings"], "a slot with no warning answers an empty list, not null")
}

func fieldsOf(t *testing.T, w *httptest.ResponseRecorder) (string, []string) {
	t.Helper()
	var problem struct {
		ErrorCode        string `json:"errorCode"`
		ValidationErrors []struct {
			Field string `json:"field"`
		} `json:"validationErrors"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem))
	got := make([]string, len(problem.ValidationErrors))
	for i, e := range problem.ValidationErrors {
		got[i] = e.Field
	}
	return problem.ErrorCode, got
}

func TestDecisionList_InvalidKindStateAndLimit_ListsEveryField(t *testing.T) {
	h := &decisionHandlers{}
	tender := gin.Param{Key: "tender_id", Value: uuid.NewString()}
	cases := []struct {
		name   string
		query  string
		fields []string
	}{
		{"an unknown kind and state beside a zero limit", "?kind=bogus&state=open&limit=0", []string{"limit", "kind", "state"}},
		{"the same three named in another order", "?state=open&limit=0&kind=bogus", []string{"limit", "kind", "state"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := call(h.list, http.MethodGet, tc.query, "", false, tender)
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			errCode, fields := fieldsOf(t, w)
			assert.Equal(t, "VALIDATION_FAILED", errCode)
			assert.Equal(t, tc.fields, fields, "all failures are collected before the service is called")
		})
	}
}

func TestDecisionList_BadCursorBesideInvalidFilters_AnswersInvalidCursorWithoutFieldList(t *testing.T) {
	h := &decisionHandlers{}
	tender := gin.Param{Key: "tender_id", Value: uuid.NewString()}
	cases := []struct {
		name  string
		query string
	}{
		{"a bad cursor beside a zero limit and an unknown kind", "?cursor=@@&limit=0&kind=bogus"},
		{"a bad cursor named after the invalid filters", "?limit=0&kind=bogus&state=open&cursor=@@"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := call(h.list, http.MethodGet, tc.query, "", false, tender)
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			var problem map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem))
			assert.Equal(t, "INVALID_CURSOR", problem["errorCode"])
			assert.NotContains(t, problem, "validationErrors", "the cursor refusal wins and carries no field list")
		})
	}
}

func TestDecisionList_UnknownOrRepeatedParameter_IgnoredAndFirstKindUsed(t *testing.T) {
	tender := uuid.New()
	cases := []struct {
		name  string
		query string
	}{
		{"an unknown parameter beside a kind", "?kind=bid&colour=red"},
		{"a repeated kind with an invalid second value", "?kind=bid&kind=bogus"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
			store := sealingmocks.NewMockDecisionStore(ctrl)
			tenders.EXPECT().Load(gomock.Any(), gomock.Any(), tender, access.LevelView, false).Return(lifecycle.Tender{}, nil)
			var got portseal.DecisionFilter
			store.EXPECT().Decisions(gomock.Any(), gomock.Any(), tender, gomock.Any()).
				DoAndReturn(func(_ context.Context, _, _ uuid.UUID, f portseal.DecisionFilter) ([]sealing.Decision, error) {
					got = f
					return nil, nil
				})
			h := &decisionHandlers{svc: svcseal.NewDecisions(svcseal.DecisionDeps{Tenders: tenders, Store: store})}

			w := call(h.list, http.MethodGet, tc.query, "", false, gin.Param{Key: "tender_id", Value: tender.String()})

			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			require.NotNil(t, got.Kind)
			assert.Equal(t, sealing.KindBid, *got.Kind, "the first kind value is the one used")
			assert.Nil(t, got.State)
			assert.Equal(t, 51, got.Limit, "the default page of 50 plus the look-ahead row")
		})
	}
}
