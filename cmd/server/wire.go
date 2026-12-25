package main

import (
	"context"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/engine"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/extraction"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/rendering"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/storage"

	httpadapter "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	authoringhttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/authoring"
	commercialhttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/commercial"
	documentshttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/documents"
	lifecyclehttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/lifecycle"
	procurementhttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/procurement"
	sealinghttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/catalog"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/companyrecords"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/encryption"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/generation"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/ingestion"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/orgmembership"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/platformsealing"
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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/workflow"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	domlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/ratelimit"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func routes(ctx context.Context, cfg *config.Config, pool *pgcommon.Pool, cache port.Cache, m port.Metrics, logger port.Logger, sealing *platformsealing.Set, crypto *encryption.Keys) (httpadapter.Routes, error) {
	acl := cfg.Peers["TENDER_ACL"]
	cat := cfg.Peers["CATALOG"]
	org := cfg.Peers["ORG_MEMBERSHIP"]
	withM := peer.WithMetrics(m)
	grants := tenderacl.New(peer.New("tender-acl", acl.BaseURL, nil, withM), acl.Timeout("CHECK"), acl.Timeout("LIST"), acl.Timeout("WRITE"))
	depts := catalog.NewDepartments(peer.New("catalog", cat.BaseURL, nil, withM), cache, cat.Timeout("")).WithMetrics(m)
	roles := catalog.NewRoles(peer.New("catalog", cat.BaseURL, nil, withM), cache, cat.Timeout(""))

	def := cfg.Peers["WORKFLOW_DEFINITION"]
	definition := workflow.NewDefinition(peer.New("workflow-definition", def.BaseURL, nil, withM), def.Timeout(""))

	tx := postgres.NewTransactor(pool)
	log := pgevidence.NewLog().WithMetrics(m)
	store := pglc.NewStore(pool)
	keys := pgidem.NewStore()
	writes := write.NewRunner(tx, keys).WithMetrics(m)
	client := engine.Client(cfg, m)
	access := svclc.NewAccess(depts, grants, store).WithSteps(client)
	trigger := svclc.NewExtractionTrigger(store, extraction.Entitlements(cfg, cache, m), cfg.Rules.ExtractionCoalesceWindow)
	tenders := svclc.NewTenders(access, store, log, postgres.NewOutbox(), writes, crypto).WithMailLinks(store)
	stages := svcauth.NewStages(pgauth.NewStore(pool), svclc.NewGate(tenders), log, postgres.NewOutbox())
	retry := engine.StageRetry(cfg, pool, m, logger).WithDeliverables(stages)
	tenders.WithEngine(retry).WithExtractions(trigger).WithMetrics(m).WithDeliverables(stages).WithGrantList(grants)
	grantSvc := svclc.NewGrants(svclc.GrantDeps{
		Store: store, ACL: grants, Engine: client, Writes: writes, Tx: tx, Evidence: log,
		Outbox: postgres.NewOutbox(), Cache: cache, Crypto: crypto, Log: logger,
		Lease: cfg.Process.RequestDeadline,
	})
	departments := orgmembership.NewDepartments(peer.New("org-membership", org.BaseURL, nil, withM), cache, org.Timeout("")).WithMetrics(m)
	sharing := svclc.NewSharing(access, tx, store, departments, log, postgres.NewOutbox(), cache)
	profiles := extraction.Profiles(cfg, cache, m)
	lifecycle := lifecyclehttp.Services{
		Tenders: tenders,
		Assignment: svclc.NewAssignment(tenders, store, definition, profiles, extraction.Entitlements(cfg, cache, m), stages, retry,
			cfg.Process.RequestDeadline),
		Bindings:    svclc.NewBindings(tx, store, definition, log),
		Failures:    svclc.NewFailures(access, store, writes, log, crypto).WithExtractions(trigger),
		Sharing:     sharing,
		Privacy:     svclc.NewPrivacy(svclc.PrivacyDeps{Tx: tx, Store: store, Evidence: log, Outbox: postgres.NewOutbox(), Writes: writes}),
		Grants:      grantSvc,
		Restriction: svclc.NewRestriction(tenders, grantSvc, sharing, access, keys),
		Internal:    svclc.NewInternal(tx, store, postgres.NewOutbox(), grants),
		Dashboard:   svclc.NewDashboard(access, store, client, cache).WithMetrics(m),
		Callers: lifecyclehttp.Callers{
			Delegation: cfg.Callers.Delegation, Operator: cfg.Callers.Operator,
			NotificationRouter: cfg.Callers.NotificationRouter, NotificationDispatcher: cfg.Callers.NotificationDispatcher,
			TenderReporting: cfg.Callers.TenderReporting, CompanyRecords: cfg.Callers.CompanyRecords,
		},
	}
	objects, err := storage.Objects(ctx, cfg)
	if err != nil {
		return httpadapter.Routes{}, err
	}
	lifecycle.Exports = svclc.NewSubjectExports(svclc.SubjectExportDeps{Tx: tx, Store: store, RecordKeys: crypto, Objects: objects, Metrics: m})
	ing := cfg.Peers["INGESTION"]
	docStore := pgdoc.NewStore(pool)
	tenders.WithCitations(docStore)
	docs := documentshttp.Services{
		Documents: svcdoc.New(
			svcdoc.Config{DocumentMaxBytes: cfg.Rules.DocumentMaxBytes, ArchiveMaxBytes: cfg.Rules.ArchiveMaxBytes},
			svclc.NewGate(tenders), docStore, objects, profiles, log, postgres.NewOutbox(), writes,
		).WithKeys(crypto).WithLogger(logger).WithMetrics(m),
		Versions: svcdoc.NewVersions(svclc.NewGate(tenders), docStore, docStore, objects, log, postgres.NewOutbox(), writes, crypto, cfg.Process.RequestDeadline).
			WithExtractions(trigger).WithKeys(crypto).WithLogger(logger).WithMetrics(m),
		Roles: svcdoc.NewRoles(tx, svclc.NewGate(tenders), docStore, profiles,
			ingestion.New(peer.New("ingestion", ing.BaseURL, nil, withM), ing.Timeout("")), log, postgres.NewOutbox(), writes,
			cfg.Process.RequestDeadline).WithMetrics(m),
		Extractions: extraction.Service(cfg, pool, cache, svclc.NewGate(tenders), m, logger),
		Keys:        svcdoc.NewKeys(tx, svclc.NewGate(tenders), svclc.NewDates(store, postgres.NewOutbox()), docStore, profiles, crypto, log),
		Log:         logger,
	}
	authStore := pgauth.NewStore(pool)
	lifecycle.Reporting = svclc.NewReporting(tx, store, authStore, pgcomm.NewStore(pool))
	lifecycle.Register = svclc.NewRegister(tx, store)
	gen, tok, cr := cfg.Peers["LLM_GENERATION"], cfg.Peers["TOKEN_SERVICE"], cfg.Peers["COMPANY_RECORDS"]
	counter, _ := cache.(port.Counter)
	lifecycle.TenantExports = svclc.NewTenantExports(svclc.TenantExportDeps{
		Tx: tx, Store: store, Objects: objects, RecordKeys: crypto, Crypto: crypto, Outbox: postgres.NewOutbox(),
		Limiter: ratelimit.New(counter).WithMetrics(m), PerMinute: cfg.Limits.ExportDownloadPerExport,
		LinkBaseURL: cfg.Rules.ExportLinkBaseURL, Window: cfg.Rules.ExportWindow, Writes: writes, Metrics: m,
	})
	artifacts := svcseal.NewArtifacts(pgseal.NewStore(pool), objects, crypto, log).WithTemplates(rendering.Templates(cfg, pool, cache, m))
	stages.WithArtifacts(artifacts)
	authoring := authoringhttp.Services{
		Reads: svcauth.NewReads(svcauth.ReadsDeps{
			Store: authStore, Tenders: svclc.NewGate(tenders), Engine: client, Grants: grants, Profiles: profiles,
			Objects: objects, Crypto: crypto, Artifacts: artifacts, Keys: crypto, Metrics: m,
		}),
		Log: logger,
		Authoring: svcauth.New(svcauth.Deps{
			Tx: tx, Store: authStore, Reads: authStore, Tenders: svclc.NewGate(tenders), Engine: client, Grants: grants,
			Memberships: departments, Directory: departments, Profiles: profiles, Objects: objects, Crypto: crypto, Cache: cache, Evidence: log, Outbox: postgres.NewOutbox(),
			Writes: writes, Lease: cfg.Process.RequestDeadline, FileMaxBytes: cfg.Rules.DocumentMaxBytes,
			Steps: client, Catalog: definition, Failures: svclc.NewRecorder(store, log, "authoring"), Artifacts: artifacts,
			Keys: docs.Keys, Terms: docs.Keys, Metrics: m, Log: logger, Promotions: authStore, Citations: docStore,
			Promoter:     companyrecords.New(peer.New("company-records", cr.BaseURL, nil, withM), cr.Timeout("READ")).WithWriteTimeout(cr.Timeout("WRITE")),
			Generation:   generation.New(peer.New("llm-generation", gen.BaseURL, nil, withM), gen.Timeout("START"), gen.Timeout("READ")),
			Principals:   token.New(peer.New("token-service", tok.BaseURL, nil, withM), cache, tok.Timeout("")).WithMetrics(m),
			Entitlements: extraction.Entitlements(cfg, cache, m), Limiter: ratelimit.New(counter).WithMetrics(m),
			GenerationLimit: ratelimit.Limit{PerUser: cfg.Limits.Generation.PerUser, PerTenant: cfg.Limits.Generation.PerTenant},
			RenderLimit:     ratelimit.Limit{PerUser: cfg.Limits.Render.PerUser, PerTenant: cfg.Limits.Render.PerTenant},
		}),
	}
	stageTriggers := svclc.NewStageTriggers(tx, store, profiles, postgres.NewOutbox(), logger)
	docs.Roles.WithStageTriggers(stageTriggers)
	docs.Documents.WithAuthoring(authoring.Authoring).WithStageTriggers(stageTriggers).
		WithLimiter(ratelimit.New(counter).WithMetrics(m), ratelimit.Limit{PerUser: cfg.Limits.UploadURL.PerUser, PerTenant: cfg.Limits.UploadURL.PerTenant})
	docs.Extractions.WithLimiter(ratelimit.New(counter).WithMetrics(m), ratelimit.Limit{PerUser: cfg.Limits.Extraction.PerUser, PerTenant: cfg.Limits.Extraction.PerTenant})
	docs.Roles.WithAuthoring(authoring.Authoring)
	docs.Versions.WithAuthoring(authoring.Authoring)
	docs.Addenda = svcdoc.NewAddenda(svclc.NewGate(tenders), docStore, docStore, docStore, lifecycle.Assignment,
		svclc.NewDates(store, postgres.NewOutbox()), log, writes)
	tenders.WithClassification(profiles, docs.Addenda, authoring.Authoring)
	lifecycle.Steps = svclc.NewSteps(tenders, client, client, authoring.Authoring, profiles, cache, cfg.Process.RequestDeadline).
		WithDecisionSteps(pgseal.NewStore(pool))
	decisions := svcseal.NewDecisions(svcseal.DecisionDeps{
		Tx: tx, Store: pgseal.NewStore(pool), Tenders: svclc.NewGate(tenders), Moves: tenders, Roles: authoring.Authoring, Engine: client,
		Steps: client, Failures: svclc.NewRecorder(store, log, "sealing"), Cited: docStore, Refs: pgseal.NewStore(pool),
		Entitlements: extraction.Entitlements(cfg, cache, m), Grants: grants, Profiles: profiles, Sealer: sealing.Records,
		Crypto:   crypto,
		Evidence: log, Outbox: postgres.NewOutbox(), Writes: writes, Lease: cfg.Process.SealingRequestDeadline,
		TenantRoles: roles, RoleHolders: departments,
	}).WithStageTriggers(stageTriggers)
	sealed, err := storage.Sealed(ctx, cfg)
	if err != nil {
		return httpadapter.Routes{}, err
	}
	sealStore := pgseal.NewStore(pool)
	artifactSvc := svcseal.NewArtifactService(svcseal.ArtifactDeps{
		Tx: tx, Store: sealStore, Decisions: sealStore, Tenders: svclc.NewGate(tenders), Handoff: authoring.Authoring, Roles: authoring.Authoring,
		Artifacts: artifacts, Returnables: docs.Keys, Cited: docStore, Engine: client, Steps: client, Objects: objects, Sealed: sealed,
		Crypto: crypto, Keys: crypto, RecordKeys: crypto, Signatures: storage.Signatures(cfg, m), PDF: sealing.PDFs, Evidence: log, Outbox: postgres.NewOutbox(),
		Writes: writes, Idempotency: keys, Limiter: ratelimit.New(counter).WithMetrics(m),
		RenderLimit: ratelimit.Limit{PerUser: cfg.Limits.Render.PerUser, PerTenant: cfg.Limits.Render.PerTenant},
		LockYears:   int(cfg.Rules.ArtifactLockYears), Lease: cfg.Process.SealingRequestDeadline, Metrics: m, Log: logger,
	})
	tenders.WithDecisions(decisions)
	lifecycle.Failures.WithDecisionSteps(decisions).
		WithReplay(domlc.OpDocumentEncryption, svcdoc.NewEncryptionReplay(docStore).WithFiles(docStore.Files())).
		WithReplay(domlc.OpArchiveExpansion, svcdoc.NewArchiveReplay(docStore))
	lifecycle.Reject = decisions.Reject
	responses := svcseal.NewResponses(svcseal.ResponseDeps{
		Tx: tx, Store: pgseal.NewStore(pool), Refs: pgseal.NewStore(pool), Tenders: svclc.NewGate(tenders), Moves: tenders, Reader: client,
		Engine: client, Profiles: profiles, Failures: svclc.NewRecorder(store, log, "counterparty_response"), Crypto: crypto, Evidence: log,
		Outbox: postgres.NewOutbox(), Writes: writes, Log: logger, Metrics: m, Cited: docStore,
	})
	lifecycle.Failures.WithResponseAnswers(responses)
	risk := svcseal.NewRisk(svcseal.RiskDeps{
		Tx: tx, Store: pgseal.NewStore(pool), Keys: docs.Keys, Tenders: svclc.NewGate(tenders), Profiles: profiles, Scorer: svcseal.BoundsScorer{},
		Evidence: log, Outbox: postgres.NewOutbox(), Writes: writes,
	})
	docs.Keys.WithRisk(risk, logger)
	compliance := svccomm.NewCompliance(svccomm.ComplianceDeps{
		Tx: tx, Store: pgcomm.NewStore(pool), Tenders: svclc.NewGate(tenders), Crypto: crypto, Evidence: log, Writes: writes, Log: logger,
		Risk: risk,
	})
	settings := svccomm.NewSettings(svccomm.SettingsDeps{
		Tx: tx, Store: pgcomm.NewStore(pool), Tenders: svclc.NewGate(tenders), Departments: departments, Profiles: profiles, Evidence: log,
		Crypto: crypto, Outbox: postgres.NewOutbox(), Roles: roles, Log: logger,
	})
	serviceStages := svclc.NewServiceStages(lifecycle.Assignment,
		token.New(peer.New("token-service", tok.BaseURL, nil, withM), cache, tok.Timeout("")).WithMetrics(m),
		svclc.NewRecorder(store, log, "procurement"))
	invitations := svccomm.NewInvitations(svccomm.InvitationDeps{
		Tx: tx, Store: pgcomm.NewStore(pool), Packages: pgproc.NewStore(pool), Documents: docStore, Tenders: svclc.NewGate(tenders),
		SysDepts: depts, Evidence: log, Writes: writes,
	})
	securities := svccomm.NewSecurities(svccomm.SecurityDeps{
		Tx: tx, Store: pgcomm.NewStore(pool), Documents: docStore, Tenders: svclc.NewGate(tenders), Evidence: log,
		Outbox: postgres.NewOutbox(), Writes: writes,
	})
	pricing := svccomm.NewPricing(svccomm.PricingDeps{
		Tx: tx, Store: pgcomm.NewStore(pool), Documents: docs.Documents.Source(), Cited: docStore, Keys: docs.Keys, RecordKeys: crypto,
		Objects: objects, Tenders: svclc.NewGate(tenders), Evidence: log, Writes: writes, Lease: cfg.Process.RequestDeadline,
	})
	packages := svcproc.NewPackages(svcproc.PackageDeps{
		Tx: tx, Store: pgproc.NewStore(pool), Issues: sealStore, Tenders: svclc.NewGate(tenders), SysDepts: depts, Departments: departments,
		Profiles: profiles, Stages: serviceStages, Invitations: invitations, Evidence: log, Writes: writes,
	})
	workLists := svcproc.NewWorkLists(svcproc.WorkListDeps{
		Store: pgproc.NewStore(pool), Tenders: svclc.NewGate(tenders), SysDepts: depts, Profiles: profiles, Grants: grants,
		FlagHours: cfg.Rules.VendorIssueFlagHours, Horizon: cfg.Rules.WorkListHorizon,
	})
	postBids := svcproc.NewPostBids(svcproc.PostBidDeps{
		Tx: tx, Store: pgproc.NewPostBidStore(pool), Tenders: svclc.NewGate(tenders), Crypto: crypto, Evidence: log, Writes: writes,
	})
	outcomes := svccomm.NewOutcomes(svccomm.OutcomeDeps{
		Store: pgcomm.NewStore(pool), Tenders: svclc.NewGate(tenders), Evidence: log, Outbox: postgres.NewOutbox(),
	})
	tenders.WithClosedHook(packages).WithClosedHook(securities).WithOutcomeHook(outcomes).WithPackages(packages)
	lifecycle.Restriction.WithHook(outcomes)
	decisions.WithSelector(packages).WithSecurities(securities)
	responses.WithConditions(postBids).WithSecurities(securities, docs.Keys).WithOutcomes(outcomes)
	lifecycle.Failures.WithStageStarts(serviceStages, packages)
	decisions.WithStageStarts(serviceStages)
	if config.DeployedPhase >= 2 {
		artifactSvc.WithPackageStages(packages).WithPricing(pricing)
		decisions.WithPricing(pricing)
	}
	partners := svccomm.NewPartners(svccomm.PartnerDeps{
		Tx: tx, Store: pgcomm.NewStore(pool), Tenders: svclc.NewGate(tenders), Crypto: crypto, Evidence: log, Writes: writes,
	})
	docs.Documents.WithOffers(packages).WithPartners(partners).WithTenantDocuments(docStore, depts)
	docs.Handovers = svcdoc.NewHandovers(docs.Documents, store, docStore, svclc.NewGate(tenders),
		companyrecords.New(peer.New("company-records", cr.BaseURL, nil, withM), cr.Timeout("READ")).WithWriteTimeout(cr.Timeout("WRITE")), crypto)
	docs.Callers = documentshttp.Callers{CompanyRecords: cfg.Callers.CompanyRecords, MailIntake: cfg.Callers.MailIntake}
	docs.DeployedPhase = config.DeployedPhase
	submissionDeps := svcseal.SubmissionDeps{
		Tx: tx, Store: sealStore, Tenders: svclc.NewGate(tenders), Moves: tenders, Roles: authoring.Authoring, Authoring: authoring.Authoring,
		Keys: docs.Keys, Returnables: docs.Keys, Cited: docStore, Addenda: docStore, Sealer: sealing.Records, RecordKeys: crypto,
		Sealed: sealed, Evidence: log, Packages: packages,
		Outbox: postgres.NewOutbox(), Writes: writes, LockYears: int(cfg.Rules.ArtifactLockYears), Lease: cfg.Process.SealingRequestDeadline,
		Metrics: m, Log: logger,
	}
	var packagingSvc *svccomm.Packaging
	var packageDeps *svccomm.PackagingDeps
	if config.DeployedPhase >= 2 {
		submissionDeps.Partners = partners
		packageStore := pgcomm.NewPackageStore(pgcomm.NewStore(pool))
		packageObjects, err := storage.Packages(ctx, cfg)
		if err != nil {
			return httpadapter.Routes{}, err
		}
		submissionDeps.PackageReader, submissionDeps.PackageObjects = packageStore, packageObjects
		packageDeps = &svccomm.PackagingDeps{
			Tx: tx, Store: packageStore, Tenders: svclc.NewGate(tenders), Keys: docs.Keys, Profiles: profiles, Objects: packageObjects,
			RecordKeys: crypto, Evidence: log, Writes: writes, Log: logger, MaxFiles: int(cfg.Rules.PackageMaxFiles), MaxBytes: cfg.Rules.PackageMaxBytes, Metrics: m,
		}
	}
	submissions := svcseal.NewSubmissions(submissionDeps)
	if packageDeps != nil {
		packageDeps.Checks = submissions
		packagingSvc = svccomm.NewPackaging(*packageDeps)
	}
	return httpadapter.Join(lifecyclehttp.Routes(lifecycle), documentshttp.Routes(docs), authoringhttp.Routes(authoring),
		sealinghttp.Routes(sealinghttp.Services{Decisions: decisions, Artifacts: artifactSvc, Responses: responses, Risk: risk,
			Submissions: submissions, Packages: procurementhttp.IssuedPackage(packages)}),
		commercialhttp.Routes(commercialhttp.Services{Compliance: compliance, Settings: settings, Invitations: invitations,
			Securities: securities, Pricing: pricing, Outcomes: outcomes, Partners: partners, Packaging: packagingSvc}),
		procurementhttp.Routes(procurementhttp.Services{Packages: packages, WorkLists: workLists, PostBids: postBids})), nil
}
