package http

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
)

// maxJSONBody is the JSON body bound of §12.10.
const maxJSONBody = 1 << 20

// headerIdempotencyKey carries the client's key (§10.3).
const headerIdempotencyKey = "Idempotency-Key"

// maxIdempotencyKey bounds the key's length (TS-Q17).
const maxIdempotencyKey = 255

// ReadBody returns the request body as JSON bytes: application/json, at most
// 1 MB (§12.10). The bytes feed both the decoder and the idempotency fingerprint.
func ReadBody(c *gin.Context) ([]byte, error) {
	media, _, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if err != nil || media != "application/json" {
		return nil, errcode.New(errcode.UnsupportedMediaType, "")
	}
	body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, maxJSONBody))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return nil, errcode.New(errcode.PayloadTooLarge, "")
	}
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	return body, nil
}

// DecodeJSON decodes body into dst, refusing an unknown field, a second value
// and a malformed document with 400 VALIDATION_FAILED (§12.10).
func DecodeJSON(body []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return validation(jsonField(err), "the body is not a valid request")
	}
	if dec.More() {
		return validation("", "the body holds more than one JSON value")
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

// CheckText refuses text that is not valid UTF-8, holds a NUL or a control
// character other than tab, line feed and carriage return, or is longer than
// maxRunes (§12.10). An empty text passes; a required field checks presence itself.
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

// Fields returns 400 VALIDATION_FAILED carrying the failed fields, or nil when none failed.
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

func validation(field, msg string) error {
	return errcode.New(errcode.ValidationFailed, "").WithFields(errcode.FieldError{Field: field, Message: msg})
}

// Key is a request's Idempotency-Key with its fingerprint.
type Key struct {
	Value       string
	Fingerprint string
}

// IdempotencyKey reads the request's key, refusing a missing one with 400
// IDEMPOTENCY_KEY_REQUIRED (§10.3 rule 1), and fingerprints the method, the
// route template, the acting user and body (§10.3 rule 2).
func IdempotencyKey(c *gin.Context, body []byte) (Key, error) {
	key := c.GetHeader(headerIdempotencyKey)
	if key == "" {
		return Key{}, errcode.New(errcode.IdempotencyKeyRequired, "")
	}
	if len(key) > maxIdempotencyKey || CheckText(headerIdempotencyKey, key, maxIdempotencyKey) != nil {
		return Key{}, validation(headerIdempotencyKey, "is not a valid key")
	}
	id, _ := identity.From(c.Request.Context())
	user := id.UserID.String()
	if id.System {
		user = identity.SystemUser
	}
	return Key{Value: key, Fingerprint: idempotency.Fingerprint(c.Request.Method, c.FullPath(), user, body)}, nil
}
