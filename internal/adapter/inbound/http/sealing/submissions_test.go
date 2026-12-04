package sealing

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func TestSubmissionRouteRefusals(t *testing.T) {
	h := &submissionHandlers{}
	tender := gin.Param{Key: "tender_id", Value: uuid.NewString()}
	submission := gin.Param{Key: "submission_id", Value: uuid.NewString()}
	valid := `"kind":"client_letter","channel":"email","sent_at":"2026-12-01T09:30:00Z"`
	tests := []struct {
		name string
		w    *httptest.ResponseRecorder
		code string
	}{
		{"record without a key", call(h.record, http.MethodPost, "", `{`+valid+`}`, false, tender), "IDEMPOTENCY_KEY_REQUIRED"},
		{"record without a kind", call(h.record, http.MethodPost, "", `{"channel":"email","sent_at":"2026-12-01T09:30:00Z"}`, true, tender), "VALIDATION_FAILED"},
		{"record with an unknown kind", call(h.record, http.MethodPost, "", `{"kind":"memo","channel":"email","sent_at":"2026-12-01T09:30:00Z"}`, true, tender), "VALIDATION_FAILED"},
		{"record without a channel", call(h.record, http.MethodPost, "", `{"kind":"client_letter","sent_at":"2026-12-01T09:30:00Z"}`, true, tender), "VALIDATION_FAILED"},
		{"record without a time", call(h.record, http.MethodPost, "", `{"kind":"client_letter","channel":"email"}`, true, tender), "VALIDATION_FAILED"},
		{"record with an unknown field", call(h.record, http.MethodPost, "", `{`+valid+`,"extra":1}`, true, tender), "VALIDATION_FAILED"},
		{"record with an unknown envelope", call(h.record, http.MethodPost, "", `{`+valid+`,"envelope":"legal"}`, true, tender), "VALIDATION_FAILED"},
		{"record with a bad input hash", call(h.record, http.MethodPost, "", `{`+valid+`,"external_inputs":[{"name":"a","hash":"abc"}]}`, true, tender), "VALIDATION_FAILED"},
		{"record on a malformed Tender", call(h.record, http.MethodPost, "", `{}`, true, gin.Param{Key: "tender_id", Value: "x"}), "TENDER_NOT_FOUND"},
		{"record with a media type", func() *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{}`))
			c.Request.Header.Set("Content-Type", "text/plain")
			c.Params = gin.Params{tender}
			h.record(c)
			return w
		}(), "UNSUPPORTED_MEDIA_TYPE"},
		{"correct without a channel", call(h.correct, http.MethodPost, "", `{"sent_at":"2026-12-01T09:30:00Z"}`, true, tender, submission), "VALIDATION_FAILED"},
		{"correct a malformed record", call(h.correct, http.MethodPost, "", `{}`, true, tender, gin.Param{Key: "submission_id", Value: "x"}), "SUBMISSION_NOT_FOUND"},
		{"get a malformed record", call(h.get, http.MethodGet, "", "", false, tender, gin.Param{Key: "submission_id", Value: "x"}), "SUBMISSION_NOT_FOUND"},
		{"list with an unknown kind", call(h.list, http.MethodGet, "?kind=memo", "", false, tender), "VALIDATION_FAILED"},
		{"list with a bad package", call(h.list, http.MethodGet, "?package_id=x", "", false, tender), "VALIDATION_FAILED"},
		{"list with a bad flag", call(h.list, http.MethodGet, "?include_corrected=maybe", "", false, tender), "VALIDATION_FAILED"},
		{"list with a bad cursor", call(h.list, http.MethodGet, "?cursor=@@", "", false, tender), "INVALID_CURSOR"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.code, code(tt.w), tt.w.Body.String())
		})
	}
}
