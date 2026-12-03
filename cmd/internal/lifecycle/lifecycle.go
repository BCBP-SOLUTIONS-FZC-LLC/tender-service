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

const DrainDelay = 5 * time.Second

type Server struct {
	Name string
	HTTP *http.Server
}

type Process struct {
	Log        port.Logger
	Servers    []Server
	Background []func(context.Context) error
	Closers    []func(context.Context) error
	Grace      time.Duration
	DrainDelay *time.Duration

	draining atomic.Bool
}

func (p *Process) Draining() bool { return p.draining.Load() }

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
