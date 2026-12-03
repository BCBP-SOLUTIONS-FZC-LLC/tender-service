package main

import (
	"context"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/storage"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
)

const documentPurgeBatch = 200

func documentPurge(ctx context.Context, cfg *config.Config, log port.Logger) error {
	pool, err := postgres.Open(ctx, postgres.PoolSpec{
		Name: "purge", URLFile: cfg.Database.PurgeURLFile, MaxConns: cfg.Database.MaxConns, Role: postgres.RolePurge,
	}, cfg.Database, log)
	if err != nil {
		return err
	}
	defer pool.Close()
	objects, err := storage.Objects(ctx, cfg)
	if err != nil {
		return err
	}
	batch := int(cfg.Database.ReconcilerBatch)
	if batch <= 0 {
		batch = documentPurgeBatch
	}
	n, err := svcdoc.NewPurge(postgres.NewTransactor(pool), pgdoc.NewStore(pool), objects, pgevidence.NewLog(),
		postgres.NewOutbox(), log, batch).RunOnce(ctx)
	log.Info("document purge finished", map[string]any{"job": "document_purge", "purged": n})
	return err
}
