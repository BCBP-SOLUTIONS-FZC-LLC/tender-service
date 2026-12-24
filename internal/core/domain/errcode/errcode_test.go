package errcode

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLookup(t *testing.T) {
	c, ok := Lookup("TENDER_NOT_FOUND")
	require.True(t, ok)
	assert.Equal(t, 404, c.Status())
	_, ok = Lookup("NOT_A_CODE")
	assert.False(t, ok)
}

func TestScanCodesFollowTheCatalogue(t *testing.T) {
	assert.Equal(t, 409, DocumentScanPending.Status())
	assert.True(t, DocumentScanPending.Retryable(), "a verdict opens the file (Appendix A)")
	assert.Equal(t, 409, DocumentBlocked.Status())
	assert.False(t, DocumentBlocked.Retryable())
}

func TestRegisterRefusesDuplicate(t *testing.T) {
	assert.Panics(t, func() { register("TENDER_NOT_FOUND", 404, false) })
}

func TestErrorCarriesCodeDetailAndCause(t *testing.T) {
	cause := errors.New("pool exhausted")
	e := Wrap(TenderUnavailable, "The service could not reach its database.", cause).
		WithRetryAfter(2*time.Second).
		With("reason", "pool").
		WithFields(FieldError{Field: "title", Message: "too_long"})

	assert.ErrorIs(t, e, cause)
	assert.ErrorIs(t, e, New(TenderUnavailable, "other detail"))
	assert.NotErrorIs(t, e, New(TenderNotFound, ""))
	assert.Contains(t, e.Error(), "TENDER_UNAVAILABLE")
	assert.Contains(t, e.Error(), "pool exhausted")
	assert.Equal(t, 2*time.Second, e.RetryAfter)
	assert.Equal(t, "pool", e.Extensions["reason"])
	assert.Len(t, e.Fields, 1)

	got, ok := As(errors.Join(errors.New("outer"), e))
	require.True(t, ok)
	assert.Equal(t, TenderUnavailable, got.Code)
	_, ok = As(cause)
	assert.False(t, ok)

	plain := New(TenderNotFound, "No such Tender.")
	assert.Equal(t, "TENDER_NOT_FOUND: No such Tender.", plain.Error())
	assert.NoError(t, plain.Unwrap())
	assert.False(t, plain.Is(errors.New("x")))
}
