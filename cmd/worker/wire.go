package main

import (
	"context"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/engine"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/extraction"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/storage"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/consumer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/job"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/generation"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

func loops(ctx context.Context, cfg *config.Config, pool *pgcommon.Pool, cache port.Cache, m port.Metrics, log port.Logger) ([]*job.Loop, error) {
	r := cfg.Rules
	retry := engine.StageRetry(cfg, pool, m, log)
	objects, err := storage.Objects(ctx, cfg)
	if err != nil {
		return nil, err
	}
	lcStore := pglc.NewStore(pool)
	encryption := svcdoc.NewEncryption(svcdoc.EncryptionConfig{
		Batch: int(r.EncryptionBatch), Lease: r.EncryptionLease,
		Policy: lifecycle.RetryPolicy{Base: r.EngineRetryBase, Cap: r.EngineRetryCap, Jitter: r.EngineRetryJitter, MaxTries: int(r.EngineRetryMaxAttempts)},
	}, postgres.NewTransactor(pool), pgdoc.NewStore(pool), svclc.NewLockGate(lcStore), objects, storage.Transit(cfg),
		postgres.NewOutbox(), svclc.NewRecorder(lcStore, pgevidence.NewLog().WithMetrics(m), "document_encryption"), log).WithMetrics(m)
	extractions := extraction.Service(cfg, pool, cache, svclc.NewLockGate(lcStore), m, log)
	return []*job.Loop{
		job.NewLoop("stage_retry", retry.RunOnce, r.LoopInterval, r.LoopPassBudget, log).WithMetrics(m),
		job.NewLoop("document_encryption", encryption.RunOnce, r.LoopInterval, r.LoopPassBudget, log).WithMetrics(m),
		job.NewLoop("extraction", extractions.RunOnce, r.LoopInterval, r.LoopPassBudget, log).WithMetrics(m),
	}, nil
}

// moduleEventHandlers builds the modules' inbound handlers; their stores write through the inbox transaction.
func moduleEventHandlers(cfg *config.Config, pool *pgcommon.Pool, cache port.Cache, m port.Metrics, log port.Logger) moduleHandlers {
	lcStore := pglc.NewStore(pool)
	trigger := svclc.NewExtractionTrigger(lcStore, extraction.Entitlements(cfg, cache), cfg.Rules.ExtractionCoalesceWindow)
	ingest := svcdoc.NewIngestEvents(svclc.NewLockGate(lcStore), pgdoc.NewStore(pool), pgevidence.NewLog().WithMetrics(m),
		postgres.NewOutbox(), trigger, m, log)
	gen := cfg.Peers["LLM_GENERATION"]
	completions := svcdoc.NewCompletions(svcdoc.CompletionDeps{
		Tx: postgres.NewTransactor(pool), Tenders: svclc.NewLockGate(lcStore), Dates: svclc.NewDates(lcStore, postgres.NewOutbox()),
		Keys:     pgdoc.NewStore(pool),
		Reader:   generation.New(peer.New("llm_generation", gen.BaseURL, nil), gen.Timeout("START"), gen.Timeout("READ")),
		Profiles: extraction.Profiles(cfg, cache), Crypto: storage.Transit(cfg), Evidence: pgevidence.NewLog().WithMetrics(m),
		Outbox: postgres.NewOutbox(), Metrics: m, Log: log,
	})
	workflow := svclc.NewWorkflowEvents(lcStore, lcStore, pgevidence.NewLog().WithMetrics(m), m, log)
	return moduleHandlers{
		"wf_workflow":    consumer.WorkflowHandlers(workflow),
		"membership":     consumer.MembershipHandlers(),
		"llm_document":   consumer.IngestHandlers(ingest),
		"llm_generation": consumer.CompletionHandlers(completions),
	}
}
