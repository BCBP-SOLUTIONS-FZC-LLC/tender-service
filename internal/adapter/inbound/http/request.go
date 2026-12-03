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

const maxJSONBody = 1 << 20

const headerIdempotencyKey = "Idempotency-Key"

const maxIdempotencyKey = 255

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

func validation(field, msg string) error {
	return errcode.New(errcode.ValidationFailed, "").WithFields(errcode.FieldError{Field: field, Message: msg})
}

type Key struct {
	Value       string
	Fingerprint string
}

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
