package write

import (
	"context"
	"time"
)

// Waiter pauses for d, or returns the context's error when the context ends first. A test injects one that records the
// delay and returns at once.
type Waiter func(ctx context.Context, d time.Duration) error

// Sleep is the Waiter of a running service.
func Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

const (
	// The engine applies an accepted signal some hundred milliseconds after its 202 (§16.2.1), so a read-back waits with
	// a delay that grows from readBackFirst to readBackLongest, for readBackBound in all.
	readBackFirst   = 50 * time.Millisecond
	readBackLongest = 500 * time.Millisecond
	readBackBound   = 3 * time.Second
)

// WithWaiter sets the pause of ReadBack.
func (r *Runner) WithWaiter(w Waiter) *Runner {
	r.wait = w
	return r
}

// ReadBack runs read until it answers settled, pausing between runs, and answers false when the bound passes first. The
// engine answers 202 to a signal and applies it later, so a single read just after the answer can show the old state
// (§16.2.1). A caller makes no ReadBack inside a transaction. A read error and the context's end end the wait.
func (r *Runner) ReadBack(ctx context.Context, read func(ctx context.Context) (bool, error)) (bool, error) {
	delay := readBackFirst
	for waited := time.Duration(0); ; {
		settled, err := read(ctx)
		if err != nil || settled {
			return settled && err == nil, err
		}
		if waited >= readBackBound {
			return false, nil
		}
		pause := min(delay, readBackBound-waited)
		if err := r.wait(ctx, pause); err != nil {
			return false, err
		}
		waited += pause
		delay = min(delay*2, readBackLongest)
	}
}
