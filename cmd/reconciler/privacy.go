package main

import (
	"context"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/storage"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/metrics"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/tenderacl"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

// erasure applies the pending erasure requests (§19.4). It runs under the retention purge role, the one role the
// append-only and freeze triggers let change an immutable row.
func erasure(ctx context.Context, cfg *config.Config, m port.Metrics, log port.Logger) (int, error) {
	pool, err := postgres.Open(ctx, purgeSpec(cfg), cfg.Database, log)
	if err != nil {
		return 0, err
	}
	defer func() { _ = pool.DrainAndClose(context.Background()) }()
	objects, err := storage.Objects(ctx, cfg)
	if err != nil {
		return 0, err
	}
	backlog, err := metrics.NewErasureBacklog(gincommon.MetricsRegisterer())
	if err != nil {
		return 0, err
	}
	crypto, err := storage.Encryption(cfg, m, pglc.NewStore(pool))
	if err != nil {
		return 0, err
	}
	tx, evidenceLog, outbox := postgres.NewTransactor(pool), pgevidence.NewLog().WithMetrics(m), postgres.NewOutbox()
	n, err := svclc.NewErasure(svclc.ErasureDeps{
		Tx: tx, Store: pglc.NewStore(pool), Partners: pgcomm.NewStore(pool), Handovers: pglc.NewStore(pool), Crypto: crypto, Evidence: evidenceLog, Outbox: outbox,
		Versions: svcdoc.NewErasure(tx, pgdoc.NewStore(pool), objects, evidenceLog, outbox), Log: log, Requests: int(cfg.Database.ReconcilerBatch),
		Metrics: backlog,
	}).RunOnce(ctx)
	log.Info("erasure finished", map[string]any{"cronjob": "erasure", "completed": n})
	return n, err
}

// subjectAccess builds the exports of the pending subject access requests and removes the expired ones (§19.5). It runs
// under the loop role, which reads the evidence log (§15.2).
func subjectAccess(ctx context.Context, cfg *config.Config, m port.Metrics, log port.Logger) (int, error) {
	pool, err := postgres.Open(ctx, loopSpec(cfg), cfg.Database, log)
	if err != nil {
		return 0, err
	}
	defer func() { _ = pool.DrainAndClose(context.Background()) }()
	objects, err := storage.Objects(ctx, cfg)
	if err != nil {
		return 0, err
	}
	removal, err := storage.Retention(ctx, cfg)
	if err != nil {
		return 0, err
	}
	acl := cfg.Peers["TENDER_ACL"]
	crypto, err := storage.Encryption(cfg, m, pglc.NewStore(pool))
	if err != nil {
		return 0, err
	}
	n, err := svclc.NewSubjectAccess(svclc.SubjectAccessDeps{
		Tx: postgres.NewTransactor(pool), Store: pglc.NewStore(pool), Crypto: crypto, RecordKeys: crypto, Objects: objects, Removal: removal,
		Grants:   tenderacl.New(peer.New("tender-acl", acl.BaseURL, nil, peer.WithMetrics(m)), acl.Timeout("CHECK"), acl.Timeout("LIST"), acl.Timeout("WRITE")),
		Evidence: pgevidence.NewLog().WithMetrics(m), Log: log, Requests: int(cfg.Database.ReconcilerBatch), Days: int(cfg.Rules.SubjectAccessExportDays),
	}).RunOnce(ctx)
	log.Info("subject access finished", map[string]any{"cronjob": "subject_access", "completed": n})
	return n, err
}
