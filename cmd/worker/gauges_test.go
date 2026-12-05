package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// errorLog keeps the messages a gauge refresh logs as errors.
type errorLog struct {
	nopLog
	errors []string
}

func (l *errorLog) Error(msg string, _ map[string]any) { l.errors = append(l.errors, msg) }

func TestGaugeRefreshRunsAtOnceAndEveryIntervalAndSurvivesAFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	log := &errorLog{}
	calls := 0
	run := refreshGauge("purge_oldest_due_age", time.Millisecond, func(context.Context) error {
		calls++
		if calls == 1 {
			return errors.New("database down")
		}
		if calls == 3 {
			cancel()
		}
		return nil
	}, log)

	require.NoError(t, run(ctx))
	assert.Equal(t, 3, calls, "a first refresh at once, then one per tick, and the loop outlives a failed one")
	assert.Equal(t, []string{"gauge refresh failed"}, log.errors)
}

func TestGaugeRefreshIsAtMostThirtySecondsApart(t *testing.T) {
	assert.LessOrEqual(t, gaugeInterval, 30*time.Second)
}
