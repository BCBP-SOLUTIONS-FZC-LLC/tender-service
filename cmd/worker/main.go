// Command worker is the Deployment tender-worker (LLD §17.6): the loops of
// §15.4, the inbound consumers, the outbox relay and the database-state
// gauges. It serves health and metrics on METRICS_PORT and no user or
// internal route.
package main

import (
	"context"
	"io"
	"os"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/boot"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/storage"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/db/migrations"
	httpadapter "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/metrics"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/valkey"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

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

func poolSpecs(cfg *config.Config) []postgres.PoolSpec {
	db := cfg.Database
	return []postgres.PoolSpec{
		{Name: "loop", URLFile: db.LoopURLFile, MaxConns: db.LoopMaxConns, Role: postgres.RoleLoop, TenantScoped: true},
		{Name: "inbox", URLFile: db.LoopURLFile, MaxConns: db.InboxMaxConns, Role: postgres.RoleLoop, TenantScoped: true},
		{Name: "system", URLFile: db.SystemURLFile, MaxConns: db.SystemMaxConns, Role: postgres.RoleSystem},
		{Name: "relay", URLFile: db.RelayURLFile, MaxConns: relayMaxConns, Role: postgres.RoleRelay},
	}
}

func build(ctx context.Context, cfg *config.Config, log port.Logger) (*lifecycle.Process, error) {
	m, flush, err := boot.Telemetry(cfg, log, metrics.LabelWorkload)
	if err != nil {
		return nil, err
	}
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
	password, err := cfg.Cache.PasswordFile.Read()
	if err != nil {
		closeAll()
		return nil, err
	}
	cache := valkey.New(valkey.Dial(cfg.Cache.Addr, password), cfg.Cache.Timeout)
	crypto, err := storage.Encryption(cfg, m, pglc.NewStore(pools[0]))
	if err != nil {
		closeAll()
		return nil, err
	}
	loops, err := loops(ctx, cfg, pools[0], cache, crypto, m, log)
	if err != nil {
		closeAll()
		return nil, err
	}
	sealed, err := storage.Sealed(ctx, cfg)
	if err != nil {
		closeAll()
		return nil, err
	}
	delivery, err := eventDelivery(ctx, cfg, pools[1], pools[3], cache, moduleEventHandlers(cfg, pools[1], cache, crypto, sealed, m, log), m, log)
	if err != nil {
		closeAll()
		return nil, err
	}
	proc.Background = append(proc.Background, delivery...)
	backlog, err := metrics.NewPurgeBacklog(gincommon.MetricsRegisterer())
	if err != nil {
		closeAll()
		return nil, err
	}
	if err := metrics.NewRestoreHold(gincommon.MetricsRegisterer(), cfg.Process.RestoreHold); err != nil {
		closeAll()
		return nil, err
	}
	failureGauges, err := metrics.NewFailureGauges(gincommon.MetricsRegisterer())
	if err != nil {
		closeAll()
		return nil, err
	}
	scanAge, err := metrics.NewScanBacklog(gincommon.MetricsRegisterer())
	if err != nil {
		closeAll()
		return nil, err
	}
	scans := pgdoc.NewStore(pools[2])
	purgeBacklog := svclc.NewPurgeBacklog(pglc.NewStore(pools[2]), backlog)
	openFailures := svclc.NewFailureGauges(pglc.NewStore(pools[2]), failureGauges)
	proc.Background = append(proc.Background,
		refreshGauge("purge_oldest_due_age", gaugeInterval, purgeBacklog.Refresh, log),
		refreshGauge("open_failures", gaugeInterval, openFailures.Refresh, log),
		refreshGauge("document_scan_oldest_pending_age", gaugeInterval, func(ctx context.Context) error {
			age, err := scans.OldestPendingScanAge(ctx)
			if err == nil {
				scanAge.OldestPendingScanAge(age)
			}
			return err
		}, log))
	beats := make([]httpadapter.Heartbeat, len(loops))
	for i, l := range loops {
		beats[i] = l
		proc.Background = append(proc.Background, l.Run)
	}
	maxAge := 4*cfg.Rules.LoopInterval + cfg.Rules.LoopPassBudget
	router := httpadapter.NewWorkerRouter(httpadapter.Config{
		Gin:          boot.GinConfig(cfg, log),
		AppEnv:       cfg.Process.AppEnv,
		DB:           pools[0],
		Schema:       postgres.NewSchemaGate(pools[0], postgres.SchemaRange(migrations.Supported()), log),
		ShuttingDown: proc.Draining,
	}, beats, maxAge)
	proc.Servers = []lifecycle.Server{{Name: "metrics", HTTP: boot.NewServer(cfg.Process.MetricsPort, router)}}
	for _, p := range pools {
		proc.Closers = append(proc.Closers, p.DrainAndClose)
	}
	proc.Closers = append(proc.Closers, func(context.Context) error { flush(); return nil })
	return proc, nil
}
