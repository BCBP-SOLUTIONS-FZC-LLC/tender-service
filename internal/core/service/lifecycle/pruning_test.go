package lifecycle

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

func TestPruningRepeatsAStepUntilABatchComesBackShort(t *testing.T) {
	batches := []int64{3, 3, 1}
	calls := 0
	step := PruneStep{Name: "outbox", Run: func(_ context.Context, limit int) (int64, error) {
		assert.Equal(t, 3, limit)
		n := batches[calls]
		calls++
		return n, nil
	}}
	total, err := NewPruning(nil, 3, step).RunOnce(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 7, total)
	assert.Equal(t, 3, calls)
}

func TestPruningStopsAtTheFirstFailingStep(t *testing.T) {
	down := errors.New("database down")
	later := 0
	steps := []PruneStep{
		{Name: "inbox", Run: func(context.Context, int) (int64, error) { return 2, nil }},
		{Name: "outbox", Run: func(context.Context, int) (int64, error) { return 1, down }},
		{Name: "failures", Run: func(context.Context, int) (int64, error) { later++; return 0, nil }},
	}
	total, err := NewPruning(nil, 5, steps...).RunOnce(context.Background())
	require.ErrorIs(t, err, down)
	assert.Contains(t, err.Error(), "prune outbox", "the error names the step")
	assert.Equal(t, 3, total, "what the earlier steps and the failing batch deleted is counted")
	assert.Zero(t, later, "the steps after it do not run")
}

func TestPruningRunsATransactionStepInsideItsOwnTransaction(t *testing.T) {
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	opened := 0
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, fn func(context.Context) error) error {
		opened++
		return fn(ctx)
	}).AnyTimes()
	step := PruneStep{Name: "archive", InTx: true, Run: func(context.Context, int) (int64, error) { return 0, nil }}
	_, err := NewPruning(tx, 5, step).RunOnce(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, opened)
}
