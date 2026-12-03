package lifecycle

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
)

func TestBatchIDs(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	got, err := batchIDs(a.String() + ",bad," + b.String() + "," + a.String())
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{a, b}, got, "duplicates and malformed ids are dropped")

	_, err = batchIDs(strings.Repeat(a.String()+",", 50) + a.String())
	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.BatchTooLarge, e.Code)

	_, err = batchIDs("")
	e, ok = errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.ValidationFailed, e.Code)
}
