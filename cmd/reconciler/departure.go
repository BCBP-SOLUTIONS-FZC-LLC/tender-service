package main

import (
	"context"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/storage"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/metrics"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/orgmembership"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/tenantdelete"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/valkey"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

// departure carries each departing tenant from its open window to the destruction of its data (§19.6). It runs under the
// retention purge role, which reads every table of the tenant and deletes its rows.
func departure(ctx context.Context, cfg *config.Config, m port.Metrics, log port.Logger) (int, error) {
	pool, err := postgres.Open(ctx, purgeSpec(cfg), cfg.Database, log)
	if err != nil {
		return 0, err
	}
	defer func() { _ = pool.DrainAndClose(context.Background()) }()
	objects, err := storage.Objects(ctx, cfg)
	if err != nil {
		return 0, err
	}
	sealed, err := storage.Sealed(ctx, cfg)
	if err != nil {
		return 0, err
	}
	removal, err := storage.Retention(ctx, cfg)
	if err != nil {
		return 0, err
	}
	replica, err := storage.ReplicaRetention(ctx, cfg)
	if err != nil {
		return 0, err
	}
	sealing, err := storage.Sealing(config.OSSource(), log)
	if err != nil {
		return 0, err
	}
	dm, err := metrics.NewDeparture(gincommon.MetricsRegisterer())
	if err != nil {
		return 0, err
	}
	store := pglc.NewStore(pool)
	crypto, err := storage.Encryption(cfg, m, store)
	if err != nil {
		return 0, err
	}
	withM := peer.WithMetrics(m)
	org, prof := cfg.Peers["ORG_MEMBERSHIP"], cfg.Peers["USER_PROFILE"]
	password, err := cfg.Cache.PasswordFile.Read()
	if err != nil {
		return 0, err
	}
	cache := valkey.New(valkey.Dial(cfg.Cache.Addr, password), cfg.Cache.Timeout)
	destroyer, err := storage.Destroyer(cfg)
	if err != nil {
		return 0, err
	}
	deps := svclc.DepartureDeps{
		Tx: postgres.NewTransactor(pool), Store: store, Destruction: store,
		Contacts: orgmembership.NewOwnerContacts(peer.New("org-membership", org.BaseURL, nil, withM), peer.New("user-profile", prof.BaseURL, nil, withM), org.Timeout("")),
		Crypto:   crypto,
		Builder: svclc.NewExportBuilder(svclc.ExportBuilderDeps{
			Reader: store, Objects: objects, Sealed: sealed, Keys: crypto, RecordKeys: crypto, Crypto: crypto, Signing: sealing.Keys, Stamps: sealing.Stamps, Metrics: m,
		}),
		Objects:  removal,
		Deleters: departureDeleters(cfg, m, log),
		Keys:     destroyer, Cache: cache, Evidence: pgevidence.NewLog().WithMetrics(m), Outbox: postgres.NewOutbox(), Log: log, Metrics: dm,
		Window: cfg.Rules.ExportWindow, Batch: int(cfg.Database.ReconcilerBatch),
	}
	if replica != nil {
		deps.Replica = replica
	}
	n, err := svclc.NewDeparture(deps).Run(ctx)
	log.Info("departure finished", map[string]any{"cronjob": "departure", "moved": n})
	return n, err
}

// departureDeleters are the peers' deletions of destruction step 2, in the order they run.
func departureDeleters(cfg *config.Config, m port.Metrics, log port.Logger) []svclc.TenantDeleter {
	withM := peer.WithMetrics(m)
	dp, cr, rep := cfg.Peers["DOMAIN_PROFILE"], cfg.Peers["COMPANY_RECORDS"], cfg.Peers["TENDER_REPORTING"]
	var mail svclc.TenantDeleter = tenantdelete.NotDeployed{Peer: "email-ingestion", Log: log}
	if intake := cfg.Peers["EMAIL_INGESTION"]; intake.BaseURL != "" {
		mail = tenantdelete.New(peer.New("email-ingestion", intake.BaseURL, nil, withM), tenantdelete.MailRecords, intake.Timeout(""), false)
	}
	return []svclc.TenantDeleter{
		tenantdelete.New(peer.New("domain-profile", dp.BaseURL, nil, withM), tenantdelete.DomainProfileOverrides, dp.Timeout("DELETE"), true),
		tenantdelete.New(peer.New("company-records", cr.BaseURL, nil, withM), tenantdelete.CompanyRecordsRecords, cr.Timeout("DELETE"), false),
		tenantdelete.New(peer.New("tender-reporting", rep.BaseURL, nil, withM), tenantdelete.ReportingReadModel, rep.Timeout(""), false),
		mail,
	}
}

// destructionReconciler checks every destroyed key of the register and deletes it again when the key store holds it
// (§20.4 rule 6). It writes nothing to the database and runs under the system role (§15.2).
func destructionReconciler(ctx context.Context, cfg *config.Config, m port.Metrics, log port.Logger) (int, error) {
	pool, err := postgres.Open(ctx, systemSpec(cfg), cfg.Database, log)
	if err != nil {
		return 0, err
	}
	defer func() { _ = pool.DrainAndClose(context.Background()) }()
	dm, err := metrics.NewDeparture(gincommon.MetricsRegisterer())
	if err != nil {
		return 0, err
	}
	destroyer, err := storage.Destroyer(cfg)
	if err != nil {
		return 0, err
	}
	n, err := svclc.NewDestructionReconciler(pglc.NewStore(pool), destroyer, dm, log).Run(ctx)
	log.Info("destruction reconciler finished", map[string]any{"cronjob": "destruction_reconciler", "found": n})
	return n, err
}
