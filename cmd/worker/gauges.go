package main

import (
	"context"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// gaugeInterval is how often a gauge computed from database state is refreshed: one query per scrape interval of at
// most 30 seconds, through the system-role pool (§13.1 rule 4).
const gaugeInterval = 30 * time.Second

// refreshGauge runs refresh at once and then every interval until ctx ends. A failed refresh is logged and leaves the
// gauge at its last value.
func refreshGauge(name string, interval time.Duration, refresh func(context.Context) error, log port.Logger) func(context.Context) error {
	return func(ctx context.Context) error {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			if err := refresh(ctx); err != nil && ctx.Err() == nil {
				log.Error("gauge refresh failed", map[string]any{"gauge": name, "error": err.Error()})
			}
			select {
			case <-ctx.Done():
				return nil
			case <-t.C:
			}
		}
	}
}
