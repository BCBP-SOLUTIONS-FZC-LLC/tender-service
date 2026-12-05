package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/engine"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/storage"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/metrics"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svcevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/evidence"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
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

// retentionPurge removes the Tenders whose record retention has ended, with their objects, under the retention purge
// role (§19.2). It deletes in the replica buckets as well when they are configured.
func retentionPurge(ctx context.Context, cfg *config.Config, m port.Metrics, log port.Logger) (int, error) {
	pool, err := postgres.Open(ctx, postgres.PoolSpec{
		Name: "purge", URLFile: cfg.Database.PurgeURLFile, MaxConns: cfg.Database.MaxConns, Role: postgres.RolePurge,
	}, cfg.Database, log)
	if err != nil {
		return 0, err
	}
	defer func() { _ = pool.DrainAndClose(context.Background()) }()
	objects, err := storage.Retention(ctx, cfg)
	if err != nil {
		return 0, err
	}
	job := svclc.NewRetention(postgres.NewTransactor(pool), pglc.NewStore(pool), objects, pgevidence.NewLog().WithMetrics(m),
		postgres.NewOutbox(), log, int(cfg.Database.ReconcilerBatch))
	replica, err := storage.ReplicaRetention(ctx, cfg)
	if err != nil {
		return 0, err
	}
	if replica != nil {
		job.WithReplica(replica)
	}
	n, err := job.RunOnce(ctx)
	log.Info("retention purge finished", map[string]any{"job": "retention_purge", "purged": n})
	return n, err
}

// restorePointVar names the time the restore runbook restored the database to, in RFC 3339.
const restorePointVar = "RESTORE_POINT"

// restoreReconciliation reconciles the tenants written after the restore point (§20.6). The runbook starts it once
// with RESTORE_POINT set, while RESTORE_HOLD holds the service.
func restoreReconciliation(ctx context.Context, cfg *config.Config, m port.Metrics, log port.Logger) (int, error) {
	raw := os.Getenv(restorePointVar)
	if raw == "" {
		return 0, errors.New(restorePointVar + " is required")
	}
	point, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", restorePointVar, err)
	}
	pool, err := postgres.Open(ctx, postgres.PoolSpec{
		Name: "loop", URLFile: cfg.Database.LoopURLFile, MaxConns: cfg.Database.MaxConns, Role: postgres.RoleLoop, TenantScoped: true,
	}, cfg.Database, log)
	if err != nil {
		return 0, err
	}
	defer func() { _ = pool.DrainAndClose(context.Background()) }()
	sealed, err := storage.SealedAudit(ctx, cfg)
	if err != nil {
		return 0, err
	}
	tx, store, sealingStore := postgres.NewTransactor(pool), pglc.NewStore(pool), pgseal.NewStore(pool)
	chains := svcevidence.NewVerification(tx, pgevidence.NewIntegrity(pool), pgevidence.NewIntegrity(pool), port.NopMetrics{}, log, evidenceBatchOf(cfg))
	objects := svcseal.NewRestoreObjects(svcseal.RestoreDeps{
		Tx: tx, Store: sealingStore, Submissions: sealingStore, Sealed: sealed, Listing: sealed, Keys: storage.Transit(cfg, m),
		Evidence: pgevidence.NewLog().WithMetrics(m),
	})
	reports, err := svclc.NewRestore(tx, store, store, engine.Client(cfg, m), pgevidence.NewLog().WithMetrics(m), log,
		int(cfg.Database.ReconcilerBatch)).WithChains(chains).WithSealed(objects).RunOnce(ctx, point)
	log.Info("restore reconciliation finished", map[string]any{"job": "restore_reconciliation", "tenants": len(reports)})
	return len(reports), err
}
