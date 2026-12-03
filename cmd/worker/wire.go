package main

import (
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/job"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/workflow"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

func loops(cfg *config.Config, pool *pgcommon.Pool, log port.Logger) []*job.Loop {
	r := cfg.Rules
	wf := cfg.Peers["WORKFLOW_EXECUTION"]
	engine := workflow.NewExecution(peer.New("workflow_execution", wf.BaseURL, nil), wf.Timeout("READ"), wf.Timeout("WRITE"))
	retry := svclc.NewStageRetry(svclc.StageRetryConfig{
		Policy: lifecycle.RetryPolicy{
			Base: r.EngineRetryBase, Cap: r.EngineRetryCap, Jitter: r.EngineRetryJitter, MaxTries: int(r.EngineRetryMaxAttempts),
		},
		Lease: r.StageRetryLease, Batch: int(r.StageRetryBatch),
	}, postgres.NewTransactor(pool), pglc.NewStore(pool), engine, pgevidence.NewLog(), postgres.NewOutbox(), log)
	return []*job.Loop{job.NewLoop("stage_retry", retry.RunOnce, r.LoopInterval, r.LoopPassBudget, log)}
}
