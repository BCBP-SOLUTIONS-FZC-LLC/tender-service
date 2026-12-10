// Package job runs the in-process loops of the worker Deployment (§15.4).
package job

import (
	"context"
	"math/rand/v2"
	"sync/atomic"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

type Pass func(ctx context.Context) (int, error)

// Loop runs one pass per interval, each bounded by the pass budget. Its last
// tick feeds the worker's liveness check (§17.2).
type Loop struct {
	name       string
	pass       Pass
	interval   time.Duration
	budget     time.Duration
	log        port.Logger
	metrics    port.Metrics
	held       bool
	tracer     *gincommon.SpanTracer
	grace      time.Duration
	staleAfter time.Duration
	last       atomic.Int64
	jitter     func() time.Duration
	after      func(time.Duration) <-chan time.Time
}

// maxJitter spreads the replicas' claims so they do not run in step (§15.4 rule 4).
const maxJitter = 3 * time.Second

func defaultJitter() time.Duration { return rand.N(maxJitter) }

func NewLoop(name string, pass Pass, interval, budget time.Duration, log port.Logger) *Loop {
	l := &Loop{name: name, pass: pass, interval: interval, budget: budget, log: log, metrics: port.NopMetrics{},
		jitter: defaultJitter, after: time.After, tracer: gincommon.NewSpanTracer("tender-service/loop")}
	l.last.Store(time.Now().UnixNano())
	return l
}

func (l *Loop) WithMetrics(m port.Metrics) *Loop {
	l.metrics = m
	return l
}

// WithHold keeps the loop from claiming while the service runs under RESTORE_HOLD (§15.1 rule 10). The loop still
// ticks, so the liveness check does not restart a held pod.
func (l *Loop) WithHold(held bool) *Loop {
	l.held = held
	return l
}

// WithStaleAfter sets the success age after which the loop reads as stale (§15.2).
func (l *Loop) WithStaleAfter(d time.Duration) *Loop {
	l.staleAfter = d
	return l
}

// WithGrace lets a pass in hand run for the grace after the loop's context ends, instead of cancelling it at once
// (§15.4 rule 8). A loop with no grace cancels the pass with its context.
func (l *Loop) WithGrace(d time.Duration) *Loop {
	l.grace = d
	return l
}

func (l *Loop) Name() string { return l.name }

func (l *Loop) LastTick() time.Time { return time.Unix(0, l.last.Load()) }

func (l *Loop) Run(ctx context.Context) error {
	l.metrics.LoopStarted(l.name, l.staleAfter)
	for {
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		l.once(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-l.after(l.interval + l.jitter()):
		}
	}
}

func (l *Loop) tick() { l.last.Store(time.Now().UnixNano()) }

func (l *Loop) once(ctx context.Context) {
	if l.held {
		l.last.Store(time.Now().UnixNano())
		return
	}
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), l.budget)
	defer cancel()
	var grace atomic.Pointer[time.Timer]
	stopWatch := context.AfterFunc(ctx, func() { grace.Store(time.AfterFunc(l.grace, cancel)) })
	defer func() {
		if !stopWatch() {
			if t := grace.Load(); t != nil {
				t.Stop()
			}
		}
	}()
	pctx = identity.WithRun(pctx, uuid.NewString())
	pctx, endSpan := l.tracer.StartSpan(pctx, "loop "+l.name)
	defer endSpan()
	pctx = port.WithTick(pctx, l.tick)
	var more atomic.Bool
	pctx = port.WithBacklog(pctx, func() { more.Store(true) })
	pctx, results := port.WithItemResults(pctx)
	start := time.Now()
	n, err := l.pass(pctx)
	now := time.Now()
	l.last.Store(now.UnixNano())
	budgetEnded := pctx.Err() != nil && ctx.Err() == nil
	outcome, backlog := port.JobSuccess, budgetEnded || more.Load()
	if err != nil {
		outcome = port.JobError
	}
	// A pass returns the items it claimed, so those it reported under another result are not done.
	items := results.Counts()
	items["done"] = max(n-results.Total(), 0)
	l.metrics.JobRun(l.name, port.JobRun{
		Outcome: outcome, Items: items, Duration: now.Sub(start),
		Succeeded: err == nil && !budgetEnded, At: now, Backlog: backlog,
	})
	if err != nil && ctx.Err() == nil {
		l.log.Error("loop pass failed", map[string]any{"workload": l.name, "error": err.Error()})
		return
	}
	if n > 0 {
		l.log.Debug("loop pass", map[string]any{"workload": l.name, "items": n})
	}
}
