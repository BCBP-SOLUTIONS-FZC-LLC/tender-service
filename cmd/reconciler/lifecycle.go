package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/engine"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/extraction"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/storage"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/auditlog"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/metrics"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/tenderacl"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/valkey"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svcevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/evidence"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
)

// deadline publishes the date warnings, expires held mail and runs the Package and security passes (§7.1.33).
func deadline(ctx context.Context, cfg *config.Config, m port.Metrics, log port.Logger) (int, error) {
	pool, err := postgres.Open(ctx, loopSpec(cfg), cfg.Database, log)
	if err != nil {
		return 0, err
	}
	defer func() { _ = pool.DrainAndClose(context.Background()) }()
	lag, err := metrics.NewDeadline(gincommon.MetricsRegisterer())
	if err != nil {
		return 0, err
	}
	tx, store := postgres.NewTransactor(pool), pglc.NewStore(pool)
	docStore, evidenceLog := pgdoc.NewStore(pool), pgevidence.NewLog().WithMetrics(m)
	docs := svcdoc.New(svcdoc.Config{}, nil, docStore, nil, nil, evidenceLog, postgres.NewOutbox(), nil).WithMetrics(m)
	handovers := svcdoc.NewHandovers(docs, store, docStore, nil, nil, nil).WithExpiry(store, tx)
	n, err := svclc.NewDeadlines(tx, store, postgres.NewOutbox(), log, int(cfg.Database.ReconcilerBatch)).
		WithMetrics(lag).WithHandovers(handovers).RunOnce(ctx)
	log.Info("deadline finished", map[string]any{"cronjob": "deadline", "warnings_and_expiries": n})
	if config.DeployedPhase < 2 {
		return n, err
	}
	p, perr := runPackageDeadlines(ctx, cfg, pool, m, log)
	s, serr := runSecurityDeadlines(ctx, cfg, pool, m, log)
	return n + p + s, errors.Join(err, perr, serr)
}

// deadlineDaily proposes the lapses and the Won reviews that fell due in the last 49 hours (§7.1.32).
func deadlineDaily(ctx context.Context, cfg *config.Config, _ port.Metrics, log port.Logger) (int, error) {
	pool, err := postgres.Open(ctx, loopSpec(cfg), cfg.Database, log)
	if err != nil {
		return 0, err
	}
	defer func() { _ = pool.DrainAndClose(context.Background()) }()
	n, err := svclc.NewProposals(postgres.NewTransactor(pool), pglc.NewStore(pool), postgres.NewOutbox(), log,
		int(cfg.Database.ReconcilerBatch)).RunOnce(ctx)
	log.Info("deadline_daily finished", map[string]any{"cronjob": "deadline_daily", "proposals": n})
	return n, err
}

// retentionPurge removes the Tenders whose record retention has ended, with their objects, under the retention purge
// role (§19.2). It deletes in the replica buckets as well when they are configured.
func retentionPurge(ctx context.Context, cfg *config.Config, m port.Metrics, log port.Logger) (int, error) {
	pool, err := postgres.Open(ctx, purgeSpec(cfg), cfg.Database, log)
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
	log.Info("retention purge finished", map[string]any{"cronjob": "retention_purge", "purged": n})
	return n, err
}

const (
	// restorePointVar names the time the restore runbook restored the database to, in RFC 3339.
	restorePointVar = "RESTORE_POINT"
	// auditLogVar is the Audit Log address, which only this job requires (§20.6 rule 3).
	auditLogVar = "AUDIT_LOG_BASE_URL"
)

// restoreReconciliation reconciles the tenants written after the restore point (§20.6). The runbook starts it once
// with RESTORE_POINT set, while RESTORE_HOLD holds the service. It stops at start without the Audit Log address.
func restoreReconciliation(ctx context.Context, cfg *config.Config, m port.Metrics, log port.Logger) (int, error) {
	raw := os.Getenv(restorePointVar)
	if raw == "" {
		return 0, errors.New(restorePointVar + " is required")
	}
	point, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", restorePointVar, err)
	}
	auditPeer := cfg.Peers["AUDIT_LOG"]
	if auditPeer.BaseURL == "" {
		return 0, errors.New(auditLogVar + " is required")
	}
	pool, err := postgres.Open(ctx, loopSpec(cfg), cfg.Database, log)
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
	crypto, err := storage.Encryption(cfg, m, store)
	if err != nil {
		return 0, err
	}
	audit := auditlog.New(peer.New("audit-log", auditPeer.BaseURL, nil, peer.WithMetrics(m)), auditPeer.Timeout(""))
	objects := svcseal.NewRestoreObjects(svcseal.RestoreDeps{
		Tx: tx, Store: sealingStore, Submissions: sealingStore, Sealed: sealed, Listing: sealed, RecordKeys: crypto,
		Evidence: pgevidence.NewLog().WithMetrics(m), Audit: audit, Metrics: m,
	})
	outcomes := svccomm.NewOutcomes(svccomm.OutcomeDeps{
		Store: pgcomm.NewStore(pool), Evidence: pgevidence.NewLog().WithMetrics(m), Outbox: postgres.NewOutbox(),
	})
	scans, err := restoreScans(ctx, cfg, pool, crypto, m, log)
	if err != nil {
		return 0, err
	}
	reports, err := svclc.NewRestore(tx, store, store, engine.Client(cfg, m), pgevidence.NewLog().WithMetrics(m), log,
		int(cfg.Database.ReconcilerBatch)).WithChains(chains).WithSealed(objects).WithScans(scans).
		WithAuditLog(audit, store, postgres.NewOutbox(), outcomes).RunOnce(ctx, point)
	log.Info("restore reconciliation finished", map[string]any{"cronjob": "restore_reconciliation", "tenants": len(reports)})
	return len(reports), err
}

// restoreScans brings the scan states of the restored files back to what their objects prove (§20.6 row Scan states).
// A file it quarantines is recorded as the scan job records one, so it is built as the worker builds that job.
func restoreScans(ctx context.Context, cfg *config.Config, pool *pgcommon.Pool, crypto port.Encrypter, m port.Metrics,
	log port.Logger,
) (*svcdoc.RestoreScans, error) {
	objects, err := storage.Objects(ctx, cfg)
	if err != nil {
		return nil, err
	}
	sealed, err := storage.Sealed(ctx, cfg)
	if err != nil {
		return nil, err
	}
	password, err := cfg.Cache.PasswordFile.Read()
	if err != nil {
		return nil, err
	}
	cache := valkey.New(valkey.Dial(cfg.Cache.Addr, password), cfg.Cache.Timeout)
	tx, lcStore, evidence := postgres.NewTransactor(pool), pglc.NewStore(pool), pgevidence.NewLog().WithMetrics(m)
	gate, authStore, docs := svclc.NewLockGate(lcStore), pgauth.NewStore(pool), pgdoc.NewStore(pool)
	artifacts := svcseal.NewArtifacts(pgseal.NewStore(pool), nil, nil, evidence).WithApprovals(sealed, pgidem.NewStore())
	acl := cfg.Peers["TENDER_ACL"]
	authoring := svcauth.New(svcauth.Deps{
		Tx: tx, Store: authStore, Reads: authStore, Tenders: gate, Engine: engine.Client(cfg, m), Evidence: evidence,
		Outbox: postgres.NewOutbox(), Cache: cache, Crypto: crypto, Profiles: extraction.Profiles(cfg, cache, m),
		Artifacts: artifacts, ArtifactSeals: artifacts,
		Grants: tenderacl.New(peer.New("tender-acl", acl.BaseURL, nil, peer.WithMetrics(m)), acl.Timeout("CHECK"), acl.Timeout("LIST"), acl.Timeout("WRITE")),
	})
	verdicts := svcdoc.NewScanVerdicts(tx, docs, gate, evidence, postgres.NewOutbox(), m, log, int(cfg.Rules.ScanMaxAttempts)).
		WithAuthoring(authoring).WithFiles(docs.Files(), authoring)
	return svcdoc.NewRestoreScans(verdicts, docs, docs.Files(), docs.Files(), objects), nil
}
