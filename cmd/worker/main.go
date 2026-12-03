// Command worker is the Deployment tender-worker (LLD §17.6): the loops of
// §15.4, the inbound consumers, the outbox relay and the database-state
// gauges. It serves health and metrics on METRICS_PORT and no user or
// internal route.
package main

import (
	"context"
	"io"
	"os"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/boot"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/lifecycle"
	httpadapter "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// relayMaxConns is the size of the outbox relay pool (§17.1.2 rule 5).
const relayMaxConns = 2

func main() {
	os.Exit(run(config.OSSource(), os.Stderr, boot.SignalStop()))
}

func run(src config.Source, stderr io.Writer, stop <-chan struct{}) int {
	cfg, log, ok := boot.Start(config.Worker, src, stderr)
	if !ok {
		return 1
	}
	proc, err := build(context.Background(), cfg, log)
	if err != nil {
		log.Error("start failed", map[string]any{"error": err.Error()})
		return 1
	}
	if err := proc.Run(stop); err != nil {
		return 1
	}
	return 0
}

// poolSpecs are the worker's pools (§12.13 rule 4, §17.6 rule 2).
func poolSpecs(cfg *config.Config) []postgres.PoolSpec {
	db := cfg.Database
	return []postgres.PoolSpec{
		{Name: "loop", URLFile: db.LoopURLFile, MaxConns: db.LoopMaxConns, Role: postgres.RoleLoop, TenantScoped: true},
		{Name: "inbox", URLFile: db.LoopURLFile, MaxConns: db.InboxMaxConns, Role: postgres.RoleLoop, TenantScoped: true},
		{Name: "system", URLFile: db.SystemURLFile, MaxConns: db.SystemMaxConns, Role: postgres.RoleSystem},
		{Name: "relay", URLFile: db.RelayURLFile, MaxConns: relayMaxConns, Role: postgres.RoleRelay},
	}
}

// build opens every pool, refusing a wrong role (§17.2 rule 3), and serves
// health with the loop heartbeats (§17.2 rule 2).
func build(ctx context.Context, cfg *config.Config, log port.Logger) (*lifecycle.Process, error) {
	pools := make([]*pgcommon.Pool, 0, 4)
	closeAll := func() {
		for _, p := range pools {
			p.Close()
		}
	}
	for _, spec := range poolSpecs(cfg) {
		p, err := postgres.Open(ctx, spec, cfg.Database, log)
		if err != nil {
			closeAll()
			return nil, err
		}
		pools = append(pools, p)
	}
	proc := &lifecycle.Process{Log: log, Grace: cfg.Process.ShutdownGrace}
	maxAge := 4*cfg.Rules.LoopInterval + cfg.Rules.LoopPassBudget
	router := httpadapter.NewWorkerRouter(httpadapter.Config{
		Gin:          boot.GinConfig(cfg, log),
		AppEnv:       cfg.Process.AppEnv,
		DB:           pools[0],
		ShuttingDown: proc.Draining,
	}, nil, maxAge)
	proc.Servers = []lifecycle.Server{{Name: "metrics", HTTP: boot.NewServer(cfg.Process.MetricsPort, router)}}
	for _, p := range pools {
		proc.Closers = append(proc.Closers, p.DrainAndClose)
	}
	return proc, nil
}
