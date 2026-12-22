package lifecycle

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func TestRejectionRouteRefusals(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &rejectionHandlers{}
	tests := []struct {
		name, body string
		key        bool
		code       string
	}{
		{name: "without a key", body: `{"rationale":"r"}`, code: "IDEMPOTENCY_KEY_REQUIRED"},
		{name: "without a rationale", body: `{}`, key: true, code: "VALIDATION_FAILED"},
		{name: "with a rationale over 10000", body: `{"rationale":"` + strings.Repeat("a", 10001) + `"}`, key: true, code: "VALIDATION_FAILED"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tt.body))
			c.Request.Header.Set("Content-Type", "application/json")
			if tt.key {
				c.Request.Header.Set("Idempotency-Key", "k")
			}
			c.Params = gin.Params{{Key: "tender_id", Value: uuid.NewString()}}
			h.rejectEnquiry(c)
			assert.Equal(t, tt.code, errorCode(w), w.Body.String())
		})
	}
}

func TestRejectionNeedsAFreshAuthentication(t *testing.T) {
	w := newTenderAPI(t).do(http.MethodPost, "/api/v1/tenders/"+uuid.NewString()+"/rejection", `{"rationale":"r"}`,
		map[string]string{"Idempotency-Key": "k"})
	assert.Equal(t, "FRESH_AUTHENTICATION_REQUIRED", errorCode(w), "§7.1.6 step 1")
}

// A rejection is a sealed decision, so it is the one lifecycle route whose key is held for the sealing deadline.
func TestOnlyTheRejectionOfTheLifecycleRoutesRunsUnderTheSealingDeadline(t *testing.T) {
	var marked []string
	for _, rt := range Routes(Services{}).User {
		if rt.Sealing {
			marked = append(marked, rt.Method+" "+rt.Path)
		}
	}
	assert.Equal(t, []string{"POST /tenders/:tender_id/rejection"}, marked, "§10.3 rule 5")
}

func TestRejectionPathAndBodyRefusals(t *testing.T) {
	rows := pathRefusals("a rejection", http.MethodPost, "/api/v1/tenders/%s/rejection", true, `{}`)
	rows = append(rows,
		refusal{name: "a rejection without a key", method: http.MethodPost, path: "/api/v1/tenders/" + uuid.NewString() + "/rejection", body: `{}`,
			status: 400, code: "IDEMPOTENCY_KEY_REQUIRED"},
		refusal{name: "a rejection with no sealing module to take it", method: http.MethodPost, path: "/api/v1/tenders/" + uuid.NewString() + "/rejection",
			body: `{"rationale":"Not our trade."}`, status: 500, code: "INTERNAL_ERROR", headers: []string{"Idempotency-Key", "k1"}},
	)
	serveRefusals(t, rows)
}
