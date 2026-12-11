package main

import (
	"context"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/companyrecords"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

// companyCopyResync replaces the copy of each tenant whose Company Records copy is due for a records read (§6.3.3).
func companyCopyResync(ctx context.Context, cfg *config.Config, m port.Metrics, log port.Logger) (int, error) {
	pool, err := postgres.Open(ctx, loopSpec(cfg), cfg.Database, log)
	if err != nil {
		return 0, err
	}
	defer func() { _ = pool.DrainAndClose(context.Background()) }()
	cr := cfg.Peers["COMPANY_RECORDS"]
	n, err := svccomm.NewResync(svccomm.ResyncDeps{
		Tx: postgres.NewTransactor(pool), Store: pgcomm.NewStore(pool), Cited: pgdoc.NewStore(pool),
		Records:  companyrecords.New(peer.New("company-records", cr.BaseURL, nil, peer.WithMetrics(m)), cr.Timeout("READ")),
		Failures: svclc.NewRecorder(pglc.NewStore(pool), pgevidence.NewLog().WithMetrics(m), "company_copy_resync"),
		Log:      log,
	}).RunOnce(ctx)
	log.Info("company copy resynchronisation finished", map[string]any{"cronjob": "company_copy_resync", "tenants": n})
	return n, err
}
