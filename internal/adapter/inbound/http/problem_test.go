package http

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
)

func renderVia(t *testing.T, err error) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	ok := func(c *gin.Context) { AbortWithError(c, err) }
	r := newTestRouter(t, okPing(), Routes{}, nil)
	r.GET("/probe-error", ok)
	w := serve(r, http.MethodGet, "/probe-error")
	var body map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	return w, body
}

func TestEveryCodeHasItsOwnProblemType(t *testing.T) {
	for _, c := range errcode.All() {
		pt := ProblemType(c)
		assert.Equal(t, c.Status(), pt.Status, c.Name())
		assert.Equal(t, c.Name(), pt.Code, c.Name())
	}
	assert.Equal(t, "tender-not-found", typeName("TENDER_NOT_FOUND"))
	assert.Equal(t, "Tender not found", title("TENDER_NOT_FOUND"))
}

func TestDomainErrorRendersAsItsProblem(t *testing.T) {
	err := errcode.New(errcode.OptimisticLockConflict, "The Tender changed since it was read.").
		With("current_record_version", 7)
	w, body := renderVia(t, err)
	assert.Equal(t, http.StatusConflict, w.Code)
	assert.Equal(t, "application/problem+json", w.Header().Get("Content-Type"))
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", body["errorCode"])
	assert.Equal(t, "https://errors.company.com/tender/optimistic-lock-conflict", body["type"])
	assert.Equal(t, "Optimistic lock conflict", body["title"])
	assert.Equal(t, "The Tender changed since it was read.", body["detail"])
	assert.EqualValues(t, 7, body["current_record_version"])
	assert.Empty(t, w.Header().Get("Retry-After"))
}

func TestValidationFieldsNeverEchoTheValue(t *testing.T) {
	err := errcode.New(errcode.ValidationFailed, "A field is malformed.").
		WithFields(errcode.FieldError{Field: "title", Message: "too_long"})
	w, body := renderVia(t, err)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Equal(t, []any{map[string]any{"field": "title", "message": "too_long"}}, body["validationErrors"])
}

func TestRetryAfterOnLimiterAndUnavailable(t *testing.T) {
	w, _ := renderVia(t, errcode.New(errcode.RateLimited, "Too many calls.").WithRetryAfter(1500*time.Millisecond))
	assert.Equal(t, http.StatusTooManyRequests, w.Code)
	assert.Equal(t, "2", w.Header().Get("Retry-After"))

	w, body := renderVia(t, errcode.New(errcode.TenderUnavailable, "The database did not answer.").WithRetryAfter(3*time.Second))
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Equal(t, "3", w.Header().Get("Retry-After"))
	assert.Equal(t, "The database did not answer.", body["detail"], "a 503 keeps its detail")

	w, _ = renderVia(t, errcode.New(errcode.TenderNotFound, "x").WithRetryAfter(time.Second))
	assert.Empty(t, w.Header().Get("Retry-After"), "Retry-After is only for 429 and 503")
}

func TestInternalErrorCarriesNoDetailOrExtension(t *testing.T) {
	w, body := renderVia(t, errcode.Wrap(errcode.InternalError, "secret detail", errors.New("sql text")).With("reason", "x"))
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.NotContains(t, w.Body.String(), "secret detail")
	assert.NotContains(t, w.Body.String(), "sql text")
	assert.Nil(t, body["reason"])
}

func TestOtherErrorsAreABare500(t *testing.T) {
	w, _ := renderVia(t, errors.New("pq: relation does not exist"))
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.NotContains(t, w.Body.String(), "relation")
}
