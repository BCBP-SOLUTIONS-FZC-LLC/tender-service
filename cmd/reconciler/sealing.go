package main

import (
	"context"
	"errors"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/engine"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/extraction"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/rendering"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/storage"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/companyrecords"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/tenderacl"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/token"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/valkey"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	riskBatch = 200
	// riskLease is the run interval, so each run sees each Tender once (LLD §7.4.20 step 13).
	riskLease = 5 * time.Minute
)

// sealingLoopPool opens the loop-role pool of the sealing jobs, with the tenant set per item.
func sealingLoopPool(ctx context.Context, cfg *config.Config, log port.Logger) (*pgcommon.Pool, error) {
	return postgres.Open(ctx, loopSpec(cfg), cfg.Database, log)
}

func sealingBatch(cfg *config.Config, def int) int {
	if b := int(cfg.Database.ReconcilerBatch); b > 0 {
		return b
	}
	return def
}

// riskReconciler computes the Risk Profile of every Assessing Tender whose inputs changed (§7.4.20 step 13).
func riskReconciler(ctx context.Context, cfg *config.Config, m port.Metrics, log port.Logger) (int, error) {
	pool, err := sealingLoopPool(ctx, cfg, log)
	if err != nil {
		return 0, err
	}
	defer func() { _ = pool.DrainAndClose(context.Background()) }()
	password, err := cfg.Cache.PasswordFile.Read()
	if err != nil {
		return 0, err
	}
	cache := valkey.New(valkey.Dial(cfg.Cache.Addr, password), cfg.Cache.Timeout)
	tx, lcStore, evidence := postgres.NewTransactor(pool), pglc.NewStore(pool), pgevidence.NewLog().WithMetrics(m)
	gate, profiles := svclc.NewLockGate(lcStore), extraction.Profiles(cfg, cache, m)
	crypto, err := storage.Encryption(cfg, m, lcStore)
	if err != nil {
		return 0, err
	}
	keys := svcdoc.NewKeys(tx, gate, svclc.NewDates(lcStore, postgres.NewOutbox()), pgdoc.NewStore(pool), profiles, crypto, evidence)
	risk := svcseal.NewRisk(svcseal.RiskDeps{
		Tx: tx, Store: pgseal.NewStore(pool), Keys: keys, Tenders: gate, Profiles: profiles, Scorer: svcseal.BoundsScorer{},
		Evidence: evidence, Outbox: postgres.NewOutbox(),
	})
	n, err := risk.RiskPass(ctx, sealingBatch(cfg, riskBatch), riskLease)
	log.Info("risk reconciler finished", map[string]any{"cronjob": "risk_reconciler", "computed": n})
	return n, err
}

// durabilityShards is the shard count the claim function of the migration is written for.
const durabilityShards = 24

var errShardCount = errors.New("RECONCILER_SHARD_COUNT must be 24, the shard count of the claim function")

// durabilityReconciler checks the sealed objects of the tenant shard of the UTC hour (§7.4.14 steps 9 to 13).
func durabilityReconciler(ctx context.Context, cfg *config.Config, m port.Metrics, log port.Logger) (int, error) {
	if cfg.Database.ReconcilerShards != durabilityShards {
		return 0, errShardCount
	}
	pool, err := sealingLoopPool(ctx, cfg, log)
	if err != nil {
		return 0, err
	}
	defer func() { _ = pool.DrainAndClose(context.Background()) }()
	sealed, err := storage.SealedAudit(ctx, cfg)
	if err != nil {
		return 0, err
	}
	shard := time.Now().UTC().Hour() % durabilityShards
	res, err := svcseal.NewDurability(svcseal.DurabilityDeps{
		Store: pgseal.NewStore(pool), Sealed: sealed, Listing: sealed, Metrics: m, Log: log,
	}).Run(ctx, shard)
	log.Info("durability reconciler finished", map[string]any{
		"cronjob": "durability_reconciler", "shard": shard, "artifacts": res.Artifacts, "rehashed": res.Rehashed,
		"mismatches": res.Mismatches, "orphans": res.Orphans,
	})
	return res.Artifacts, err
}

const (
	approvalBatch = 100
	// approvalLease is the run's deadline, so a row a run left is claimed again by the next one (§15.2).
	approvalLease = 50 * time.Second
)

// approvalReconciler finishes the call-then-commit requests whose lease passed with no response (§7.4.14 steps 1 to 8).
func approvalReconciler(ctx context.Context, cfg *config.Config, m port.Metrics, log port.Logger) (int, error) {
	pool, err := sealingLoopPool(ctx, cfg, log)
	if err != nil {
		return 0, err
	}
	defer func() { _ = pool.DrainAndClose(context.Background()) }()
	sealed, err := storage.Sealed(ctx, cfg)
	if err != nil {
		return 0, err
	}
	password, err := cfg.Cache.PasswordFile.Read()
	if err != nil {
		return 0, err
	}
	cache := valkey.New(valkey.Dial(cfg.Cache.Addr, password), cfg.Cache.Timeout)
	tx, lcStore, evidence := postgres.NewTransactor(pool), pglc.NewStore(pool), pgevidence.NewLog().WithMetrics(m)
	gate, client := svclc.NewLockGate(lcStore), engine.Client(cfg, m)
	authStore := pgauth.NewStore(pool)
	cr := cfg.Peers["COMPANY_RECORDS"]
	objects, err := storage.Objects(ctx, cfg)
	if err != nil {
		return 0, err
	}
	crypto, err := storage.Encryption(cfg, m, lcStore)
	if err != nil {
		return 0, err
	}
	handoff := svcauth.New(svcauth.Deps{
		Tx: tx, Store: authStore, Reads: authStore, Tenders: gate, Evidence: evidence, Outbox: postgres.NewOutbox(),
		Profiles: extraction.Profiles(cfg, cache, m), Objects: objects, Crypto: crypto, Promotions: authStore,
		Promoter: companyrecords.New(peer.New("company-records", cr.BaseURL, nil, peer.WithMetrics(m)), cr.Timeout("READ")).WithWriteTimeout(cr.Timeout("WRITE")),
		Writes:   write.NewRunner(tx, pgidem.NewStore()), Lease: approvalLease, Failures: svclc.NewRecorder(lcStore, evidence, "approval_reconciler"),
		// The repair of a Deliverable step reads the task as its actor and renders the artifact a submission renders.
		Steps: client, Artifacts: svcseal.NewArtifacts(pgseal.NewStore(pool), objects, crypto, evidence).WithTemplates(rendering.Templates(cfg, pool, cache, m)),
	})
	artifacts := svcseal.NewArtifactService(svcseal.ArtifactDeps{
		Tx: tx, Store: pgseal.NewStore(pool), Tenders: gate, Handoff: handoff, Roles: handoff, Cited: pgdoc.NewStore(pool), Engine: client,
		Steps: client, Sealed: sealed, Crypto: crypto, Evidence: evidence, Outbox: postgres.NewOutbox(),
		Idempotency: pgidem.NewStore(),
	})
	if config.DeployedPhase >= 2 {
		packages, err := procurementPackages(cfg, pool, m, log)
		if err != nil {
			return 0, err
		}
		artifacts.WithPackageStages(packages)
	}
	keys := pgidem.NewStore()
	acl := cfg.Peers["TENDER_ACL"]
	grants := svclc.NewGrants(svclc.GrantDeps{
		Store: lcStore, ACL: tenderacl.New(peer.New("tender-acl", acl.BaseURL, nil, peer.WithMetrics(m)), acl.Timeout("CHECK"), acl.Timeout("LIST"), acl.Timeout("WRITE")),
		Engine: client, Writes: write.NewRunner(tx, keys), Tx: tx, Evidence: evidence, Outbox: postgres.NewOutbox(), Cache: cache,
		Crypto: crypto, Log: log, Lease: approvalLease,
	})
	// The quarantine repair only deletes a row, so it takes neither the ingestion client nor the profile.
	roles := svcdoc.NewRoles(tx, gate, pgdoc.NewStore(pool), nil, nil, evidence, postgres.NewOutbox(), write.NewRunner(tx, keys), approvalLease)
	res, err := write.NewSweep(pgidem.NewClaims(pool)).Repair(artifacts, svcseal.ResultArtifactApproval).
		Repair(roles, svcdoc.ResultQuarantineRetry).Repair(grants, svclc.ResultAccessGrant, svclc.ResultAccessRevoke).Repair(handoff, svcauth.ResultLibraryPromotion, svcauth.ResultStepCompletion, svcauth.ResultStepDeferral).Run(ctx, sealingBatch(cfg, approvalBatch), approvalLease)
	log.Info("approval reconciler finished", map[string]any{
		"cronjob": "approval_reconciler", "repaired": res.Repaired, "released": res.Released, "left": res.Left, "unhandled": res.Unhandled,
	})
	return res.Repaired + res.Released, err
}

// connectorRecords seals the Submission records of the connector send steps that the inbox handler left in an idempotency
// row (§7.4.17 steps 7 to 9).
func connectorRecords(ctx context.Context, cfg *config.Config, pool *pgcommon.Pool, m port.Metrics, log port.Logger) (*svcseal.ConnectorRecords, error) {
	sealing, err := storage.Sealing(config.OSSource(), log)
	if err != nil {
		return nil, err
	}
	sealed, err := storage.Sealed(ctx, cfg)
	if err != nil {
		return nil, err
	}
	password, err := cfg.Cache.PasswordFile.Read()
	if err != nil {
		return nil, err
	}
	cache := valkey.New(valkey.Dial(cfg.Cache.Addr, password), cfg.Cache.Timeout)
	tx, lcStore, evidence := postgres.NewTransactor(pool), pglc.NewStore(pool), pgevidence.NewLog().WithMetrics(m)
	crypto, err := storage.Encryption(cfg, m, lcStore)
	if err != nil {
		return nil, err
	}
	tok := cfg.Peers["TOKEN_SERVICE"]
	authStore := pgauth.NewStore(pool)
	deps := svcseal.SubmissionDeps{
		Tx: tx, Store: pgseal.NewStore(pool), Tenders: svclc.NewLockGate(lcStore), Sealer: sealing.Records, KeyService: crypto, Sealed: sealed,
		Authoring: svcauth.New(svcauth.Deps{Tx: tx, Store: authStore, Reads: authStore}),
		Evidence:  evidence, Outbox: postgres.NewOutbox(), LockYears: int(cfg.Rules.ArtifactLockYears), Metrics: m, Log: log,
	}
	if config.DeployedPhase >= 2 {
		deps.Partners = svccomm.NewPartners(svccomm.PartnerDeps{
			Tx: tx, Store: pgcomm.NewStore(pool), Tenders: svclc.NewLockGate(lcStore), Crypto: crypto, Evidence: evidence,
			Writes: write.NewRunner(tx, pgidem.NewStore()),
		})
	}
	submissions := svcseal.NewSubmissions(deps)
	return svcseal.NewConnectorRecords(svcseal.ConnectorRecordsDeps{
		Tx: tx, Claims: pgidem.NewClaims(pool), Idem: pgidem.NewStore(), Crypto: crypto, Submissions: submissions,
		Principals: token.New(peer.New("token-service", tok.BaseURL, nil, peer.WithMetrics(m)), cache, tok.Timeout("")).WithMetrics(m),
		Failures:   svclc.NewRecorder(lcStore, evidence, "decision_step"),
	}), nil
}
