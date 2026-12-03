package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func codeOf(t *testing.T, err error) string {
	t.Helper()
	e, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	return e.Code.Name()
}

func bodyContext(contentType, body string) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", contentType)
	return c
}

func TestReadBody(t *testing.T) {
	tests := []struct {
		name        string
		contentType string
		body        string
		code        string
	}{
		{name: "json", contentType: "application/json", body: `{"a":1}`},
		{name: "json with charset", contentType: "application/json; charset=utf-8", body: `{}`},
		{name: "another media type", contentType: "text/plain", body: `{}`, code: "UNSUPPORTED_MEDIA_TYPE"},
		{name: "no media type", contentType: "", body: `{}`, code: "UNSUPPORTED_MEDIA_TYPE"},
		{name: "over 1 MB", contentType: "application/json", body: `"` + strings.Repeat("a", maxJSONBody) + `"`, code: "PAYLOAD_TOO_LARGE"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ReadBody(bodyContext(tt.contentType, tt.body))
			if tt.code != "" {
				assert.Equal(t, tt.code, codeOf(t, err))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.body, string(got))
		})
	}
}

func TestDecodeJSON(t *testing.T) {
	type req struct {
		Title string `json:"title"`
		Count int    `json:"count"`
	}
	tests := []struct {
		name  string
		body  string
		field string
		ok    bool
	}{
		{name: "valid", body: `{"title":"x","count":2}`, ok: true},
		{name: "unknown field", body: `{"title":"x","colour":"red"}`, field: "colour"},
		{name: "wrong type", body: `{"count":"two"}`, field: "count"},
		{name: "two values", body: `{} {}`},
		{name: "malformed", body: `{`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var r req
			err := DecodeJSON([]byte(tt.body), &r)
			if tt.ok {
				require.NoError(t, err)
				return
			}
			e, ok := errcode.As(err)
			require.True(t, ok)
			assert.Equal(t, errcode.ValidationFailed, e.Code)
			assert.Equal(t, tt.field, e.Fields[0].Field)
		})
	}
}

func TestCheckText(t *testing.T) {
	tests := []struct {
		name string
		s    string
		ok   bool
	}{
		{name: "plain", s: "Bridge works", ok: true},
		{name: "tab, line feed and carriage return", s: "a\tb\nc\r", ok: true},
		{name: "exactly at the bound", s: strings.Repeat("é", 20), ok: true},
		{name: "over the bound", s: strings.Repeat("é", 21)},
		{name: "NUL", s: "a\x00b"},
		{name: "control character", s: "a\x1bb"},
		{name: "invalid UTF-8", s: "a\xffb"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := CheckText("title", tt.s, 20)
			assert.Equal(t, tt.ok, f == nil)
		})
	}
	assert.NoError(t, Fields(nil, nil))
	err := Fields(nil, CheckText("title", "a\x00", 10))
	assert.Equal(t, "VALIDATION_FAILED", codeOf(t, err))
}

func TestIdempotencyKey(t *testing.T) {
	gin.SetMode(gin.TestMode)
	user := uuid.New()
	var got []*write.Key
	var errs []error
	r := gin.New()
	r.POST("/tenders/:tender_id", func(c *gin.Context) {
		c.Request = c.Request.WithContext(identity.With(context.Background(), identity.Identity{UserID: user}))
		k, err := IdempotencyKey(c, []byte(`{"a":1}`))
		got, errs = append(got, k), append(errs, err)
	})
	send := func(path, key string) {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		if key != "" {
			req.Header.Set(headerIdempotencyKey, key)
		}
		r.ServeHTTP(httptest.NewRecorder(), req)
	}
	send("/tenders/1", "")
	send("/tenders/1", strings.Repeat("k", 256))
	send("/tenders/1", "k1")
	send("/tenders/2", "k1")

	assert.Equal(t, "IDEMPOTENCY_KEY_REQUIRED", codeOf(t, errs[0]))
	assert.Equal(t, "VALIDATION_FAILED", codeOf(t, errs[1]))
	require.NoError(t, errs[2])
	assert.Equal(t, "k1", got[2].Value)
	assert.NotEqual(t, got[2].Fingerprint, got[3].Fingerprint, "a key reused on another Tender is a different request (§10.3 rule 3)")
}

func TestCursorRoundTrip(t *testing.T) {
	at, id := time.Date(2026, 12, 3, 9, 0, 0, 123, time.UTC), uuid.New()
	read := func(raw string) (*Cursor, error) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodGet, "/?cursor="+raw, nil)
		return DecodeCursor(c)
	}
	got, err := read(EncodeCursor(at, id))
	require.NoError(t, err)
	assert.True(t, at.Equal(got.At))
	assert.Equal(t, id, got.ID)
	none, err := read("")
	assert.NoError(t, err)
	assert.Nil(t, none)
	for _, bad := range []string{"!!", "e30"} {
		_, err := read(bad)
		assert.Equal(t, "INVALID_CURSOR", codeOf(t, err), bad)
	}
}
