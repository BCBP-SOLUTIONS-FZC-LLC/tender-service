// Package engine builds the Stage retry job that both the API and the worker use.
package engine

import (
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"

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

func Client(cfg *config.Config, m port.Metrics) *workflow.Execution {
	wf := cfg.Peers["WORKFLOW_EXECUTION"]
	return workflow.NewExecution(peer.New("workflow-execution", wf.BaseURL, nil, peer.WithMetrics(m)), wf.Timeout("READ"), wf.Timeout("WRITE"), wf.Timeout("DASHBOARD_READ"))
}

func StageRetry(cfg *config.Config, pool *pgcommon.Pool, m port.Metrics, log port.Logger) *svclc.StageRetry {
	r := cfg.Rules
	client := Client(cfg, m)
	return svclc.NewStageRetry(svclc.StageRetryConfig{
		Policy: lifecycle.RetryPolicy{
			Base: r.EngineRetryBase, Cap: r.EngineRetryCap, Jitter: r.EngineRetryJitter, MaxTries: int(r.EngineRetryMaxAttempts),
		},
		Lease: r.StageRetryLease, Batch: int(r.StageRetryBatch),
	}, postgres.NewTransactor(pool), pglc.NewStore(pool), client, pgevidence.NewLog().WithMetrics(m), postgres.NewOutbox(), log).
		WithMetrics(m)
}
