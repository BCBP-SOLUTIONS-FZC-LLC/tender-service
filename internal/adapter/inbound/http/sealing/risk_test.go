package sealing

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func TestRiskRouteRefusals(t *testing.T) {
	h := &riskHandlers{}
	tender := gin.Param{Key: "tender_id", Value: uuid.NewString()}
	tests := []struct {
		name string
		w    *httptest.ResponseRecorder
		code string
	}{
		{"get a malformed Tender", call(h.get, http.MethodGet, "", "", false, gin.Param{Key: "tender_id", Value: "x"}), "TENDER_NOT_FOUND"},
		{"get a bad version", call(h.get, http.MethodGet, "?version=x", "", false, tender), "VALIDATION_FAILED"},
		{"get version zero", call(h.get, http.MethodGet, "?version=0", "", false, tender), "VALIDATION_FAILED"},
		{"versions with a bad cursor", call(h.versions, http.MethodGet, "?cursor=@@", "", false, tender), "INVALID_CURSOR"},
		{"versions with a bad limit", call(h.versions, http.MethodGet, "?limit=0", "", false, tender), "VALIDATION_FAILED"},
		{"recompute without a key", call(h.recompute, http.MethodPost, "", `{}`, false, tender), "IDEMPOTENCY_KEY_REQUIRED"},
		{"recompute with a body that names a field", call(h.recompute, http.MethodPost, "", `{"force":true}`, true, tender), "VALIDATION_FAILED"},
		{"recompute on a malformed Tender", call(h.recompute, http.MethodPost, "", `{}`, true, gin.Param{Key: "tender_id", Value: "x"}), "TENDER_NOT_FOUND"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.code, code(tt.w), tt.w.Body.String())
		})
	}
}
