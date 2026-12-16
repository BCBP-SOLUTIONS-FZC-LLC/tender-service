package port

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestItemResultsCountEachResultAndKeepZeros(t *testing.T) {
	ctx, r := WithItemResults(context.Background())
	assert.Equal(t, map[string]int{ItemSkipped: 0, ItemRetry: 0, ItemTerminal: 0}, r.Counts(), "an empty run still names every result")

	ItemResult(ctx, ItemSkipped)
	ItemResult(ctx, ItemRetry)
	ItemResult(ctx, ItemRetry)
	ItemResult(ctx, "done")
	ItemResult(ctx, "")

	assert.Equal(t, map[string]int{ItemSkipped: 1, ItemRetry: 2, ItemTerminal: 0}, r.Counts(), "only the three results count")
	assert.Equal(t, 3, r.Total())
}

func TestRunOutcomeIsASuccessOnlyWhenNoItemIsLeftForALaterRun(t *testing.T) {
	outcome := func(err error, results ...string) string {
		ctx, r := WithItemResults(context.Background())
		for _, result := range results {
			ItemResult(ctx, result)
		}
		return r.Outcome(err)
	}
	assert.Equal(t, JobSuccess, outcome(nil))
	assert.Equal(t, JobSuccess, outcome(nil, ItemSkipped, ItemTerminal), "neither item is tried again")
	assert.Equal(t, JobFailure, outcome(nil, ItemSkipped, ItemRetry))
	assert.Equal(t, JobError, outcome(assert.AnError))
	assert.Equal(t, JobError, outcome(assert.AnError, ItemRetry))
}

func TestItemResultsAreSafeAcrossGoroutines(t *testing.T) {
	ctx, r := WithItemResults(context.Background())
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() { ItemResult(ctx, ItemTerminal) })
	}
	wg.Wait()
	assert.Equal(t, 50, r.Counts()[ItemTerminal])
}

func TestItemResultOutsideARunDoesNothing(t *testing.T) {
	assert.NotPanics(t, func() { ItemResult(context.Background(), ItemRetry) })
}
