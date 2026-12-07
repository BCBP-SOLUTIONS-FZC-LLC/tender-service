package port

import "context"

type backlogKey struct{}

// WithBacklog carries the loop's backlog signal, which a pass raises when its claim returned a full batch, so due
// items may remain (§15.4 rule 11).
func WithBacklog(ctx context.Context, raise func()) context.Context {
	return context.WithValue(ctx, backlogKey{}, raise)
}

// Backlog tells the loop running the pass that due items may remain; outside a loop it does nothing.
func Backlog(ctx context.Context) {
	if raise, ok := ctx.Value(backlogKey{}).(func()); ok {
		raise()
	}
}

// FullBatch raises the backlog signal when a claim returned its whole batch.
func FullBatch(ctx context.Context, claimed, batch int) {
	if batch > 0 && claimed >= batch {
		Backlog(ctx)
	}
}
