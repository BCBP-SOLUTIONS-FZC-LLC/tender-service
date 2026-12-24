package main

import (
	"context"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/engine"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/extraction"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/storage"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/consumer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/job"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/documentscan"
	outenc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/encryption"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/generation"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/objectstore"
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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
)

// loopStaleAfter is the age of a loop's last success after which TenderJobStale reads it as stale (§15.2).
const loopStaleAfter = 10 * time.Minute

func loops(ctx context.Context, cfg *config.Config, pool *pgcommon.Pool, cache port.Cache, crypto *outenc.Keys, m port.Metrics, log port.Logger) ([]*job.Loop, error) {
	r := cfg.Rules
	lcStore := pglc.NewStore(pool)
	retry := engine.StageRetry(cfg, pool, m, log).WithDeliverables(stages(pool, lcStore, m))
	objects, err := storage.Objects(ctx, cfg)
	if err != nil {
		return nil, err
	}
	encryption := svcdoc.NewEncryption(svcdoc.EncryptionConfig{
		Batch: int(r.EncryptionBatch), Lease: r.EncryptionLease,
		Policy: lifecycle.RetryPolicy{Base: r.EngineRetryBase, Cap: r.EngineRetryCap, Jitter: r.EngineRetryJitter, MaxTries: int(r.EngineRetryMaxAttempts)},
	}, postgres.NewTransactor(pool), pgdoc.NewStore(pool), svclc.NewLockGate(lcStore), objects, crypto,
		postgres.NewOutbox(), svclc.NewRecorder(lcStore, pgevidence.NewLog().WithMetrics(m), "document_encryption"), log).WithMetrics(m)
	sealed, err := storage.Sealed(ctx, cfg)
	if err != nil {
		return nil, err
	}
	encryption.WithFiles(pgdoc.NewStore(pool).Files(), authoringService(cfg, pool, cache, crypto, sealed, m, svclc.NewLockGate(lcStore)))
	extractions := extraction.Service(cfg, pool, cache, svclc.NewLockGate(lcStore), m, log)
	scan := scanJob(cfg, pool, cache, crypto, objects, sealed, m, log)
	sweep := svcdoc.NewByteSweep(int(r.EncryptionBatch), postgres.NewTransactor(pool), pgdoc.NewStore(pool), objects, log)
	held := cfg.Process.RestoreHold
	return []*job.Loop{
		job.NewLoop("stage_retry", retry.RunOnce, r.LoopInterval, r.LoopPassBudget, log).WithMetrics(m).WithHold(held).WithStaleAfter(loopStaleAfter).WithGrace(cfg.Process.ShutdownGrace),
		job.NewLoop("document_encryption", encryption.RunOnce, r.LoopInterval, r.LoopPassBudget, log).WithMetrics(m).WithHold(held).WithStaleAfter(loopStaleAfter).WithGrace(cfg.Process.ShutdownGrace),
		job.NewLoop("extraction", extractions.RunOnce, r.LoopInterval, r.LoopPassBudget, log).WithMetrics(m).WithHold(held).WithStaleAfter(loopStaleAfter).WithGrace(cfg.Process.ShutdownGrace),
		job.NewLoop("document_scan", scan.RunOnce, r.LoopInterval, r.LoopPassBudget, log).WithMetrics(m).WithHold(held).WithStaleAfter(loopStaleAfter).WithGrace(cfg.Process.ShutdownGrace),
		job.NewLoop("document_byte_sweep", sweep.RunOnce, r.LoopInterval, r.LoopPassBudget, log).WithMetrics(m).WithHold(held).WithStaleAfter(loopStaleAfter).WithGrace(cfg.Process.ShutdownGrace),
	}, nil
}

func scanJob(cfg *config.Config, pool *pgcommon.Pool, cache port.Cache, crypto *outenc.Keys, objects *objectstore.Store,
	sealed port.SealedObjects, m port.Metrics, log port.Logger,
) *svcdoc.ScanJob {
	r := cfg.Rules
	p := cfg.Peers["DOCUMENT_SCAN"]
	client := documentscan.New(peer.New(documentscan.Dependency, p.BaseURL, nil, peer.WithMetrics(m)), p.Timeout(""))
	return svcdoc.NewScanJob(svcdoc.ScanJobConfig{
		Batch: int(r.EncryptionBatch), Lease: r.EncryptionLease, StatusAfter: r.ScanStatusAfter, AttemptTimeout: r.ScanAttemptTimeout,
		Policy: lifecycle.RetryPolicy{Base: r.EngineRetryBase, Cap: r.EngineRetryCap, Jitter: r.EngineRetryJitter},
		Bucket: cfg.Storage.DocumentBucket,
	}, postgres.NewTransactor(pool), pgdoc.NewStore(pool), objects, objects, client,
		scanVerdicts(cfg, pool, cache, crypto, sealed, m, log), log).WithMetrics(m).WithFiles(pgdoc.NewStore(pool).Files())
}

func scanVerdicts(cfg *config.Config, pool *pgcommon.Pool, cache port.Cache, crypto *outenc.Keys, sealed port.SealedObjects,
	m port.Metrics, log port.Logger,
) *svcdoc.ScanVerdicts {
	gate := svclc.NewLockGate(pglc.NewStore(pool))
	authoring := authoringService(cfg, pool, cache, crypto, sealed, m, gate)
	return svcdoc.NewScanVerdicts(postgres.NewTransactor(pool), pgdoc.NewStore(pool), gate, pgevidence.NewLog().WithMetrics(m),
		postgres.NewOutbox(), m, log, int(cfg.Rules.ScanMaxAttempts)).WithAuthoring(authoring).
		WithFiles(pgdoc.NewStore(pool).Files(), authoring)
}

func authoringService(cfg *config.Config, pool *pgcommon.Pool, cache port.Cache, crypto *outenc.Keys, sealed port.SealedObjects,
	m port.Metrics, gate svclc.Gate,
) *svcauth.Authoring {
	lcStore := pglc.NewStore(pool)
	gen := cfg.Peers["LLM_GENERATION"]
	store := pgauth.NewStore(pool)
	acl := cfg.Peers["TENDER_ACL"]
	artifacts := svcseal.NewArtifacts(pgseal.NewStore(pool), nil, nil, pgevidence.NewLog().WithMetrics(m)).WithApprovals(sealed, pgidem.NewStore())
	return svcauth.New(svcauth.Deps{
		Tx: postgres.NewTransactor(pool), Store: store, Reads: store, Tenders: gate,
		Engine: engine.Client(cfg, m), Evidence: pgevidence.NewLog().WithMetrics(m), Outbox: postgres.NewOutbox(),
		Cache: cache, Crypto: crypto, Profiles: extraction.Profiles(cfg, cache, m),
		Generation: generation.New(peer.New("llm-generation", gen.BaseURL, nil, peer.WithMetrics(m)), gen.Timeout("START"), gen.Timeout("READ")),
		Failures:   svclc.NewRecorder(lcStore, pgevidence.NewLog().WithMetrics(m), "authoring"),
		Artifacts:  artifacts, ArtifactSeals: artifacts,
		Grants: tenderacl.New(peer.New("tender-acl", acl.BaseURL, nil, peer.WithMetrics(m)), acl.Timeout("CHECK"), acl.Timeout("LIST"), acl.Timeout("WRITE")),
	})
}

func stages(pool *pgcommon.Pool, lcStore *pglc.Store, m port.Metrics) *svcauth.Stages {
	return svcauth.NewStages(pgauth.NewStore(pool), svclc.NewLockGate(lcStore), pgevidence.NewLog().WithMetrics(m), postgres.NewOutbox())
}

// moduleEventHandlers builds the modules' inbound handlers; their stores write through the inbox transaction.
func moduleEventHandlers(cfg *config.Config, pool *pgcommon.Pool, cache port.Cache, crypto *outenc.Keys, sealed port.SealedObjects,
	m port.Metrics, log port.Logger,
) moduleHandlers {
	lcStore := pglc.NewStore(pool)
	trigger := svclc.NewExtractionTrigger(lcStore, extraction.Entitlements(cfg, cache, m), cfg.Rules.ExtractionCoalesceWindow)
	stageTriggers := svclc.NewStageTriggers(postgres.NewTransactor(pool), lcStore, extraction.Profiles(cfg, cache, m), postgres.NewOutbox(), log)
	gen, acl := cfg.Peers["LLM_GENERATION"], cfg.Peers["TENDER_ACL"]
	withM := peer.WithMetrics(m)
	grants := tenderacl.New(peer.New("tender-acl", acl.BaseURL, nil, withM), acl.Timeout("CHECK"), acl.Timeout("LIST"), acl.Timeout("WRITE"))
	gate := svclc.NewLockGate(lcStore).WithGrantList(grants)
	ingest := svcdoc.NewIngestEvents(postgres.NewTransactor(pool), gate, pgdoc.NewStore(pool), grants,
		pgevidence.NewLog().WithMetrics(m), postgres.NewOutbox(), trigger, m, log)
	completions := svcdoc.NewCompletions(svcdoc.CompletionDeps{
		Tx: postgres.NewTransactor(pool), Tenders: gate, Dates: svclc.NewDates(lcStore, postgres.NewOutbox()),
		Keys:     pgdoc.NewStore(pool),
		Reader:   generation.New(peer.New("llm-generation", gen.BaseURL, nil, withM), gen.Timeout("START"), gen.Timeout("READ")),
		Profiles: extraction.Profiles(cfg, cache, m), Crypto: crypto, Evidence: pgevidence.NewLog().WithMetrics(m),
		Outbox: postgres.NewOutbox(), Metrics: m, Log: log,
	})
	workflow := svclc.NewWorkflowEvents(lcStore, lcStore, pgevidence.NewLog().WithMetrics(m), m, log).
		WithDeliverables(stages(pool, lcStore, m))
	wfChecks, memberChecks := consumer.GrantCheckHandlers(svclc.NewGrantChecks(postgres.NewTransactor(pool), lcStore, grants,
		engine.Client(cfg, m), postgres.NewOutbox()))
	authoring := authoringService(cfg, pool, cache, crypto, sealed, m, gate)
	connectors := svcseal.NewConnectorIntake(svcseal.ConnectorIntakeDeps{
		Idem: pgidem.NewStore(), Profiles: extraction.Profiles(cfg, cache, m), Crypto: crypto,
		Failures: svclc.NewRecorder(lcStore, pgevidence.NewLog().WithMetrics(m), "workflow_events"),
	})
	ingest.WithAuthoring(authoring).WithStageTriggers(stageTriggers)
	completions.WithStageTriggers(stageTriggers)
	return moduleHandlers{
		"wf_workflow": consumer.Merge(consumer.WorkflowHandlers(workflow), consumer.AuthoringWorkflowHandlers(authoring), wfChecks, consumer.ConnectorHandlers(connectors)),
		"membership": consumer.Merge(consumer.MembershipHandlers(), consumer.AuthoringMembershipHandlers(authoring), memberChecks,
			consumer.DepartureHandlers(svclc.NewDepartureEvents(lcStore, pgevidence.NewLog().WithMetrics(m)))),
		"llm_document": consumer.IngestHandlers(ingest),
		"documentscan": consumer.ScanHandlers(scanVerdicts(cfg, pool, cache, crypto, sealed, m, log)),
		"llm_generation": consumer.Merge(consumer.CompletionHandlers(completions.WithDependents(authoring)),
			consumer.AuthoringGenerationHandlers(authoring), consumer.RiskCompletionHandlers(riskProfile(cfg, pool, cache, crypto, m, gate))),
		"companyrecords": consumer.CompanyRecordsHandlers(svccomm.NewCopies(pgcomm.NewStore(pool), pgdoc.NewStore(pool))),
	}
}

// riskProfile is the Risk Profile computation that an extraction's committed Key Tender Information version triggers.
func riskProfile(cfg *config.Config, pool *pgcommon.Pool, cache port.Cache, crypto *outenc.Keys, m port.Metrics, gate svclc.Gate) *svcseal.Risk {
	lcStore := pglc.NewStore(pool)
	tx := postgres.NewTransactor(pool)
	evlog := pgevidence.NewLog().WithMetrics(m)
	profiles := extraction.Profiles(cfg, cache, m)
	keys := svcdoc.NewKeys(tx, gate, svclc.NewDates(lcStore, postgres.NewOutbox()), pgdoc.NewStore(pool), profiles, crypto, evlog)
	return svcseal.NewRisk(svcseal.RiskDeps{
		Tx: tx, Store: pgseal.NewStore(pool), Keys: keys, Tenders: gate, Profiles: profiles, Scorer: svcseal.BoundsScorer{},
		Evidence: evlog, Outbox: postgres.NewOutbox(),
	})
}
