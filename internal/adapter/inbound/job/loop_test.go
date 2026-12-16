package job

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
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
	l.jitter = func() time.Duration { return 0 }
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
	m := &runs{}
	// A pass that returns at once gets an hour, so a stalled machine never reads it as out of budget.
	once := func(budget time.Duration, pass func(context.Context) (int, error)) {
		NewLoop("extraction", pass, time.Hour, budget, log).WithMetrics(m).once(context.Background())
	}
	once(time.Hour, func(context.Context) (int, error) { return 2, nil })
	once(time.Hour, func(context.Context) (int, error) { return 2, assert.AnError })
	once(10*time.Millisecond, func(ctx context.Context) (int, error) {
		<-ctx.Done()
		return 4, nil
	})
	require.Len(t, m.seen, 3)
	assert.Equal(t, port.JobSuccess, m.seen[0].Outcome)
	assert.True(t, m.seen[0].Succeeded)
	assert.Equal(t, map[string]int{"done": 2, "skipped": 0, "retry": 0, "terminal": 0}, m.seen[0].Items)
	assert.Equal(t, port.JobError, m.seen[1].Outcome)
	assert.False(t, m.seen[1].Succeeded)
	assert.True(t, m.seen[2].Backlog, "a pass that ran out of budget leaves a backlog")
	assert.False(t, m.seen[2].Succeeded)
}

// A pass returns the items it claimed, so the items it reported as skipped, retry or terminal leave the done count.
func TestLoopSplitsItsClaimedItemsByResult(t *testing.T) {
	log := mocks.NewMockLogger(gomock.NewController(t))
	log.EXPECT().Debug(gomock.Any(), gomock.Any()).AnyTimes()
	m := &runs{}
	l := NewLoop("stage_retry", func(ctx context.Context) (int, error) {
		port.ItemResult(ctx, port.ItemSkipped)
		port.ItemResult(ctx, port.ItemRetry)
		port.ItemResult(ctx, port.ItemTerminal)
		port.ItemResult(ctx, port.ItemTerminal)
		return 6, nil
	}, time.Hour, time.Hour, log).WithMetrics(m)
	l.once(context.Background())
	l.pass = func(ctx context.Context) (int, error) {
		port.ItemResult(ctx, port.ItemRetry)
		return 1, nil
	}
	l.once(context.Background())
	l.pass = func(context.Context) (int, error) { return 3, nil }
	l.once(context.Background())

	require.Len(t, m.seen, 3)
	assert.Equal(t, map[string]int{"done": 2, "skipped": 1, "retry": 1, "terminal": 2}, m.seen[0].Items)
	assert.Equal(t, map[string]int{"done": 0, "skipped": 0, "retry": 1, "terminal": 0}, m.seen[1].Items, "the counts belong to one pass")
	assert.Equal(t, map[string]int{"done": 3, "skipped": 0, "retry": 0, "terminal": 0}, m.seen[2].Items)
	assert.Equal(t, port.JobFailure, m.seen[1].Outcome)
	assert.False(t, m.seen[1].Succeeded, "a pass that left an item for later did not finish every item it claimed (§15.4 rule 6)")
	assert.True(t, m.seen[2].Succeeded)
}

func TestLoopReportsABacklogWhenAPassStopsAtItsBatch(t *testing.T) {
	log := mocks.NewMockLogger(gomock.NewController(t))
	log.EXPECT().Debug(gomock.Any(), gomock.Any()).AnyTimes()
	m := &runs{}
	l := NewLoop("stage_retry", func(ctx context.Context) (int, error) {
		port.FullBatch(ctx, 50, 50)
		return 50, nil
	}, time.Hour, time.Hour, log).WithMetrics(m)
	l.once(context.Background())
	l.pass = func(context.Context) (int, error) { return 3, nil }
	l.once(context.Background())

	require.Len(t, m.seen, 2)
	assert.True(t, m.seen[0].Backlog, "a full batch may leave due items")
	assert.True(t, m.seen[0].Succeeded, "every claimed item finished, so the pass counts as a success")
	assert.False(t, m.seen[1].Backlog, "the signal belongs to one pass")
}

type starts struct {
	port.NopMetrics
	name  string
	after time.Duration
}

func (s *starts) LoopStarted(name string, staleAfter time.Duration) {
	s.name, s.after = name, staleAfter
}

func TestLoopExportsItsSeriesBeforeTheFirstPass(t *testing.T) {
	log := mocks.NewMockLogger(gomock.NewController(t))
	log.EXPECT().Debug(gomock.Any(), gomock.Any()).AnyTimes()
	m := &starts{}
	ctx, cancel := context.WithCancel(context.Background())
	l := NewLoop("extraction", func(context.Context) (int, error) {
		assert.Equal(t, "extraction", m.name, "the series exist before the pass runs")
		cancel()
		return 0, nil
	}, time.Hour, time.Hour, log).WithMetrics(m).WithStaleAfter(10 * time.Minute)

	require.NoError(t, l.Run(ctx))
	assert.Equal(t, 10*time.Minute, m.after)
}

func (l *Loop) withTestJitter() *Loop {
	l.jitter = func() time.Duration { return 0 }
	return l
}

// runShutdown starts the loop with a pass that hands its context over and then runs until finish says so, and
// cancels the loop's context once the pass is in hand.
func runShutdown(t *testing.T, grace time.Duration, finish func(pctx context.Context)) (calls *atomic.Int32, pctx context.Context, cancel func(), done chan struct{}) {
	t.Helper()
	log := mocks.NewMockLogger(gomock.NewController(t))
	log.EXPECT().Debug(gomock.Any(), gomock.Any()).AnyTimes()
	log.EXPECT().Error(gomock.Any(), gomock.Any()).AnyTimes()
	calls = &atomic.Int32{}
	started := make(chan context.Context, 1)
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	l := NewLoop("stage_retry", func(p context.Context) (int, error) {
		calls.Add(1)
		started <- p
		finish(p)
		return 1, nil
	}, time.Millisecond, time.Hour, log).WithGrace(grace).withTestJitter()
	done = make(chan struct{})
	go func() {
		defer close(done)
		_ = l.Run(ctx)
	}()
	select {
	case pctx = <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("the pass did not start")
	}
	return calls, pctx, stop, done
}

func awaitDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the loop did not stop")
	}
}

func TestLoopFinishesThePassInHandOnShutdownAndClaimsNoMore(t *testing.T) {
	release := make(chan struct{})
	calls, pctx, cancel, done := runShutdown(t, time.Hour, func(context.Context) { <-release })

	cancel()
	assert.NoError(t, pctx.Err(), "the termination signal does not cancel the item in hand (§15.4 rule 8)")
	close(release)
	awaitDone(t, done)
	assert.Equal(t, int32(1), calls.Load(), "no pass starts after the signal")
}

func TestLoopCancelsThePassInHandAtTheShutdownGrace(t *testing.T) {
	_, pctx, cancel, done := runShutdown(t, time.Millisecond, func(p context.Context) { <-p.Done() })

	cancel()
	awaitDone(t, done)
	assert.ErrorIs(t, pctx.Err(), context.Canceled, "a pass still running when the grace ends is cancelled")
}

func TestEachPassIsOneRunWithItsOwnId(t *testing.T) {
	log := mocks.NewMockLogger(gomock.NewController(t))
	log.EXPECT().Debug(gomock.Any(), gomock.Any()).AnyTimes()
	var ids []string
	l := NewLoop("extraction", func(ctx context.Context) (int, error) {
		ids = append(ids, identity.RunID(ctx))
		return 0, nil
	}, time.Hour, time.Hour, log)
	l.once(context.Background())
	l.once(context.Background())

	require.Len(t, ids, 2)
	assert.NotEmpty(t, ids[0])
	assert.NotEqual(t, ids[0], ids[1], "a pass is one run (§13.6 rule 5)")
}

func TestHeldLoopClaimsNothingButKeepsTicking(t *testing.T) {
	log := mocks.NewMockLogger(gomock.NewController(t))
	log.EXPECT().Debug(gomock.Any(), gomock.Any()).AnyTimes()
	m := &runs{}
	calls := 0
	l := NewLoop("stage_retry", func(context.Context) (int, error) { calls++; return 1, nil }, time.Hour, time.Hour, log).WithMetrics(m).WithHold(true)
	l.last.Store(0)

	l.once(context.Background())
	assert.Zero(t, calls, "a held loop runs no pass, so it claims nothing")
	assert.Empty(t, m.seen, "and records no run")
	assert.NotZero(t, l.last.Load(), "but it ticks, so the liveness check keeps the pod")

	l.WithHold(false).once(context.Background())
	assert.Equal(t, 1, calls, "without the hold the pass runs")
}

func TestLoopWaitsItsIntervalPlusJitterBetweenPasses(t *testing.T) {
	log := mocks.NewMockLogger(gomock.NewController(t))
	log.EXPECT().Debug(gomock.Any(), gomock.Any()).AnyTimes()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	passes := 0
	l := NewLoop("extraction", func(context.Context) (int, error) { passes++; return 0, nil }, 15*time.Second, time.Hour, log)
	jitters := []time.Duration{2 * time.Second, 700 * time.Millisecond}
	l.jitter = func() time.Duration {
		j := jitters[0]
		jitters = jitters[1:]
		return j
	}
	var waits []time.Duration
	l.after = func(d time.Duration) <-chan time.Time {
		waits = append(waits, d)
		if len(waits) == 2 {
			cancel()
			return nil
		}
		ready := make(chan time.Time, 1)
		ready <- time.Time{}
		return ready
	}
	require.NoError(t, l.Run(ctx))
	assert.Equal(t, []time.Duration{17 * time.Second, 15*time.Second + 700*time.Millisecond}, waits)
	assert.Equal(t, 2, passes)
}

func TestDefaultJitterStaysWithinThreeSeconds(t *testing.T) {
	seen := map[time.Duration]bool{}
	for range 200 {
		j := defaultJitter()
		require.GreaterOrEqual(t, j, time.Duration(0))
		require.Less(t, j, maxJitter)
		seen[j] = true
	}
	assert.Greater(t, len(seen), 1, "the jitter varies between passes")
}

func TestLoopTicksAfterEachItem(t *testing.T) {
	log := mocks.NewMockLogger(gomock.NewController(t))
	log.EXPECT().Debug(gomock.Any(), gomock.Any()).AnyTimes()
	var l *Loop
	var during int64
	l = NewLoop("document_encryption", func(ctx context.Context) (int, error) {
		port.Tick(ctx)
		during = l.last.Load()
		return 1, nil
	}, time.Hour, time.Hour, log)
	l.last.Store(0)
	l.once(context.Background())
	assert.NotZero(t, during, "an item's tick reaches the loop before the pass ends")
}
