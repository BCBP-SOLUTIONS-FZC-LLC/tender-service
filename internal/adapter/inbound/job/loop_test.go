package job

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

func TestLoopRunsUntilCancelledAndTicks(t *testing.T) {
	log := mocks.NewMockLogger(gomock.NewController(t))
	log.EXPECT().Debug("loop pass", gomock.Any()).AnyTimes()
	log.EXPECT().Error("loop pass failed", gomock.Any()).MinTimes(1)
	var calls atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	l := NewLoop("stage_retry", func(ctx context.Context) (int, error) {
		_, ok := ctx.Deadline()
		assert.True(t, ok, "each pass has a budget")
		if calls.Add(1) == 1 {
			return 0, assert.AnError
		}
		if calls.Load() >= 3 {
			cancel()
		}
		return 1, nil
	}, time.Millisecond, time.Second, log)
	before := l.LastTick()
	assert.NoError(t, l.Run(ctx))
	assert.Equal(t, "stage_retry", l.Name())
	assert.GreaterOrEqual(t, calls.Load(), int32(3))
	assert.True(t, l.LastTick().After(before) || l.LastTick().Equal(before))
}
