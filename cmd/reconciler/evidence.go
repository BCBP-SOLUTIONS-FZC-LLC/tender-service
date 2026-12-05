package main

import (
	"context"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/storage"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svcevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/evidence"
)

const (
	// verificationInterval is the daily run's schedule when the CronJob names none, and verificationOverlap the
	// margin that covers a late start (§15.2). A run keeps no cursor outside the database (§15.1 rule 7), so the
	// chains changed since the last success are the chains changed over one interval and its overlap.
	verificationInterval = 24 * time.Hour
	verificationOverlap  = time.Hour
	evidenceBatch        = 500
	partitionMonthsAhead = 3
)

func evidenceBatchOf(cfg *config.Config) int {
	if cfg.Database.ReconcilerBatch > 0 {
		return int(cfg.Database.ReconcilerBatch)
	}
	return evidenceBatch
}

func openEvidencePool(ctx context.Context, cfg *config.Config, log port.Logger) (*pgevidence.Integrity, *postgres.Transactor, func(), error) {
	pool, err := postgres.Open(ctx, postgres.PoolSpec{
		Name: "loop", URLFile: cfg.Database.LoopURLFile, MaxConns: cfg.Database.MaxConns, Role: postgres.RoleLoop, TenantScoped: true,
	}, cfg.Database, log)
	if err != nil {
		return nil, nil, nil, err
	}
	return pgevidence.NewIntegrity(pool), postgres.NewTransactor(pool), func() { _ = pool.DrainAndClose(context.Background()) }, nil
}

// chainVerification recomputes the chains changed since the last run and records one row per chain (§3.9, §15.2).
func chainVerification(ctx context.Context, cfg *config.Config, m port.Metrics, log port.Logger) (int, error) {
	interval := cfg.Process.JobInterval
	if interval <= 0 {
		interval = verificationInterval
	}
	since := time.Now().Add(-interval - verificationOverlap)
	return verify(ctx, cfg, m, log, "chain_verification", func(job *svcevidence.Verification) (svcevidence.Report, error) {
		return job.Daily(ctx, since)
	})
}

// chainVerificationFull recomputes every chain.
func chainVerificationFull(ctx context.Context, cfg *config.Config, m port.Metrics, log port.Logger) (int, error) {
	return verify(ctx, cfg, m, log, "chain_verification_full", func(job *svcevidence.Verification) (svcevidence.Report, error) {
		return job.Full(ctx)
	})
}

func verify(ctx context.Context, cfg *config.Config, m port.Metrics, log port.Logger, name string,
	run func(*svcevidence.Verification) (svcevidence.Report, error),
) (int, error) {
	integrity, tx, closePool, err := openEvidencePool(ctx, cfg, log)
	if err != nil {
		return 0, err
	}
	defer closePool()
	report, err := run(svcevidence.NewVerification(tx, integrity, integrity, m, log, evidenceBatchOf(cfg)))
	log.Info("chain verification finished", map[string]any{"job": name, "chains": report.Chains, "broken": report.Broken})
	return report.Chains, err
}

// tenantCheckpoint anchors the hash of each tenant's chain heads with an RFC 3161 token and records it (§3.9, §15.2).
func tenantCheckpoint(ctx context.Context, cfg *config.Config, m port.Metrics, log port.Logger) (int, error) {
	anchors, err := storage.Timestamps(cfg, m)
	if err != nil {
		return 0, err
	}
	integrity, tx, closePool, err := openEvidencePool(ctx, cfg, log)
	if err != nil {
		return 0, err
	}
	defer closePool()
	n, err := svcevidence.NewCheckpoints(tx, integrity, integrity, anchors, m, log, evidenceBatchOf(cfg)).Run(ctx)
	log.Info("tenant checkpoint finished", map[string]any{"job": "tenant_checkpoint", "tenants": n})
	return n, err
}

// partitionMaintenance creates the evidence log's monthly partitions ahead of time through the security-definer
// function and reports the default partition's rows (§3.9, §15.2).
func partitionMaintenance(ctx context.Context, cfg *config.Config, m port.Metrics, log port.Logger) (int, error) {
	integrity, _, closePool, err := openEvidencePool(ctx, cfg, log)
	if err != nil {
		return 0, err
	}
	defer closePool()
	made, err := svcevidence.NewPartitions(integrity, m, log, partitionMonthsAhead).Run(ctx)
	log.Info("partition maintenance finished", map[string]any{"job": "partition_maintenance", "created": made})
	return made, err
}
