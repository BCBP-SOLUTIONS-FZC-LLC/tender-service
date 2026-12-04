package main

import (
	"context"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/engine"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
)

const (
	alignmentBatch = 500
	alignmentLease = time.Hour
)

// authoringAlignment aligns the Deliverables whose instance's live step is earlier than their state (§7.3.26 item 7).
func authoringAlignment(ctx context.Context, cfg *config.Config, m port.Metrics, log port.Logger) (int, error) {
	pool, err := postgres.Open(ctx, postgres.PoolSpec{
		Name: "loop", URLFile: cfg.Database.LoopURLFile, MaxConns: cfg.Database.MaxConns, Role: postgres.RoleLoop, TenantScoped: true,
	}, cfg.Database, log)
	if err != nil {
		return 0, err
	}
	defer func() { _ = pool.DrainAndClose(context.Background()) }()
	store, lcStore, evidence := pgauth.NewStore(pool), pglc.NewStore(pool), pgevidence.NewLog().WithMetrics(m)
	svc := svcauth.New(svcauth.Deps{
		Tx: postgres.NewTransactor(pool), Store: store, Reads: store, Tenders: svclc.NewLockGate(lcStore), Engine: engine.Client(cfg),
		Evidence: evidence, Outbox: postgres.NewOutbox(), Failures: svclc.NewRecorder(lcStore, evidence, "authoring_alignment"),
		Artifacts: svcseal.NewArtifacts(pgseal.NewStore(pool), nil, nil, evidence),
	})
	batch := int(cfg.Database.ReconcilerBatch)
	if batch <= 0 {
		batch = alignmentBatch
	}
	n, err := svc.AlignmentPass(ctx, batch, alignmentLease)
	log.Info("authoring alignment finished", map[string]any{"job": "authoring_alignment", "aligned": n})
	return n, err
}
