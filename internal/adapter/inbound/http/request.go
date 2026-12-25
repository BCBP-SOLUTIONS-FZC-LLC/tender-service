package http

import (
	"bytes"
	"encoding"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const maxJSONBody = 1 << 20

const headerIdempotencyKey = "Idempotency-Key"

const maxIdempotencyKey = 255

func ReadBody(c *gin.Context) ([]byte, error) {
	return ReadBodyUpTo(c, maxJSONBody)
}

// ReadBodyUpTo reads a JSON body for a route with its own bound (LLD §12.10).
func ReadBodyUpTo(c *gin.Context, limit int64) ([]byte, error) {
	media, _, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if err != nil || media != "application/json" {
		return nil, errcode.New(errcode.UnsupportedMediaType, "")
	}
	body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, limit))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return nil, errcode.New(errcode.PayloadTooLarge, "")
	}
	if err != nil {
		return nil, errcode.Wrap(errcode.ValidationFailed, "the request body could not be read", err)
	}
	return body, nil
}

// ReadOptionalBody reads the body of a route that takes none: a request with no media type and no body is accepted as
// empty, and anything else is read as ReadBody reads it (LLD §5.2.2.1.12, §5.2.2.2.6, §5.2.4.5.3).
func ReadOptionalBody(c *gin.Context) ([]byte, error) {
	if c.GetHeader("Content-Type") == "" && c.Request.ContentLength <= 0 {
		body, err := io.ReadAll(io.LimitReader(c.Request.Body, 1))
		if err == nil && len(body) == 0 {
			return nil, nil
		}
		return nil, errcode.New(errcode.UnsupportedMediaType, "")
	}
	return ReadBody(c)
}

func DecodeJSON(body []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		field := jsonField(err)
		if field == "" {
			field = parseFailureField(body, dst)
		}
		return Validation(field, "the body is not a valid request")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Validation("", "the body holds more than one JSON value")
	}
	return nil
}

func jsonField(err error) string {
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		return typeErr.Field
	}
	if name, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
		return strings.Trim(name, `"`)
	}
	return ""
}

// parseFailureField names the field whose value a UUID or timestamp parser refused. encoding/json reports such a
// failure without a field, so each field is decoded again on its own, in declaration order. The fields of an embedded
// struct belong to the body itself.
func parseFailureField(body []byte, dst any) string {
	t := reflect.TypeOf(dst)
	if t == nil || t.Kind() != reflect.Pointer || t.Elem().Kind() != reflect.Struct {
		return ""
	}
	return failingField(body, t.Elem())
}

func failingField(body []byte, t reflect.Type) string {
	var raw map[string]json.RawMessage
	if json.Unmarshal(body, &raw) != nil {
		return ""
	}
	for i := range t.NumField() {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if f.Anonymous && name == "" {
			if inner := nestedStruct(f.Type); inner != nil {
				if embedded := failingField(body, inner); embedded != "" {
					return embedded
				}
			}
			continue
		}
		value, present := raw[name]
		if !f.IsExported() || name == "" || name == "-" || !present {
			continue
		}
		if json.Unmarshal(value, reflect.New(f.Type).Interface()) == nil {
			continue
		}
		if inner := nestedStruct(f.Type); inner != nil {
			if nested := failingField(value, inner); nested != "" {
				return name + "." + nested
			}
		}
		return name
	}
	return ""
}

func nestedStruct(t reflect.Type) reflect.Type {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct || reflect.PointerTo(t).Implements(textUnmarshaler) || reflect.PointerTo(t).Implements(jsonUnmarshaler) {
		return nil
	}
	return t
}

var (
	textUnmarshaler = reflect.TypeFor[encoding.TextUnmarshaler]()
	jsonUnmarshaler = reflect.TypeFor[json.Unmarshaler]()
)

func CheckText(field, s string, maxRunes int) *errcode.FieldError {
	if !utf8.ValidString(s) {
		return &errcode.FieldError{Field: field, Message: "is not valid UTF-8"}
	}
	for _, r := range s {
		if unicode.IsControl(r) && r != '\t' && r != '\n' && r != '\r' {
			return &errcode.FieldError{Field: field, Message: "holds a control character"}
		}
	}
	if utf8.RuneCountInString(s) > maxRunes {
		return &errcode.FieldError{Field: field, Message: fmt.Sprintf("is longer than %d characters", maxRunes)}
	}
	return nil
}

func Fields(failed ...*errcode.FieldError) error {
	var out []errcode.FieldError
	for _, f := range failed {
		if f != nil {
			out = append(out, *f)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return errcode.New(errcode.ValidationFailed, "").WithFields(out...)
}

func Validation(field, msg string) error {
	return errcode.New(errcode.ValidationFailed, "").WithFields(errcode.FieldError{Field: field, Message: msg})
}

func IdempotencyKey(c *gin.Context, body []byte) (*write.Key, error) {
	if c.GetHeader(headerIdempotencyKey) == "" {
		return nil, errcode.New(errcode.IdempotencyKeyRequired, "")
	}
	return OptionalIdempotencyKey(c, body)
}

// OptionalIdempotencyKey reads the key of a route where it is optional: no header answers a nil key, so the write runs
// without replay protection.
func OptionalIdempotencyKey(c *gin.Context, body []byte) (*write.Key, error) {
	key := c.GetHeader(headerIdempotencyKey)
	if key == "" {
		return nil, nil
	}
	if len(key) > maxIdempotencyKey || CheckText(headerIdempotencyKey, key, maxIdempotencyKey) != nil {
		return nil, Validation(headerIdempotencyKey, "is not a valid key")
	}
	id, _ := identity.From(c.Request.Context())
	user := id.UserID.String()
	if id.System {
		user = identity.SystemUser
	}
	return &write.Key{Value: key, Fingerprint: idempotency.Fingerprint(c.Request.Method, routeIdentity(c), user, body)}, nil
}

// routeIdentity adds the path parameters to the route template, so a key reused on another resource conflicts (§10.3 rule 3).
func routeIdentity(c *gin.Context) string {
	params := slices.SortedFunc(slices.Values(c.Params), func(a, b gin.Param) int { return strings.Compare(a.Key, b.Key) })
	var b strings.Builder
	b.WriteString(c.FullPath())
	for _, p := range params {
		b.WriteString("|" + p.Key + "=" + p.Value)
	}
	return b.String()
}

func Caller(c *gin.Context) identity.Identity {
	id, _ := identity.From(c.Request.Context())
	return id
}

func Required(field string, s *string, maxRunes int) *errcode.FieldError {
	if s == nil || *s == "" {
		return &errcode.FieldError{Field: field, Message: "is required"}
	}
	return CheckText(field, *s, maxRunes)
}

// RequiredNonBlank is Required for the explanation sealed into an evidence record: a value of whitespace only holds no
// explanation and is refused as absent. The service does not trim an accepted value.
func RequiredNonBlank(field string, s *string, maxRunes int) *errcode.FieldError {
	if s != nil && strings.TrimSpace(*s) == "" {
		return &errcode.FieldError{Field: field, Message: "is required"}
	}
	return Required(field, s, maxRunes)
}

func Optional(field string, s *string, maxRunes int) *errcode.FieldError {
	if s == nil {
		return nil
	}
	return Required(field, s, maxRunes)
}

func QueryUUID(c *gin.Context, name string, bad *[]*errcode.FieldError) *uuid.UUID {
	raw, ok := c.GetQuery(name)
	if !ok {
		return nil
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		*bad = append(*bad, &errcode.FieldError{Field: name, Message: "is not a UUID"})
		return nil
	}
	return &id
}

// ParseLimit reads the page size: 50 by default, 1 to 100 when given.
func ParseLimit(c *gin.Context, bad *[]*errcode.FieldError) int {
	raw := c.Query("limit")
	if raw == "" {
		return 50
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 100 {
		*bad = append(*bad, &errcode.FieldError{Field: "limit", Message: "is not between 1 and 100"})
	}
	return n
}

type Cursor struct {
	At time.Time `json:"r"`
	ID uuid.UUID `json:"i"`
}

func EncodeCursor(at time.Time, id uuid.UUID) string {
	raw, _ := json.Marshal(Cursor{At: at, ID: id})
	return base64.RawURLEncoding.EncodeToString(raw)
}

// DecodeCursor reads the cursor query parameter. A missing cursor is nil; a
// malformed one answers INVALID_CURSOR.
func DecodeCursor(c *gin.Context) (*Cursor, error) {
	s := c.Query("cursor")
	if s == "" {
		return nil, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	var cur Cursor
	if err != nil || json.Unmarshal(raw, &cur) != nil || cur.ID == uuid.Nil || cur.At.IsZero() {
		return nil, errcode.New(errcode.InvalidCursor, "")
	}
	return &cur, nil
}

func Time(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.RFC3339Nano)
	return &s
}

// EncodeID is the cursor of a list paged by id alone.
func EncodeID(id uuid.UUID) string {
	return base64.RawURLEncoding.EncodeToString(id[:])
}

// DecodeID reads an id cursor; a missing cursor is uuid.Nil.
func DecodeID(c *gin.Context) (uuid.UUID, error) {
	s := c.Query("cursor")
	if s == "" {
		return uuid.Nil, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(raw) != len(uuid.Nil) {
		return uuid.Nil, errcode.New(errcode.InvalidCursor, "")
	}
	return uuid.UUID(raw), nil
}

// EncodeOffset is the cursor of a list a peer pages by offset.
func EncodeOffset(n int) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(n)))
}

// DecodeOffset reads an offset cursor. The stores narrow an offset to a 32-bit column, so a value above
// math.MaxInt32 is a cursor the route never issued.
func DecodeOffset(c *gin.Context) (int, error) {
	s := c.Query("cursor")
	if s == "" {
		return 0, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	n, convErr := strconv.Atoi(string(raw))
	if err != nil || convErr != nil || n < 0 || n > math.MaxInt32 {
		return 0, errcode.New(errcode.InvalidCursor, "")
	}
	return n, nil
}
