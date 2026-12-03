package main

import (
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/engine"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/job"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

func loops(cfg *config.Config, pool *pgcommon.Pool, log port.Logger) []*job.Loop {
	r := cfg.Rules
	retry := engine.StageRetry(cfg, pool, log)
	return []*job.Loop{job.NewLoop("stage_retry", retry.RunOnce, r.LoopInterval, r.LoopPassBudget, log)}
}
