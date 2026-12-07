package documents

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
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
		{"a version number above the column bound", http.MethodGet, h.get, "", "?version_no=2147483648"},
		{"a version number that wraps to version one", http.MethodGet, h.get, "", "?version_no=4294967297"},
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

func TestKeyVersionBoundNamesTheParameter(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/?version_no=4294967297", nil)
	c.Params = gin.Params{{Key: "tender_id", Value: uuid.NewString()}}
	(&keyHandlers{}).get(c)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), `"version_no"`)
}

func TestAddendumMarkStatesNoKeyInformationVersion(t *testing.T) {
	h := &keyHandlers{}
	mark := func(key string) string {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPut, "/", strings.NewReader(`{"status":"supplied"}`))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Params = gin.Params{{Key: "tender_id", Value: uuid.NewString()}, {Key: "field_key", Value: key}}
		h.mark(c)
		assert.Equal(t, http.StatusBadRequest, w.Code)
		return w.Body.String()
	}
	addendum := mark(documents.AddendumKey(uuid.New()))
	assert.Contains(t, addendum, "field_revision")
	assert.NotContains(t, addendum, "kti_version_no", "an addendum returnable is no field of a version")
	assert.Contains(t, mark("bid_bond"), "kti_version_no", "a field of a version names it")
}

func TestKeyRouteRefusals(t *testing.T) {
	tender := "/api/v1/tenders/" + uuid.NewString()
	field := tender + "/key-information/fields/bid_bond"
	text := []string{"Content-Type", "text/plain"}
	token := `"kti_version_no":1,"field_revision":0`
	serveRefusals(t, []refusal{
		{name: "a read of a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/key-information", status: 404, code: "TENDER_NOT_FOUND"},
		{name: "the versions of a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/key-information/versions", status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a change on a malformed Tender", method: http.MethodPatch, path: "/api/v1/tenders/x/key-information/fields/bid_bond", body: `{}`,
			status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a change with a body that is not JSON", method: http.MethodPatch, path: field, body: `x`, status: 415, code: "UNSUPPORTED_MEDIA_TYPE", headers: text},
		{name: "a change with an unknown field", method: http.MethodPatch, path: field, body: `{"extra":1}`, status: 400, code: "VALIDATION_FAILED", field: "extra"},
		{name: "a change choosing an extract names the extract", method: http.MethodPatch, path: field,
			body: `{` + token + `,"change":"choose_extract"}`, status: 400, code: "VALIDATION_FAILED", field: "extract_id"},
		{name: "the returnables of a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/returnables", status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a mark on a malformed Tender", method: http.MethodPut, path: "/api/v1/tenders/x/returnables/bid_bond/mark", body: `{}`,
			status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a mark with a body that is not JSON", method: http.MethodPut, path: tender + "/returnables/bid_bond/mark", body: `x`,
			status: 415, code: "UNSUPPORTED_MEDIA_TYPE", headers: text},
		{name: "a mark with an unknown field", method: http.MethodPut, path: tender + "/returnables/bid_bond/mark", body: `{"extra":1}`,
			status: 400, code: "VALIDATION_FAILED", field: "extra"},
		{name: "an extraction request on a malformed Tender", method: http.MethodPost, path: "/api/v1/tenders/x/extractions", body: `{}`,
			status: 404, code: "TENDER_NOT_FOUND"},
		{name: "an extraction request with a body that is not JSON", method: http.MethodPost, path: tender + "/extractions", body: `x`,
			status: 415, code: "UNSUPPORTED_MEDIA_TYPE", headers: text},
		{name: "an extraction request without a key", method: http.MethodPost, path: tender + "/extractions", body: `{}`,
			status: 400, code: "IDEMPOTENCY_KEY_REQUIRED"},
	})
}

func TestKeyChangeValidation_PointsAtEveryFailingField(t *testing.T) {
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{}),
	})
	require.NoError(t, err)
	path := "/api/v1/tenders/" + uuid.NewString() + "/key-information/fields/bid_bond"
	token := `"kti_version_no":1,"field_revision":0`
	cases := []struct {
		name     string
		body     string
		pointers []string
	}{
		{name: "an extract id of 65 characters", body: `{` + token + `,"change":"choose_extract","extract_id":"` + strings.Repeat("e", 65) + `"}`,
			pointers: []string{"extract_id"}},
		{name: "a note of 2001 characters", body: `{` + token + `,"change":"confirm","note":"` + strings.Repeat("n", 2001) + `"}`,
			pointers: []string{"note"}},
		{name: "an empty object lists the tokens and the change", body: `{}`, pointers: []string{"kti_version_no", "field_revision", "change"}},
		{name: "every failing field at once", body: `{"kti_version_no":0,"field_revision":-1,"change":"choose_extract","extract_id":"` + strings.Repeat("e", 65) +
			`","note":""}`, pointers: []string{"kti_version_no", "field_revision", "extract_id", "note"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPatch, path, strings.NewReader(tc.body))
			req.Header.Set("x-tenant-id", uuid.NewString())
			req.Header.Set("x-user-id", uuid.NewString())
			req.Header.Set("x-tenant-roles", "tender_admin")
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			var problem struct {
				ErrorCode string `json:"errorCode"`
				Errors    []struct {
					Field string `json:"field"`
				} `json:"validationErrors"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem), w.Body.String())
			assert.Equal(t, "VALIDATION_FAILED", problem.ErrorCode)
			pointers := make([]string, len(problem.Errors))
			for i, e := range problem.Errors {
				pointers[i] = e.Field
			}
			assert.Equal(t, tc.pointers, pointers)
		})
	}
}

func TestFieldWithoutExtractsListsNone(t *testing.T) {
	out := fieldsJSON([]documents.KeyField{{Key: "bid_bond"}})
	assert.Equal(t, []documents.Extract{}, out[0]["extracts"], "a field with no extract answers an empty list, not null")
}
