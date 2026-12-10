package port

import "context"

type tickKey struct{}

// WithTick carries the loop's liveness tick, which a pass calls after each item (§15.4 rule 5).
func WithTick(ctx context.Context, tick func()) context.Context {
	return context.WithValue(ctx, tickKey{}, tick)
}

// Tick reports progress to the loop running the pass; outside a loop it does nothing.
func Tick(ctx context.Context) {
	if tick, ok := ctx.Value(tickKey{}).(func()); ok {
		tick()
	}
}
