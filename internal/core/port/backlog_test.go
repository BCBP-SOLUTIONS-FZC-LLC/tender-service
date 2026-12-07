package port

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestBacklogRaisesTheLoopsSignal(t *testing.T) {
	raised := 0
	ctx := WithBacklog(context.Background(), func() { raised++ })
	Backlog(ctx)
	assert.Equal(t, 1, raised)
}

func TestFullBatchRaisesTheSignalOnlyForAWholeBatch(t *testing.T) {
	raised := 0
	ctx := WithBacklog(context.Background(), func() { raised++ })
	FullBatch(ctx, 9, 10)
	FullBatch(ctx, 0, 0)
	assert.Zero(t, raised)
	FullBatch(ctx, 10, 10)
	assert.Equal(t, 1, raised)
}

func TestBacklogOutsideALoopDoesNothing(t *testing.T) {
	assert.NotPanics(t, func() {
		Backlog(context.Background())
		FullBatch(context.Background(), 1, 1)
	})
}
