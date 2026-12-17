package write

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recorder is a Waiter that records each delay and never sleeps.
type recorder struct{ delays []time.Duration }

func (r *recorder) wait(_ context.Context, d time.Duration) error {
	r.delays = append(r.delays, d)
	return nil
}

func (r *recorder) total() time.Duration {
	var sum time.Duration
	for _, d := range r.delays {
		sum += d
	}
	return sum
}

func TestReadBackSettlesAtOnce(t *testing.T) {
	rec := &recorder{}
	r, _ := runner(t)
	r.WithWaiter(rec.wait)
	reads := 0
	settled, err := r.ReadBack(context.Background(), func(context.Context) (bool, error) { reads++; return true, nil })
	require.NoError(t, err)
	assert.True(t, settled)
	assert.Equal(t, 1, reads)
	assert.Empty(t, rec.delays)
}

func TestReadBackWaitsWithGrowingDelays(t *testing.T) {
	rec := &recorder{}
	r, _ := runner(t)
	r.WithWaiter(rec.wait)
	reads := 0
	settled, err := r.ReadBack(context.Background(), func(context.Context) (bool, error) { reads++; return reads == 6, nil })
	require.NoError(t, err)
	assert.True(t, settled)
	assert.Equal(t, []time.Duration{50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond, 500 * time.Millisecond}, rec.delays)
}

func TestReadBackStopsAtTheBound(t *testing.T) {
	rec := &recorder{}
	r, _ := runner(t)
	r.WithWaiter(rec.wait)
	reads := 0
	settled, err := r.ReadBack(context.Background(), func(context.Context) (bool, error) { reads++; return false, nil })
	require.NoError(t, err)
	assert.False(t, settled)
	assert.Equal(t, 3*time.Second, rec.total())
	assert.Equal(t, len(rec.delays)+1, reads, "the last read follows the last wait")
	assert.LessOrEqual(t, rec.delays[len(rec.delays)-1], 500*time.Millisecond)
}

func TestReadBackReturnsAReadError(t *testing.T) {
	rec := &recorder{}
	r, _ := runner(t)
	r.WithWaiter(rec.wait)
	boom := errors.New("boom")
	reads := 0
	settled, err := r.ReadBack(context.Background(), func(context.Context) (bool, error) {
		reads++
		if reads == 3 {
			return false, boom
		}
		return false, nil
	})
	assert.ErrorIs(t, err, boom)
	assert.False(t, settled)
	assert.Len(t, rec.delays, 2)
}

func TestReadBackReturnsTheWaitersError(t *testing.T) {
	r, _ := runner(t)
	r.WithWaiter(func(context.Context, time.Duration) error { return context.DeadlineExceeded })
	settled, err := r.ReadBack(context.Background(), func(context.Context) (bool, error) { return false, nil })
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.False(t, settled)
}

func TestSleep(t *testing.T) {
	require.NoError(t, Sleep(context.Background(), time.Nanosecond))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.ErrorIs(t, Sleep(ctx, time.Hour), context.Canceled)
}
