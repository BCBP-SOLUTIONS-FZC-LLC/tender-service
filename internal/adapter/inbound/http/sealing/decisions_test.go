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
