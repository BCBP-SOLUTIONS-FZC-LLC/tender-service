package main

import (
	"context"
	"errors"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/companyrecords"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/tenderacl"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

const (
	securityBatch = 100
	securityLease = 5 * time.Minute
)

// runSecurityDeadlines is the security part of the deadline job: validity warnings, coverage-gap warnings and expiry
// (§7.6.4). A restricted Tender's grant holders come from the Tender ACL Service (§6.2.3.1).
func runSecurityDeadlines(ctx context.Context, cfg *config.Config, pool *pgcommon.Pool, m port.Metrics, log port.Logger) (int, error) {
	batch := int(cfg.Database.ReconcilerBatch)
	if batch <= 0 {
		batch = securityBatch
	}
	acl := cfg.Peers["TENDER_ACL"]
	grants := tenderacl.New(peer.New("tender-acl", acl.BaseURL, nil, peer.WithMetrics(m)), acl.Timeout("CHECK"), acl.Timeout("LIST"), acl.Timeout("WRITE"))
	store := pgcomm.NewStore(pool)
	job := svccomm.NewSecurityDeadlines(svccomm.SecurityDeadlineDeps{
		Tx: postgres.NewTransactor(pool), Store: store, Deadlines: store, Tenders: svclc.NewLockGate(pglc.NewStore(pool)).WithGrantList(grants),
		Evidence: pgevidence.NewLog().WithMetrics(m), Outbox: postgres.NewOutbox(), Log: log, Batch: batch, Lease: securityLease,
	}).WithMetrics(m)
	warned, warnErr := job.WarnValidity(ctx)
	gaps, gapErr := job.WarnCoverageGaps(ctx)
	expired, expireErr := job.Expire(ctx)
	log.Info("security deadlines finished", map[string]any{"cronjob": "deadline", "warnings": warned, "coverage_gaps": gaps, "expired": expired})
	return warned + gaps + expired, errors.Join(warnErr, gapErr, expireErr)
}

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
