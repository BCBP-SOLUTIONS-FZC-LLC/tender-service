package errcode

import (
	"errors"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const lldPath = "../../../../docs/lld/tender_service.md"

type appendixRow struct {
	status    int
	retryable bool
}

func appendixA(t *testing.T) map[string]appendixRow {
	t.Helper()
	raw, err := os.ReadFile(lldPath)
	require.NoError(t, err)
	text := string(raw)
	start := strings.Index(text, "## Appendix A")
	end := strings.Index(text, "## Appendix B")
	require.True(t, start >= 0 && end > start, "Appendix A must precede Appendix B")
	row := regexp.MustCompile("(?m)^\\| `([A-Z0-9_]+)` \\| (\\d+) \\| .*? \\| (.*?) \\| .*? \\|$")
	out := map[string]appendixRow{}
	for _, m := range row.FindAllStringSubmatch(text[start:end], -1) {
		status, err := strconv.Atoi(m[2])
		require.NoError(t, err)
		out[m[1]] = appendixRow{status: status, retryable: strings.TrimSpace(m[3]) != "No"}
	}
	require.NotEmpty(t, out)
	return out
}

func TestCatalogueMatchesAppendixA(t *testing.T) {
	want := appendixA(t)
	got := map[string]appendixRow{}
	for _, c := range All() {
		got[c.Name()] = appendixRow{status: c.Status(), retryable: c.Retryable()}
	}
	assert.Equal(t, want, got, "codes_gen.go must hold exactly the codes of LLD Appendix A")
}

func TestLookup(t *testing.T) {
	c, ok := Lookup("TENDER_NOT_FOUND")
	require.True(t, ok)
	assert.Equal(t, 404, c.Status())
	_, ok = Lookup("NOT_A_CODE")
	assert.False(t, ok)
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
