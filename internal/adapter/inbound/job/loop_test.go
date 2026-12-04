package job

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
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

type runs struct {
	port.NopMetrics
	seen []port.JobRun
}

func (r *runs) JobRun(_ string, run port.JobRun) { r.seen = append(r.seen, run) }

func TestLoopRecordsEachPass(t *testing.T) {
	log := mocks.NewMockLogger(gomock.NewController(t))
	log.EXPECT().Debug(gomock.Any(), gomock.Any()).AnyTimes()
	log.EXPECT().Error(gomock.Any(), gomock.Any()).AnyTimes()
	results := []error{nil, assert.AnError, context.DeadlineExceeded}
	m := &runs{}
	l := NewLoop("extraction", func(ctx context.Context) (int, error) {
		err := results[0]
		results = results[1:]
		if errors.Is(err, context.DeadlineExceeded) {
			<-ctx.Done()
			return 4, nil
		}
		return 2, err
	}, time.Hour, 20*time.Millisecond, log).WithMetrics(m)
	for range 3 {
		l.once(context.Background())
	}
	require.Len(t, m.seen, 3)
	assert.Equal(t, port.JobSuccess, m.seen[0].Outcome)
	assert.True(t, m.seen[0].Succeeded)
	assert.Equal(t, map[string]int{"done": 2}, m.seen[0].Items)
	assert.Equal(t, port.JobError, m.seen[1].Outcome)
	assert.False(t, m.seen[1].Succeeded)
	assert.True(t, m.seen[2].Backlog, "a pass that ran out of budget leaves a backlog")
	assert.False(t, m.seen[2].Succeeded)
}
