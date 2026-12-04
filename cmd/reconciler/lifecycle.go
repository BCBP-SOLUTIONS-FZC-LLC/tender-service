package main

import (
	"context"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/metrics"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

// deadline publishes the date warnings due before the next pass (§7.1.33). Handovers, Packages and securities
// belong to release phase 2.
func deadline(ctx context.Context, cfg *config.Config, _ port.Metrics, log port.Logger) (int, error) {
	pool, err := postgres.Open(ctx, postgres.PoolSpec{
		Name: "loop", URLFile: cfg.Database.LoopURLFile, MaxConns: cfg.Database.MaxConns, Role: postgres.RoleLoop, TenantScoped: true,
	}, cfg.Database, log)
	if err != nil {
		return 0, err
	}
	defer func() { _ = pool.DrainAndClose(context.Background()) }()
	lag, err := metrics.NewDeadline(gincommon.MetricsRegisterer())
	if err != nil {
		return 0, err
	}
	n, err := svclc.NewDeadlines(postgres.NewTransactor(pool), pglc.NewStore(pool), postgres.NewOutbox(), log,
		int(cfg.Database.ReconcilerBatch)).WithMetrics(lag).RunOnce(ctx)
	log.Info("deadline finished", map[string]any{"job": "deadline", "warnings": n})
	return n, err
}

// deadlineDaily proposes the lapses and the Won reviews that fell due in the last 49 hours (§7.1.32).
func deadlineDaily(ctx context.Context, cfg *config.Config, _ port.Metrics, log port.Logger) (int, error) {
	pool, err := postgres.Open(ctx, postgres.PoolSpec{
		Name: "loop", URLFile: cfg.Database.LoopURLFile, MaxConns: cfg.Database.MaxConns, Role: postgres.RoleLoop, TenantScoped: true,
	}, cfg.Database, log)
	if err != nil {
		return 0, err
	}
	defer func() { _ = pool.DrainAndClose(context.Background()) }()
	n, err := svclc.NewProposals(postgres.NewTransactor(pool), pglc.NewStore(pool), postgres.NewOutbox(), log,
		int(cfg.Database.ReconcilerBatch)).RunOnce(ctx)
	log.Info("deadline_daily finished", map[string]any{"job": "deadline_daily", "proposals": n})
	return n, err
}
