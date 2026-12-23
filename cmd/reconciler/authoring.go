package main

import (
	"context"
	"errors"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/engine"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/rendering"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/storage"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/generation"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/valkey"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	alignmentBatch = 500
	alignmentLease = time.Hour
	runsLease      = 4 * time.Minute
	runsInterval   = 5 * time.Minute
	// stepsLease is the run's deadline, so a decision is attempted once a minute (§7.4.9 step 8).
	stepsLease = 50 * time.Second
)

// authoringAlignment aligns the Deliverables whose instance's live step is earlier than their state (§7.3.26 item 7).
func authoringAlignment(ctx context.Context, cfg *config.Config, m port.Metrics, log port.Logger) (int, error) {
	pool, err := postgres.Open(ctx, loopSpec(cfg), cfg.Database, log)
	if err != nil {
		return 0, err
	}
	defer func() { _ = pool.DrainAndClose(context.Background()) }()
	store, lcStore, evidence := pgauth.NewStore(pool), pglc.NewStore(pool), pgevidence.NewLog().WithMetrics(m)
	svc := svcauth.New(svcauth.Deps{
		Tx: postgres.NewTransactor(pool), Store: store, Reads: store, Tenders: svclc.NewLockGate(lcStore), Engine: engine.Client(cfg, m),
		Evidence: evidence, Outbox: postgres.NewOutbox(), Failures: svclc.NewRecorder(lcStore, evidence, "authoring_alignment"),
		Artifacts: svcseal.NewArtifacts(pgseal.NewStore(pool), nil, nil, evidence),
	})
	batch := int(cfg.Database.ReconcilerBatch)
	if batch <= 0 {
		batch = alignmentBatch
	}
	n, err := svc.AlignmentPass(ctx, batch, alignmentLease)
	log.Info("authoring alignment finished", map[string]any{"cronjob": "authoring_alignment", "aligned": n})
	return n, err
}

// authoringRuns repeats unanswered run starts, reads quiet runs, releases ready outlines automatically and cancels
// the runs of closed Tenders and abandoned Deliverables, and replays the unapplied steps (§7.3.26 items 3 to 6 and 8).
func authoringRuns(ctx context.Context, cfg *config.Config, m port.Metrics, log port.Logger) (int, error) {
	pool, err := postgres.Open(ctx, loopSpec(cfg), cfg.Database, log)
	if err != nil {
		return 0, err
	}
	defer func() { _ = pool.DrainAndClose(context.Background()) }()
	password, err := cfg.Cache.PasswordFile.Read()
	if err != nil {
		return 0, err
	}
	cache := valkey.New(valkey.Dial(cfg.Cache.Addr, password), cfg.Cache.Timeout)
	objects, err := storage.Objects(ctx, cfg)
	if err != nil {
		return 0, err
	}
	store, lcStore, evidence := pgauth.NewStore(pool), pglc.NewStore(pool), pgevidence.NewLog().WithMetrics(m)
	gen, tx, steps := cfg.Peers["LLM_GENERATION"], postgres.NewTransactor(pool), engine.Client(cfg, m)
	crypto, err := storage.Encryption(cfg, m, lcStore)
	if err != nil {
		return 0, err
	}
	svc := svcauth.New(svcauth.Deps{
		Tx: tx, Store: store, Reads: store, Tenders: svclc.NewLockGate(lcStore), Evidence: evidence,
		Outbox: postgres.NewOutbox(), Cache: cache, Log: log,
		Generation: generation.New(peer.New("llm-generation", gen.BaseURL, nil, peer.WithMetrics(m)), gen.Timeout("START"), gen.Timeout("READ")),
		// The replay of an unapplied step (§7.3.26 item 8) reads the task as its actor and runs the step's transaction again.
		Engine: steps, Steps: steps, FailureStore: lcStore, Writes: write.NewRunner(tx, pgidem.NewStore()), Objects: objects, Crypto: crypto,
		Artifacts: svcseal.NewArtifacts(pgseal.NewStore(pool), objects, crypto, evidence).WithTemplates(rendering.Templates(cfg, pool, cache, m)),
	})
	batch := int(cfg.Database.ReconcilerBatch)
	if batch <= 0 {
		batch = alignmentBatch
	}
	failed := 0
	n, err := svc.RunsPass(ctx, svcauth.RunsConfig{
		Batch: batch, Lease: runsLease, Interval: runsInterval, StartWindow: cfg.Rules.AutomationStartWindow,
		QuietBound: cfg.Rules.AutomationQuietBound, OnQuiet: m.AutomationRunsQuiet, OnReplayFailed: func(records int) { failed = records },
	})
	log.Info("authoring runs finished", map[string]any{"cronjob": "authoring_runs", "changed": n, "replay_failed": failed})
	return n, err
}

// decisionStep repeats the participation task completions whose answer committed but whose completion was not
// confirmed (§7.3.29 step 13), the step completions of sealed decisions (§7.4.9 step 8) and the Submission records of
// connector send steps (§7.4.17).
func decisionStep(ctx context.Context, cfg *config.Config, m port.Metrics, log port.Logger) (int, error) {
	pool, err := postgres.Open(ctx, loopSpec(cfg), cfg.Database, log)
	if err != nil {
		return 0, err
	}
	defer func() { _ = pool.DrainAndClose(context.Background()) }()
	store, lcStore, evidence := pgauth.NewStore(pool), pglc.NewStore(pool), pgevidence.NewLog().WithMetrics(m)
	client := engine.Client(cfg, m)
	svc := svcauth.New(svcauth.Deps{
		Tx: postgres.NewTransactor(pool), Store: store, Reads: store, Tenders: svclc.NewLockGate(lcStore), Engine: client, Steps: client,
		Evidence: evidence, Outbox: postgres.NewOutbox(),
		Failures: svclc.NewRecorder(lcStore, evidence, "decision_step"), Log: log,
	})
	decisions := svcseal.NewDecisions(svcseal.DecisionDeps{
		Tx: postgres.NewTransactor(pool), Store: pgseal.NewStore(pool), Tenders: svclc.NewLockGate(lcStore), Engine: client, Steps: client,
		Failures: svclc.NewRecorder(lcStore, evidence, "decision_step"),
	})
	batch := int(cfg.Database.ReconcilerBatch)
	if batch <= 0 {
		batch = alignmentBatch
	}
	connectors, cerr := connectorRecords(ctx, cfg, pool, m, log)
	questions, qerr := svc.ParticipationStepsPass(ctx, batch, stepsLease)
	completed, derr := decisions.StepsPass(ctx, batch, stepsLease)
	recorded := 0
	if cerr == nil {
		recorded, cerr = connectors.Pass(ctx, batch, stepsLease)
	}
	log.Info("decision step finished", map[string]any{"cronjob": "decision_step", "completed": questions, "decisions": completed, "connector_records": recorded})
	return questions + completed + recorded, errors.Join(qerr, derr, cerr)
}

// projectionWindow is how far back the hourly authoring_projection reads. No time of the last success is stored, so it
// covers a day of failed runs and the one-hour overlap (§7.3.26 item 1).
const projectionWindow = 25 * time.Hour

func authoringProjection(ctx context.Context, cfg *config.Config, _ port.Metrics, log port.Logger) (int, error) {
	since := time.Now().Add(-projectionWindow)
	return projection(ctx, cfg, log, "authoring_projection", &since, true)
}

func authoringProjectionFull(ctx context.Context, cfg *config.Config, _ port.Metrics, log port.Logger) (int, error) {
	return projection(ctx, cfg, log, "authoring_projection_full", nil, true)
}

func projectionRebuild(ctx context.Context, cfg *config.Config, _ port.Metrics, log port.Logger) (int, error) {
	return projection(ctx, cfg, log, "projection_rebuild", nil, false)
}

// projection re-creates the content version and review outcome rows their entries name, or with repair false only
// compares them, and logs what it found (§7.3.26 items 1, 2 and 9).
func projection(ctx context.Context, cfg *config.Config, log port.Logger, job string, since *time.Time, repair bool) (int, error) {
	pool, err := postgres.Open(ctx, loopSpec(cfg), cfg.Database, log)
	if err != nil {
		return 0, err
	}
	defer func() { _ = pool.DrainAndClose(context.Background()) }()
	objects, err := storage.Objects(ctx, cfg)
	if err != nil {
		return 0, err
	}
	store := pgauth.NewStore(pool)
	svc := svcauth.New(svcauth.Deps{Tx: postgres.NewTransactor(pool), Store: store, Reads: store, Objects: objects})
	batch := int(cfg.Database.ReconcilerBatch)
	if batch <= 0 {
		batch = alignmentBatch
	}
	r, err := svc.ProjectionPass(ctx, since, batch, repair)
	fields := map[string]any{
		"cronjob": job, "chains": r.Chains, "inserted": r.Inserted, "absent": r.Absent, "differing": r.Differing,
		"missing_objects": r.MissingObjects, "failed": r.Failed,
	}
	if r.Absent+r.Differing+r.MissingObjects+r.Failed > 0 {
		log.Warn("projection found differences", fields)
	} else {
		log.Info("projection finished", fields)
	}
	return r.Inserted + r.Absent + r.Differing, err
}
