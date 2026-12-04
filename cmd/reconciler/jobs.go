package main

import (
	"context"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/storage"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/domainprofile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/valkey"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

const (
	documentPurgeBatch = 200
	archiveLease       = time.Hour
)

func documentPurge(ctx context.Context, cfg *config.Config, m port.Metrics, log port.Logger) (int, error) {
	pool, err := postgres.Open(ctx, postgres.PoolSpec{
		Name: "purge", URLFile: cfg.Database.PurgeURLFile, MaxConns: cfg.Database.MaxConns, Role: postgres.RolePurge,
	}, cfg.Database, log)
	if err != nil {
		return 0, err
	}
	defer func() { _ = pool.DrainAndClose(context.Background()) }()
	objects, err := storage.Objects(ctx, cfg)
	if err != nil {
		return 0, err
	}
	batch := int(cfg.Database.ReconcilerBatch)
	if batch <= 0 {
		batch = documentPurgeBatch
	}
	n, err := svcdoc.NewPurge(postgres.NewTransactor(pool), pgdoc.NewStore(pool), objects, pgevidence.NewLog().WithMetrics(m),
		postgres.NewOutbox(), log, batch).RunOnce(ctx)
	log.Info("document purge finished", map[string]any{"job": "document_purge", "purged": n})
	return n, err
}

func archiveExpansion(ctx context.Context, cfg *config.Config, m port.Metrics, log port.Logger) (int, error) {
	pool, err := postgres.Open(ctx, postgres.PoolSpec{
		Name: "loop", URLFile: cfg.Database.LoopURLFile, MaxConns: cfg.Database.MaxConns, Role: postgres.RoleLoop, TenantScoped: true,
	}, cfg.Database, log)
	if err != nil {
		return 0, err
	}
	defer func() { _ = pool.DrainAndClose(context.Background()) }()
	objects, err := storage.Objects(ctx, cfg)
	if err != nil {
		return 0, err
	}
	password, err := cfg.Cache.PasswordFile.Read()
	if err != nil {
		return 0, err
	}
	cache := valkey.New(valkey.Dial(cfg.Cache.Addr, password), cfg.Cache.Timeout)
	dp := cfg.Peers["DOMAIN_PROFILE"]
	profiles := domainprofile.New(peer.New("domain_profile", dp.BaseURL, nil), cache, dp.Timeout("READ"))
	tx, store := postgres.NewTransactor(pool), pgdoc.NewStore(pool)
	docs := svcdoc.New(svcdoc.Config{DocumentMaxBytes: cfg.Rules.DocumentMaxBytes, ArchiveMaxBytes: cfg.Rules.ArchiveMaxBytes},
		svclc.NewLockGate(pglc.NewStore(pool)), store, objects, profiles, pgevidence.NewLog().WithMetrics(m), postgres.NewOutbox(), nil,
	).WithKeys(storage.Transit(cfg))
	n, err := svcdoc.NewArchives(svcdoc.ArchiveConfig{
		MaxEntries: cfg.Rules.ArchiveMaxEntries, MaxExpandedBytes: cfg.Rules.ArchiveMaxExpandedBytes, MaxRatio: cfg.Rules.ArchiveMaxRatio,
		Lease: archiveLease,
	}, tx, store, docs, log).WithMetrics(m).RunOnce(ctx)
	log.Info("archive expansion finished", map[string]any{"job": "archive_expansion", "archives": n})
	return n, err
}
