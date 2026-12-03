// Package job runs the in-process loops of the worker Deployment (§15.4).
package job

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

type Pass func(ctx context.Context) (int, error)

// Loop runs one pass per interval, each bounded by the pass budget. Its last
// tick feeds the worker's liveness check (§17.2).
type Loop struct {
	name     string
	pass     Pass
	interval time.Duration
	budget   time.Duration
	log      port.Logger
	last     atomic.Int64
}

func NewLoop(name string, pass Pass, interval, budget time.Duration, log port.Logger) *Loop {
	l := &Loop{name: name, pass: pass, interval: interval, budget: budget, log: log}
	l.last.Store(time.Now().UnixNano())
	return l
}

func (l *Loop) Name() string { return l.name }

func (l *Loop) LastTick() time.Time { return time.Unix(0, l.last.Load()) }

func (l *Loop) Run(ctx context.Context) error {
	t := time.NewTicker(l.interval)
	defer t.Stop()
	for {
		l.once(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

func (l *Loop) once(ctx context.Context) {
	pctx, cancel := context.WithTimeout(ctx, l.budget)
	defer cancel()
	n, err := l.pass(pctx)
	l.last.Store(time.Now().UnixNano())
	if err != nil && ctx.Err() == nil {
		l.log.Error("loop pass failed", map[string]any{"job": l.name, "error": err.Error()})
		return
	}
	if n > 0 {
		l.log.Debug("loop pass", map[string]any{"job": l.name, "items": n})
	}
}
