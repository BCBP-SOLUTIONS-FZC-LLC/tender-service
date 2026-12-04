package documents

import (
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func TestKeyRequestValidation(t *testing.T) {
	h := &keyHandlers{}
	tid := uuid.NewString()
	tests := []struct {
		name   string
		method string
		run    gin.HandlerFunc
		body   string
		query  string
	}{
		{"a change without its tokens", http.MethodPatch, h.change, `{"change":"confirm"}`, ""},
		{"an unknown change", http.MethodPatch, h.change, `{"kti_version_no":1,"field_revision":0,"change":"erase"}`, ""},
		{"choosing an extract without its id", http.MethodPatch, h.change, `{"kti_version_no":1,"field_revision":0,"change":"choose_extract"}`, ""},
		{"an empty note", http.MethodPatch, h.change, `{"kti_version_no":1,"field_revision":0,"change":"confirm","note":""}`, ""},
		{"an unknown mark", http.MethodPut, h.mark, `{"kti_version_no":1,"field_revision":0,"status":"lost"}`, ""},
		{"a version number that is no number", http.MethodGet, h.get, "", "?version_no=x"},
		{"a compare that is no boolean", http.MethodGet, h.get, "", "?compare=yes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := requestContext(tt.method, tt.body, "application/json")
			c.Request.URL.RawQuery = tt.query[min(1, len(tt.query)):]
			c.Params = gin.Params{{Key: "tender_id", Value: tid}, {Key: "field_key", Value: "bid_bond"}}
			tt.run(c)
			assert.Equal(t, http.StatusBadRequest, c.Writer.Status())
		})
	}
}
