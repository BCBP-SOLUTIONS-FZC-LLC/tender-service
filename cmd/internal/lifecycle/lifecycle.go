// Package lifecycle runs a workload's servers and background work and stops
// them in the order LLD §17.2 rule 8 sets.
package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// DrainDelay is how long a pod keeps answering after it fails readiness, so
// the load balancer drops it before it stops accepting connections.
const DrainDelay = 5 * time.Second

// Server is one listener of the workload.
type Server struct {
	Name string
	HTTP *http.Server
}

// Process holds a workload's servers, background tasks and closers.
type Process struct {
	Log     port.Logger
	Servers []Server
	// Background runs until its context is cancelled: loops, consumers and the
	// outbox relay. Each returns when it has finished the items in hand.
	Background []func(context.Context) error
	// Closers run last, in order, such as draining the pools.
	Closers []func(context.Context) error
	// Grace bounds the drain (SHUTDOWN_GRACE).
	Grace time.Duration
	// DrainDelay overrides DrainDelay; tests set it to zero.
	DrainDelay *time.Duration

	draining atomic.Bool
}

// Draining reports whether the process has begun to stop; readiness fails
// from that moment.
func (p *Process) Draining() bool { return p.draining.Load() }

// Run starts every server and background task and blocks until stop is
// closed or one of them fails, then drains.
func (p *Process) Run(stop <-chan struct{}) error {
	bgCtx, cancelBG := context.WithCancel(context.Background())
	defer cancelBG()

	errs := make(chan error, len(p.Servers)+len(p.Background))
	for _, s := range p.Servers {
		go func(s Server) {
			p.Log.Info("server starting", map[string]any{"server": s.Name, "addr": s.HTTP.Addr})
			if err := s.HTTP.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errs <- fmt.Errorf("%s server: %w", s.Name, err)
			}
		}(s)
	}
	bgDone := make(chan struct{}, len(p.Background))
	for _, run := range p.Background {
		go func(run func(context.Context) error) {
			defer func() { bgDone <- struct{}{} }()
			if err := run(bgCtx); err != nil && !errors.Is(err, context.Canceled) {
				errs <- err
			}
		}(run)
	}

	var cause error
	select {
	case <-stop:
		p.Log.Info("termination signal received; draining", nil)
	case cause = <-errs:
		p.Log.Error("a workload component failed; stopping", map[string]any{"error": cause.Error()})
	}

	p.draining.Store(true)
	delay := DrainDelay
	if p.DrainDelay != nil {
		delay = *p.DrainDelay
	}
	if cause == nil && delay > 0 {
		time.Sleep(delay)
	}

	ctx, cancel := context.WithTimeout(context.Background(), p.Grace)
	defer cancel()
	for _, s := range p.Servers {
		if err := s.HTTP.Shutdown(ctx); err != nil {
			p.Log.Warn("server did not drain in time", map[string]any{"server": s.Name, "error": err.Error()})
		}
	}
	cancelBG()
wait:
	for range p.Background {
		select {
		case <-bgDone:
		case <-ctx.Done():
			p.Log.Warn("background work still running at the shutdown deadline", nil)
			break wait
		}
	}
	for _, c := range p.Closers {
		if err := c(ctx); err != nil {
			p.Log.Warn("close failed", map[string]any{"error": err.Error()})
		}
	}
	p.Log.Info("stopped", nil)
	return cause
}
