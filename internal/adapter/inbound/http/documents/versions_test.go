package documents

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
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

func TestReadVersionPath(t *testing.T) {
	c := requestContext(http.MethodPost, "", "")
	c.Params = gin.Params{{Key: "tender_id", Value: "x"}}
	_, ok := readVersionPath(c)
	assert.False(t, ok)
	assert.Equal(t, http.StatusNotFound, c.Writer.Status())
}
