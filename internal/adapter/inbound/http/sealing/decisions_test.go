package sealing

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"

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
	refs := strings.TrimSuffix(strings.Repeat(`{"kind":"document_version","id":"`+uuid.NewString()+`"},`, 101), ",")
	serveRefusals(t, []refusal{
		{name: "a list for a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/decisions", status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a decision with a body that is not JSON", method: http.MethodPost, path: tender, body: `x`, status: 415, code: "UNSUPPORTED_MEDIA_TYPE", headers: text},
		{name: "a decision citing more than 100 inputs", method: http.MethodPost, path: tender, status: 400, code: "VALIDATION_FAILED", field: "input_refs",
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
	})
}

func TestDecisionSlotWithoutWarningsListsNone(t *testing.T) {
	d := svcseal.Decision{Decision: sealing.Decision{ID: uuid.New(), TenantID: uuid.New(), Slots: []sealing.Slot{{ID: uuid.New()}}}}
	out := decisionJSON(d)
	assert.Equal(t, []string{}, out["slots"].([]gin.H)[0]["warnings"], "a slot with no warning answers an empty list, not null")
}
