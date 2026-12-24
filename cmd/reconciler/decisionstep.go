package main

import (
	"context"
	"errors"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/engine"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/storage"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/token"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/valkey"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// stepsLease is the run's deadline, so a decision is attempted once a minute (§7.4.9 step 8).
const stepsLease = 50 * time.Second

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
	tx := postgres.NewTransactor(pool)
	// The engine applies a completion after it answers, so both passes read the task back through the runner (§16.2.1).
	writes := write.NewRunner(tx, pgidem.NewStore())
	svc := svcauth.New(svcauth.Deps{
		Tx: tx, Store: store, Reads: store, Tenders: svclc.NewLockGate(lcStore), Engine: client, Steps: client,
		Evidence: evidence, Outbox: postgres.NewOutbox(), Writes: writes,
		Failures: svclc.NewRecorder(lcStore, evidence, "decision_step"), Log: log,
	})
	decisions := svcseal.NewDecisions(svcseal.DecisionDeps{
		Tx: tx, Store: pgseal.NewStore(pool), Tenders: svclc.NewLockGate(lcStore), Engine: client, Steps: client,
		Failures: svclc.NewRecorder(lcStore, evidence, "decision_step"), Writes: writes,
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

// connectorRecords seals the Submission records of the connector send steps that the inbox handler left in an idempotency
// row (§7.4.17 steps 7 to 9).
func connectorRecords(ctx context.Context, cfg *config.Config, pool *pgcommon.Pool, m port.Metrics, log port.Logger) (*svcseal.ConnectorRecords, error) {
	sealing, err := storage.Sealing(config.OSSource(), log)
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
	crypto, err := storage.Encryption(cfg, m, lcStore)
	if err != nil {
		return nil, err
	}
	tok := cfg.Peers["TOKEN_SERVICE"]
	authStore := pgauth.NewStore(pool)
	deps := svcseal.SubmissionDeps{
		Tx: tx, Store: pgseal.NewStore(pool), Tenders: svclc.NewLockGate(lcStore), Sealer: sealing.Records, RecordKeys: crypto, Sealed: sealed,
		Authoring: svcauth.New(svcauth.Deps{Tx: tx, Store: authStore, Reads: authStore}),
		Evidence:  evidence, Outbox: postgres.NewOutbox(), LockYears: int(cfg.Rules.ArtifactLockYears), Metrics: m, Log: log,
	}
	if config.DeployedPhase >= 2 {
		deps.Partners = svccomm.NewPartners(svccomm.PartnerDeps{
			Tx: tx, Store: pgcomm.NewStore(pool), Tenders: svclc.NewLockGate(lcStore), Crypto: crypto, Evidence: evidence,
			Writes: write.NewRunner(tx, pgidem.NewStore()),
		})
	}
	submissions := svcseal.NewSubmissions(deps)
	return svcseal.NewConnectorRecords(svcseal.ConnectorRecordsDeps{
		Tx: tx, Claims: pgidem.NewClaims(pool), Idem: pgidem.NewStore(), Crypto: crypto, Submissions: submissions,
		Principals: token.New(peer.New("token-service", tok.BaseURL, nil, peer.WithMetrics(m)), cache, tok.Timeout("")).WithMetrics(m),
		Failures:   svclc.NewRecorder(lcStore, evidence, "decision_step"),
	}), nil
}
