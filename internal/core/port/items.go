package port

import (
	"context"
	"sync/atomic"
)

// Item results of a job run besides done (§13.5).
const (
	ItemSkipped  = "skipped"
	ItemRetry    = "retry"
	ItemTerminal = "terminal"
)

// ItemResults counts the items of one job run that did not finish as done.
type ItemResults struct {
	skipped, retry, terminal atomic.Int64
}

type itemsKey struct{}

// WithItemResults carries the run's item counts, which a job reports into with ItemResult.
func WithItemResults(ctx context.Context) (context.Context, *ItemResults) {
	r := &ItemResults{}
	return context.WithValue(ctx, itemsKey{}, r), r
}

// ItemResult reports an item's result, skipped, retry or terminal, to the run that holds the job; outside a run it
// does nothing.
func ItemResult(ctx context.Context, result string) {
	r, ok := ctx.Value(itemsKey{}).(*ItemResults)
	if !ok {
		return
	}
	switch result {
	case ItemSkipped:
		r.skipped.Add(1)
	case ItemRetry:
		r.retry.Add(1)
	case ItemTerminal:
		r.terminal.Add(1)
	}
}

// Counts gives the items of each result, zero included, so a gauge of the latest run resets.
func (r *ItemResults) Counts() map[string]int {
	return map[string]int{ItemSkipped: int(r.skipped.Load()), ItemRetry: int(r.retry.Load()), ItemTerminal: int(r.terminal.Load())}
}

// Outcome is the run's outcome: an error when the run itself failed, a failure when it left an item for a later run,
// else a success. Only a success moves the last-success time, so items that keep failing make the job stale (§13.5).
func (r *ItemResults) Outcome(err error) string {
	if err != nil {
		return JobError
	}
	if r.retry.Load() > 0 {
		return JobFailure
	}
	return JobSuccess
}

// Total is the items counted under any result.
func (r *ItemResults) Total() int {
	return int(r.skipped.Load() + r.retry.Load() + r.terminal.Load())
}
