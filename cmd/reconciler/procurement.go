package main

import (
	"context"
	"errors"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/engine"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/extraction"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/storage"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/catalog"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/procurement"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/tenderacl"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/token"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/valkey"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/workflow"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	packageBatch = 100
	packageLease = 5 * time.Minute
)

func packageDeadlines(cfg *config.Config, pool *pgcommon.Pool, m port.Metrics, log port.Logger) (*svcproc.Deadlines, error) {
	packages, err := procurementPackages(cfg, pool, m, log)
	if err != nil {
		return nil, err
	}
	batch := int(cfg.Database.ReconcilerBatch)
	if batch <= 0 {
		batch = packageBatch
	}
	return svcproc.NewDeadlines(packages, postgres.NewOutbox(), log, batch, packageLease).WithMetrics(m), nil
}

// procurementPackages is the Package service with the service Stage start under the automation principal, as the
// deadline job and the approval reconciler use it (§7.1.22).
func procurementPackages(cfg *config.Config, pool *pgcommon.Pool, m port.Metrics, log port.Logger) (*svcproc.Packages, error) {
	password, err := cfg.Cache.PasswordFile.Read()
	if err != nil {
		return nil, err
	}
	cache := valkey.New(valkey.Dial(cfg.Cache.Addr, password), cfg.Cache.Timeout)
	withM := peer.WithMetrics(m)
	acl, cat, def, tok := cfg.Peers["TENDER_ACL"], cfg.Peers["CATALOG"], cfg.Peers["WORKFLOW_DEFINITION"], cfg.Peers["TOKEN_SERVICE"]
	grants := tenderacl.New(peer.New("tender-acl", acl.BaseURL, nil, withM), acl.Timeout("CHECK"), acl.Timeout("LIST"), acl.Timeout("WRITE"))
	depts := catalog.NewDepartments(peer.New("catalog", cat.BaseURL, nil, withM), cache, cat.Timeout("")).WithMetrics(m)
	definition := workflow.NewDefinition(peer.New("workflow-definition", def.BaseURL, nil, withM), def.Timeout(""))
	tx, evidence, store := postgres.NewTransactor(pool), pgevidence.NewLog().WithMetrics(m), pglc.NewStore(pool)
	writes := write.NewRunner(tx, pgidem.NewStore()).WithMetrics(m)
	crypto, err := storage.Encryption(cfg, m, store)
	if err != nil {
		return nil, err
	}
	tenders := svclc.NewTenders(svclc.NewAccess(depts, grants, store), store, evidence, postgres.NewOutbox(), writes, crypto)
	stages := svcauth.NewStages(pgauth.NewStore(pool), svclc.NewGate(tenders), evidence, postgres.NewOutbox())
	retry := engine.StageRetry(cfg, pool, m, log).WithDeliverables(stages)
	tenders.WithEngine(retry).WithDeliverables(stages)
	assignment := svclc.NewAssignment(tenders, store, definition, extraction.Profiles(cfg, cache, m), extraction.Entitlements(cfg, cache, m),
		stages, retry, cfg.Process.RequestDeadline)
	serviceStages := svclc.NewServiceStages(assignment,
		token.New(peer.New("token-service", tok.BaseURL, nil, withM), cache, tok.Timeout("")).WithMetrics(m),
		svclc.NewRecorder(store, evidence, "procurement"))
	invitations := svccomm.NewInvitations(svccomm.InvitationDeps{
		Tx: tx, Store: pgcomm.NewStore(pool), Packages: pgproc.NewStore(pool), Documents: pgdoc.NewStore(pool), Tenders: svclc.NewGate(tenders),
		SysDepts: depts, Evidence: evidence, Writes: writes,
	})
	return svcproc.NewPackages(svcproc.PackageDeps{
		Tx: tx, Store: pgproc.NewStore(pool), Issues: pgseal.NewStore(pool), Tenders: svclc.NewGate(tenders), SysDepts: depts,
		Stages: serviceStages, Invitations: invitations, Evidence: evidence, Writes: writes,
	}), nil
}

func runPackageDeadlines(ctx context.Context, cfg *config.Config, pool *pgcommon.Pool, m port.Metrics, log port.Logger) (int, error) {
	job, err := packageDeadlines(cfg, pool, m, log)
	if err != nil {
		return 0, err
	}
	closed, closeErr := job.CloseDue(ctx)
	reminded, remindErr := job.RemindDue(ctx)
	log.Info("package deadlines finished", map[string]any{"cronjob": "deadline", "closed": closed, "reminders": reminded})
	return closed + reminded, errors.Join(closeErr, remindErr)
}
