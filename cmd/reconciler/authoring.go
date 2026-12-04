package main

import (
	"context"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/engine"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/generation"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/valkey"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
)

const (
	alignmentBatch = 500
	alignmentLease = time.Hour
	runsLease      = 4 * time.Minute
	runsInterval   = 5 * time.Minute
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

// authoringRuns repeats unanswered run starts, reads quiet runs, releases ready outlines automatically and cancels
// the runs of closed Tenders and abandoned Deliverables (§7.3.26 items 3 to 6).
func authoringRuns(ctx context.Context, cfg *config.Config, m port.Metrics, log port.Logger) (int, error) {
	pool, err := postgres.Open(ctx, postgres.PoolSpec{
		Name: "loop", URLFile: cfg.Database.LoopURLFile, MaxConns: cfg.Database.MaxConns, Role: postgres.RoleLoop, TenantScoped: true,
	}, cfg.Database, log)
	if err != nil {
		return 0, err
	}
	defer func() { _ = pool.DrainAndClose(context.Background()) }()
	password, err := cfg.Cache.PasswordFile.Read()
	if err != nil {
		return 0, err
	}
	cache := valkey.New(valkey.Dial(cfg.Cache.Addr, password), cfg.Cache.Timeout)
	store, lcStore, evidence := pgauth.NewStore(pool), pglc.NewStore(pool), pgevidence.NewLog().WithMetrics(m)
	gen := cfg.Peers["LLM_GENERATION"]
	svc := svcauth.New(svcauth.Deps{
		Tx: postgres.NewTransactor(pool), Store: store, Reads: store, Tenders: svclc.NewLockGate(lcStore), Evidence: evidence,
		Outbox: postgres.NewOutbox(), Cache: cache,
		Generation: generation.New(peer.New("llm_generation", gen.BaseURL, nil), gen.Timeout("START"), gen.Timeout("READ")),
	})
	batch := int(cfg.Database.ReconcilerBatch)
	if batch <= 0 {
		batch = alignmentBatch
	}
	n, err := svc.RunsPass(ctx, svcauth.RunsConfig{
		Batch: batch, Lease: runsLease, Interval: runsInterval, StartWindow: cfg.Rules.AutomationStartWindow,
		QuietBound: cfg.Rules.AutomationQuietBound,
	})
	log.Info("authoring runs finished", map[string]any{"job": "authoring_runs", "changed": n})
	return n, err
}

// decisionStep repeats the participation task completions whose answer committed but whose completion was not
// confirmed (§7.3.29 step 13). The decision part of §7.4.9 arrives with the Sealing module.
func decisionStep(ctx context.Context, cfg *config.Config, m port.Metrics, log port.Logger) (int, error) {
	pool, err := postgres.Open(ctx, postgres.PoolSpec{
		Name: "loop", URLFile: cfg.Database.LoopURLFile, MaxConns: cfg.Database.MaxConns, Role: postgres.RoleLoop, TenantScoped: true,
	}, cfg.Database, log)
	if err != nil {
		return 0, err
	}
	defer func() { _ = pool.DrainAndClose(context.Background()) }()
	store, lcStore, evidence := pgauth.NewStore(pool), pglc.NewStore(pool), pgevidence.NewLog().WithMetrics(m)
	client := engine.Client(cfg)
	svc := svcauth.New(svcauth.Deps{
		Tx: postgres.NewTransactor(pool), Store: store, Reads: store, Tenders: svclc.NewLockGate(lcStore), Engine: client, Steps: client,
		Evidence: evidence, Outbox: postgres.NewOutbox(),
	})
	batch := int(cfg.Database.ReconcilerBatch)
	if batch <= 0 {
		batch = alignmentBatch
	}
	n, err := svc.ParticipationStepsPass(ctx, batch, runsLease)
	log.Info("decision step finished", map[string]any{"job": "decision_step", "completed": n})
	return n, err
}
