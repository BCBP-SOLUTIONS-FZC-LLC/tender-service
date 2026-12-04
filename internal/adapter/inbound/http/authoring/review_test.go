package authoring

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func TestOutcomeRequestValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &reviewHandlers{}
	cases := map[string]string{
		"tier":     `{"tier":4,"outcome":"approve","content_version_id":"` + uuid.NewString() + `","section_record_version":1}`,
		"outcome":  `{"tier":2,"outcome":"maybe","content_version_id":"` + uuid.NewString() + `","section_record_version":1}`,
		"comments": `{"tier":2,"outcome":"return","content_version_id":"` + uuid.NewString() + `","section_record_version":1,"comments":[{}]}`,
		"returns":  `{"tier":2,"outcome":"return","content_version_id":"` + uuid.NewString() + `","section_record_version":1,"additional_returns":[{}]}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
			c.Request.Header.Set("Idempotency-Key", "k")
			c.Request.Header.Set("Content-Type", "application/json")
			c.Params = gin.Params{{Key: "tender_id", Value: uuid.NewString()}, {Key: "section_id", Value: uuid.NewString()}}
			h.outcome(c)
			assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		})
	}
}
