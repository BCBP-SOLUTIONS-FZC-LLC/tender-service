// Command server is the API Deployment tender-service (LLD §17.6): the user
// and internal routes on HTTP_PORT and /metrics on METRICS_PORT.
package main

import (
	"context"
	"io"
	"os"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/boot"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/storage"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/db/migrations"
	httpadapter "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/metrics"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/valkey"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

func main() {
	os.Exit(run(config.OSSource(), os.Stderr, boot.SignalStop()))
}

func run(src config.Source, stderr io.Writer, stop <-chan struct{}) int {
	cfg, log, ok := boot.Start(config.API, src, stderr)
	if !ok {
		return 1
	}
	proc, err := build(context.Background(), cfg, src, log)
	if err != nil {
		log.Error("start failed", map[string]any{"error": err.Error()})
		return 1
	}
	if err := proc.Run(stop); err != nil {
		return 1
	}
	return 0
}

func build(ctx context.Context, cfg *config.Config, src config.Source, log port.Logger) (*lifecycle.Process, error) {
	m, flush, err := boot.Telemetry(cfg, log, metrics.LabelWorkload)
	if err != nil {
		return nil, err
	}
	pool, err := postgres.Open(ctx, postgres.PoolSpec{
		Name:         "app",
		URLFile:      cfg.Database.URLFile,
		MaxConns:     cfg.Database.MaxConns,
		Role:         postgres.RoleApp,
		TenantScoped: true,
	}, cfg.Database, log)
	if err != nil {
		return nil, err
	}
	password, err := cfg.Cache.PasswordFile.Read()
	if err != nil {
		pool.Close()
		return nil, err
	}
	rdb := valkey.Dial(cfg.Cache.Addr, password)
	cache := valkey.New(rdb, cfg.Cache.Timeout)
	sealing, err := storage.Sealing(src, log)
	if err != nil {
		pool.Close()
		return nil, err
	}
	proc := &lifecycle.Process{Log: log, Grace: cfg.Process.ShutdownGrace}
	crypto, err := storage.Encryption(cfg, m, pglc.NewStore(pool))
	if err != nil {
		pool.Close()
		return nil, err
	}
	table, err := routes(ctx, cfg, pool, cache, m, log, sealing, crypto)
	if err != nil {
		pool.Close()
		return nil, err
	}
	router, err := httpadapter.NewRouter(httpadapter.Config{
		Gin:             boot.GinConfig(cfg, log),
		AppEnv:          cfg.Process.AppEnv,
		DeployedPhase:   config.DeployedPhase,
		RequestDeadline: cfg.Process.RequestDeadline,
		SealingDeadline: cfg.Process.SealingRequestDeadline,
		DB:              pool,
		Schema:          postgres.NewSchemaGate(pool, postgres.SchemaRange(migrations.Supported()), log),
		ShuttingDown:    proc.Draining,
		Info: readinessInfo(cache.Ping,
			func(ctx context.Context) error { return sealing.Probe(ctx, uuid.Nil) }, crypto),
		Routes:          table,
		FreshAuthMaxAge: cfg.Rules.FreshAuthMaxAge,
		RestoreHold:     cfg.Process.RestoreHold,
		Log:             log,
		Metrics:         m,
	})
	if err != nil {
		pool.Close()
		return nil, err
	}
	proc.Servers = []lifecycle.Server{
		{Name: "http", HTTP: boot.NewServer(cfg.Process.HTTPPort, router)},
		{Name: "metrics", HTTP: boot.NewServer(cfg.Process.MetricsPort, httpadapter.MetricsHandler())},
	}
	proc.Closers = []func(context.Context) error{
		pool.DrainAndClose, func(context.Context) error { return rdb.Close() }, func(context.Context) error { flush(); return nil },
	}
	return proc, nil
}

// readinessInfo is what /readyz reports as information, which never gates (LLD §12.14 rule 9, §15.3).
func readinessInfo(cache, sealing func(context.Context) error, keys interface{ Probe(context.Context) error }) []httpadapter.Dependency {
	return []httpadapter.Dependency{
		{Name: "cache", Ping: httpadapter.PingFunc(cache)},
		{Name: "sealing", Ping: httpadapter.PingFunc(sealing)},
		{Name: "encryption", Ping: httpadapter.PingFunc(keys.Probe)},
	}
}
