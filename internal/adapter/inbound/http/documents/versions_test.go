package documents

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func requestContext(method, body, contentType string) *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(method, "/", strings.NewReader(body))
	if contentType != "" {
		c.Request.Header.Set("Content-Type", contentType)
	}
	return c
}

func TestOptionalBody(t *testing.T) {
	var req reasonJSON
	body, err := optionalBody(requestContext(http.MethodDelete, "", ""), &req)
	require.NoError(t, err)
	assert.Nil(t, body, "the body of a deletion is optional")
	reason, err := req.text()
	require.NoError(t, err)
	assert.Empty(t, reason)

	body, err = optionalBody(requestContext(http.MethodDelete, `{"reason":"filed in error"}`, "application/json"), &req)
	require.NoError(t, err)
	assert.NotEmpty(t, body)
	reason, err = req.text()
	require.NoError(t, err)
	assert.Equal(t, "filed in error", reason)

	_, err = optionalBody(requestContext(http.MethodDelete, `{"why":"x"}`, "application/json"), &reasonJSON{})
	assert.Error(t, err, "an unknown field")
	_, err = optionalBody(requestContext(http.MethodDelete, `{}`, "text/plain"), &reasonJSON{})
	assert.Error(t, err, "a body that is not JSON")

	empty := ""
	_, err = reasonJSON{Reason: &empty}.text()
	assert.Error(t, err, "a reason holds at least one character")
}

func TestVersionRouteRefusals(t *testing.T) {
	tender, doc, ver := uuid.NewString(), uuid.NewString(), uuid.NewString()
	version := "/api/v1/tenders/" + tender + "/documents/" + doc + "/versions/" + ver
	text := []string{"Content-Type", "text/plain"}
	key := []string{"Idempotency-Key", "k1"}
	serveRefusals(t, []refusal{
		{name: "a deletion of a malformed Tender", method: http.MethodDelete, path: "/api/v1/tenders/x/documents/" + doc + "/versions/" + ver,
			status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a deletion of a malformed Document", method: http.MethodDelete, path: "/api/v1/tenders/" + tender + "/documents/x/versions/" + ver,
			status: 404, code: "DOCUMENT_VERSION_NOT_FOUND"},
		{name: "a deletion of a malformed version", method: http.MethodDelete, path: "/api/v1/tenders/" + tender + "/documents/" + doc + "/versions/x",
			status: 404, code: "DOCUMENT_VERSION_NOT_FOUND"},
		{name: "a deletion with a body that is not JSON", method: http.MethodDelete, path: version, body: `x`, status: 415,
			code: "UNSUPPORTED_MEDIA_TYPE", headers: text},
		{name: "a deletion with an unknown field", method: http.MethodDelete, path: version, body: `{"why":"x"}`, status: 400,
			code: "VALIDATION_FAILED", field: "why", headers: key},
		{name: "a restore of a malformed version", method: http.MethodPost, path: "/api/v1/tenders/x/documents/" + doc + "/versions/" + ver + "/restore",
			status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a restore without a key", method: http.MethodPost, path: version + "/restore", status: 400, code: "IDEMPOTENCY_KEY_REQUIRED"},
		{name: "a move of a malformed version", method: http.MethodPost, path: "/api/v1/tenders/x/documents/" + doc + "/versions/" + ver + "/move",
			body: `{}`, status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a move with a body that is not JSON", method: http.MethodPost, path: version + "/move", body: `x`, status: 415,
			code: "UNSUPPORTED_MEDIA_TYPE", headers: text},
		{name: "a move without a key", method: http.MethodPost, path: version + "/move", body: `{}`, status: 400, code: "IDEMPOTENCY_KEY_REQUIRED"},
		{name: "a move with an unknown field", method: http.MethodPost, path: version + "/move", body: `{"extra":1}`, status: 400,
			code: "VALIDATION_FAILED", field: "extra", headers: key},
		{name: "a move that names no target", method: http.MethodPost, path: version + "/move", body: `{"reason":"filed in error"}`, status: 400,
			code: "VALIDATION_FAILED", field: "target_tender_id", headers: key},
		{name: "a move with an empty reason", method: http.MethodPost, path: version + "/move", body: `{"reason":"","target_tender_id":"` + uuid.NewString() + `"}`,
			status: 400, code: "VALIDATION_FAILED", field: "reason", headers: key},
		{name: "a purge of a malformed Document", method: http.MethodPost, path: "/api/v1/documents/x/versions/" + ver + "/purge",
			status: 404, code: "DOCUMENT_VERSION_NOT_FOUND"},
		{name: "a purge of a malformed version", method: http.MethodPost, path: "/api/v1/documents/" + doc + "/versions/x/purge",
			status: 404, code: "DOCUMENT_VERSION_NOT_FOUND"},
		{name: "a purge with a body that is not JSON", method: http.MethodPost, path: "/api/v1/documents/" + doc + "/versions/" + ver + "/purge",
			body: `x`, status: 415, code: "UNSUPPORTED_MEDIA_TYPE", headers: text},
		{name: "a purge with an unknown field", method: http.MethodPost, path: "/api/v1/documents/" + doc + "/versions/" + ver + "/purge",
			body: `{"why":"x"}`, status: 400, code: "VALIDATION_FAILED", field: "why", headers: key},
	})
}

func TestReadVersionPath(t *testing.T) {
	c := requestContext(http.MethodPost, "", "")
	c.Params = gin.Params{{Key: "tender_id", Value: "x"}}
	_, ok := readVersionPath(c)
	assert.False(t, ok)
	assert.Equal(t, http.StatusNotFound, c.Writer.Status())
}
