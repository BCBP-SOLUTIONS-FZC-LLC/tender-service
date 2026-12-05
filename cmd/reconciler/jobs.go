package main

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/outbox"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/storage"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/consumer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/domainprofile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/valkey"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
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
	lcStore := pglc.NewStore(pool)
	tx, store, authStore, gate := postgres.NewTransactor(pool), pgdoc.NewStore(pool), pgauth.NewStore(pool), svclc.NewLockGate(lcStore)
	authoring := svcauth.New(svcauth.Deps{
		Tx: tx, Store: authStore, Reads: authStore, Tenders: gate, Profiles: profiles, Crypto: storage.Transit(cfg),
		Evidence: pgevidence.NewLog().WithMetrics(m), Outbox: postgres.NewOutbox(),
	})
	docs := svcdoc.New(svcdoc.Config{DocumentMaxBytes: cfg.Rules.DocumentMaxBytes, ArchiveMaxBytes: cfg.Rules.ArchiveMaxBytes},
		gate, store, objects, profiles, pgevidence.NewLog().WithMetrics(m), postgres.NewOutbox(), nil,
	).WithKeys(storage.Transit(cfg)).WithAuthoring(authoring)
	n, err := svcdoc.NewArchives(svcdoc.ArchiveConfig{
		MaxEntries: cfg.Rules.ArchiveMaxEntries, MaxExpandedBytes: cfg.Rules.ArchiveMaxExpandedBytes, MaxRatio: cfg.Rules.ArchiveMaxRatio,
		Lease: archiveLease, Policy: lifecycle.RetryPolicy{
			Base: cfg.Rules.EngineRetryBase, Cap: cfg.Rules.EngineRetryCap, Jitter: cfg.Rules.EngineRetryJitter,
			MaxTries: int(cfg.Rules.EngineRetryMaxAttempts),
		},
	}, tx, store, docs, svclc.NewRecorder(lcStore, pgevidence.NewLog().WithMetrics(m), "archive_expansion"), log).WithMetrics(m).RunOnce(ctx)
	log.Info("archive expansion finished", map[string]any{"job": "archive_expansion", "archives": n})
	return n, err
}

// pruneBatch is the rows one pruning statement deletes (§15.2).
const pruneBatch = 10000

// pruning removes expired idempotency keys, old integrity checks, expired generation citations, published
// outbox rows and old inbox claims under the retention purge role (§15.2).
func pruning(ctx context.Context, cfg *config.Config, m port.Metrics, log port.Logger) (int, error) {
	pool, err := postgres.Open(ctx, postgres.PoolSpec{
		Name: "purge", URLFile: cfg.Database.PurgeURLFile, MaxConns: cfg.Database.MaxConns, Role: postgres.RolePurge,
	}, cfg.Database, log)
	if err != nil {
		return 0, err
	}
	defer func() { _ = pool.DrainAndClose(context.Background()) }()
	runner, err := outbox.NewRunner(outbox.Config{Pool: pool, Publisher: refusePublish{}, Logger: log})
	if err != nil {
		return 0, err
	}
	keys := make([]string, 0, len(consumer.QueueKeys))
	for _, k := range consumer.QueueKeys {
		keys = append(keys, k)
	}
	inbox, err := postgres.NewInbox(pool, keys...)
	if err != nil {
		return 0, err
	}
	idem, evidence := pgidem.NewStore(), pgevidence.NewLog().WithMetrics(m)
	n, err := svclc.NewPruning(postgres.NewTransactor(pool), pruneBatch,
		svclc.PruneStep{Name: "idempotency_key", Run: idem.DeleteExpired, InTx: true},
		svclc.PruneStep{Name: "integrity_check", Run: evidence.DeleteOldIntegrityChecks, InTx: true},
		svclc.PruneStep{Name: "generation_citation", Run: pgauth.NewStore(pool).DeleteExpiredCitations, InTx: true},
		svclc.PruneStep{Name: "outbox_events", Run: func(ctx context.Context, limit int) (int64, error) {
			return runner.PrunePublished(ctx, cfg.Events.OutboxPruneAfter, limit)
		}},
		svclc.PruneStep{Name: "processed_events", Run: func(ctx context.Context, limit int) (int64, error) {
			return inbox.Prune(ctx, cfg.Events.InboxRetention, limit)
		}},
	).RunOnce(ctx)
	log.Info("pruning finished", map[string]any{"job": "pruning", "rows": n})
	return n, err
}

// refusePublish is the publisher of a runner that only prunes.
type refusePublish struct{}

var errPruneOnly = errors.New("the pruning runner publishes nothing")

func (refusePublish) Publish(context.Context, events.Envelope[json.RawMessage]) error {
	return errPruneOnly
}
func (refusePublish) PublishBatch(context.Context, []events.Envelope[json.RawMessage]) error {
	return errPruneOnly
}
