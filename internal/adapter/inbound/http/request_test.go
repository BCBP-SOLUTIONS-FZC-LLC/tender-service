package http

import (
	"context"
	"encoding/base64"
	"errors"
	"math"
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

func TestReadOptionalBody(t *testing.T) {
	got, err := ReadOptionalBody(bodyContext("", ""))
	require.NoError(t, err)
	assert.Empty(t, got, "no media type and no body is an empty body")

	got, err = ReadOptionalBody(bodyContext("application/json", `{}`))
	require.NoError(t, err)
	assert.Equal(t, `{}`, string(got))

	_, err = ReadOptionalBody(bodyContext("", `{}`))
	assert.Equal(t, "UNSUPPORTED_MEDIA_TYPE", codeOf(t, err), "a body without a media type")

	chunked := bodyContext("", `{}`)
	chunked.Request.ContentLength = -1
	_, err = ReadOptionalBody(chunked)
	assert.Equal(t, "UNSUPPORTED_MEDIA_TYPE", codeOf(t, err), "a body of unknown length without a media type")
}

func TestDecodeJSON(t *testing.T) {
	type inner struct {
		Item uuid.UUID `json:"item"`
	}
	type Embedded struct {
		Owner uuid.UUID `json:"owner"`
	}
	type req struct {
		Embedded
		Title       string               `json:"title"`
		Count       int                  `json:"count"`
		PackageID   *uuid.UUID           `json:"package_id"`
		VendorID    uuid.UUID            `json:"vendor_id"`
		RespondedAt *time.Time           `json:"responded_at"`
		Items       []uuid.UUID          `json:"items"`
		ByNode      map[string]uuid.UUID `json:"by_node"`
		Nested      *inner               `json:"nested"`
	}
	tests := []struct {
		name  string
		body  string
		field string
		ok    bool
	}{
		{name: "valid", body: `{"title":"x","count":2}`, ok: true},
		{name: "a UUID", body: `{"title":"x","package_id":"` + uuid.NewString() + `","responded_at":"2026-01-02T03:04:05Z"}`, ok: true},
		{name: "a pointer UUID that is no UUID", body: `{"title":"x","package_id":"nope"}`, field: "package_id"},
		{name: "a UUID that is no UUID", body: `{"vendor_id":"1234"}`, field: "vendor_id"},
		{name: "a timestamp that is no timestamp", body: `{"responded_at":"yesterday"}`, field: "responded_at"},
		{name: "a UUID list entry that is no UUID", body: `{"items":["` + uuid.NewString() + `","x"]}`, field: "items"},
		{name: "a UUID map value that is no UUID", body: `{"by_node":{"a":"x"}}`, field: "by_node"},
		{name: "a nested UUID that is no UUID", body: `{"nested":{"item":"x"}}`, field: "nested.item"},
		{name: "a UUID of an embedded struct that is no UUID", body: `{"owner":"x"}`, field: "owner"},
		{name: "the first failing field in order", body: `{"responded_at":"x","package_id":"y"}`, field: "package_id"},
		{name: "unknown field", body: `{"title":"x","colour":"red"}`, field: "colour"},
		{name: "wrong type", body: `{"count":"two"}`, field: "count"},
		{name: "two values", body: `{} {}`},
		{name: "a stray brace", body: `{}}`},
		{name: "a stray bracket", body: `{}]`},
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

func queryContext(query string) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/?"+query, nil)
	return c
}

func TestIdempotencyKeyOfASystemCaller(t *testing.T) {
	user, tender := uuid.New(), "t1"
	key := func(id identity.Identity) *write.Key {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/", nil).WithContext(identity.With(context.Background(), id))
		c.Request.Header.Set(headerIdempotencyKey, "k1")
		c.Params = gin.Params{{Key: "tender_id", Value: tender}}
		k, err := IdempotencyKey(c, nil)
		require.NoError(t, err)
		return k
	}
	person := key(identity.Identity{UserID: user})
	other := key(identity.Identity{UserID: uuid.New()})
	system := key(identity.Identity{UserID: uuid.New(), System: true})
	again := key(identity.Identity{UserID: uuid.New(), System: true})
	assert.NotEqual(t, person.Fingerprint, other.Fingerprint, "a key is a person's own")
	assert.NotEqual(t, person.Fingerprint, system.Fingerprint)
	assert.Equal(t, system.Fingerprint, again.Fingerprint, "every system caller is one caller, whatever the user header says")
}

func TestIdempotencyKeyNamesEveryPathParameter(t *testing.T) {
	key := func(params ...gin.Param) string {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/", nil).WithContext(identity.With(context.Background(), identity.Identity{}))
		c.Request.Header.Set(headerIdempotencyKey, "k1")
		c.Params = params
		k, err := IdempotencyKey(c, nil)
		require.NoError(t, err)
		return k.Fingerprint
	}
	forward := key(gin.Param{Key: "tender_id", Value: "t1"}, gin.Param{Key: "document_id", Value: "d1"})
	reversed := key(gin.Param{Key: "document_id", Value: "d1"}, gin.Param{Key: "tender_id", Value: "t1"})
	other := key(gin.Param{Key: "tender_id", Value: "t1"}, gin.Param{Key: "document_id", Value: "d2"})
	assert.Equal(t, forward, reversed, "the order the router lists parameters in does not change the request")
	assert.NotEqual(t, forward, other, "a key reused on another document is a different request (§10.3 rule 3)")
}

func TestCallerReadsTheIdentityOfTheRequest(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	assert.Equal(t, identity.Identity{}, Caller(c), "a request with no identity is the zero caller")
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	c.Request = c.Request.WithContext(identity.With(context.Background(), id))
	assert.Equal(t, id, Caller(c))
}

func TestRequiredAndOptionalText(t *testing.T) {
	empty, word, long := "", "tender", strings.Repeat("a", 11)
	assert.Equal(t, "is required", Required("title", nil, 10).Message)
	assert.Equal(t, "is required", Required("title", &empty, 10).Message)
	assert.Nil(t, Required("title", &word, 10))
	blank, padded := " \t\r\n  ", "  tender  "
	assert.Nil(t, Required("title", &blank, 10), "Required refuses only an absent or empty value")
	assert.Equal(t, "is required", RequiredNonBlank("reason", nil, 10).Message)
	assert.Equal(t, "is required", RequiredNonBlank("reason", &empty, 10).Message)
	assert.Equal(t, "is required", RequiredNonBlank("reason", &blank, 10).Message, "a value of whitespace only holds no explanation")
	assert.Nil(t, RequiredNonBlank("reason", &padded, 10), "a value with text is accepted as given")
	assert.Equal(t, "reason", RequiredNonBlank("reason", &long, 10).Field, "the length limit is the text check's")
	assert.Equal(t, "title", Required("title", &long, 10).Field, "the length limit is the text check's")
	assert.Nil(t, Optional("title", nil, 10), "an absent optional text passes")
	assert.Equal(t, "is required", Optional("title", &empty, 10).Message, "a present optional text is not empty")
	assert.Nil(t, Optional("title", &word, 10))
}

func TestQueryUUID(t *testing.T) {
	id := uuid.New()
	var bad []*errcode.FieldError
	assert.Nil(t, QueryUUID(queryContext(""), "stage_id", &bad))
	assert.Empty(t, bad, "an absent parameter is no error")
	got := QueryUUID(queryContext("stage_id="+id.String()), "stage_id", &bad)
	require.NotNil(t, got)
	assert.Equal(t, id, *got)
	assert.Nil(t, QueryUUID(queryContext("stage_id=x"), "stage_id", &bad))
	require.Len(t, bad, 1)
	assert.Equal(t, "stage_id", bad[0].Field)
	assert.Nil(t, QueryUUID(queryContext("package_id="), "package_id", &bad))
	require.Len(t, bad, 2, "an identifier filter that is present and empty is not read as absent")
	assert.Equal(t, "package_id", bad[1].Field)
}

func TestParseLimit(t *testing.T) {
	for query, want := range map[string]int{"": 50, "limit=1": 1, "limit=100": 100, "limit=25": 25} {
		var bad []*errcode.FieldError
		assert.Equal(t, want, ParseLimit(queryContext(query), &bad), query)
		assert.Empty(t, bad, query)
	}
	for _, query := range []string{"limit=0", "limit=101", "limit=-1", "limit=ten"} {
		var bad []*errcode.FieldError
		ParseLimit(queryContext(query), &bad)
		require.Len(t, bad, 1, query)
		assert.Equal(t, "limit", bad[0].Field, query)
	}
}

func TestTimeIsRFC3339InUTC(t *testing.T) {
	assert.Nil(t, Time(nil))
	at := time.Date(2026, 12, 3, 9, 30, 0, 5, time.FixedZone("plus3", 3*3600))
	got := Time(&at)
	require.NotNil(t, got)
	assert.Equal(t, "2026-12-03T06:30:00.000000005Z", *got)
}

func TestIDAndOffsetCursors(t *testing.T) {
	id := uuid.New()
	got, err := DecodeID(queryContext("cursor=" + EncodeID(id)))
	require.NoError(t, err)
	assert.Equal(t, id, got)
	none, err := DecodeID(queryContext(""))
	require.NoError(t, err)
	assert.Equal(t, uuid.Nil, none, "no cursor is the start of the list")
	for _, bad := range []string{"@@", EncodeOffset(7)} {
		_, err = DecodeID(queryContext("cursor=" + bad))
		assert.Equal(t, "INVALID_CURSOR", codeOf(t, err), bad)
	}

	n, err := DecodeOffset(queryContext("cursor=" + EncodeOffset(40)))
	require.NoError(t, err)
	assert.Equal(t, 40, n)
	n, err = DecodeOffset(queryContext(""))
	require.NoError(t, err)
	assert.Zero(t, n)
	offsetOf := func(digits string) string { return base64.RawURLEncoding.EncodeToString([]byte(digits)) }
	n, err = DecodeOffset(queryContext("cursor=" + offsetOf("2147483647")))
	require.NoError(t, err, "the largest offset a store can narrow to int32")
	assert.Equal(t, 2147483647, n)
	for _, bad := range []string{"@@", EncodeID(id), EncodeOffset(-1), offsetOf("2147483648"), offsetOf("4294967297")} {
		_, err = DecodeOffset(queryContext("cursor=" + bad))
		assert.Equal(t, "INVALID_CURSOR", codeOf(t, err), bad)
	}
}

func TestDecodeOffset_AboveInt32_AnswersInvalidCursor(t *testing.T) {
	n, err := DecodeOffset(queryContext("cursor=" + EncodeOffset(math.MaxInt32)))
	require.NoError(t, err)
	assert.Equal(t, math.MaxInt32, n)
	for _, tooBig := range []int{math.MaxInt32 + 1, 1 << 32} {
		_, err = DecodeOffset(queryContext("cursor=" + EncodeOffset(tooBig)))
		assert.Equal(t, "INVALID_CURSOR", codeOf(t, err), tooBig)
	}
}

type failingBody struct{}

func (failingBody) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

func TestReadBodyFailureAnswersAProblem(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/x", failingBody{})
	c.Request.Header.Set("Content-Type", "application/json")
	_, err := ReadBody(c)
	require.Error(t, err)
	coded, ok := errcode.As(err)
	require.True(t, ok, "a body that cannot be read answers a coded problem, not a bare 500")
	assert.Equal(t, errcode.ValidationFailed, coded.Code)
	assert.EqualError(t, coded.Cause, "connection reset")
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
