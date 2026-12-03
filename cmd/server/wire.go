package main

import (
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/engine"
	httpadapter "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	lifecyclehttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/catalog"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/orgmembership"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/tenderacl"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/transit"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/workflow"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func routes(cfg *config.Config, pool *pgcommon.Pool, cache port.Cache, logger port.Logger) httpadapter.Routes {
	acl := cfg.Peers["TENDER_ACL"]
	cat := cfg.Peers["CATALOG"]
	org := cfg.Peers["ORG_MEMBERSHIP"]
	grants := tenderacl.New(peer.New("tender_acl", acl.BaseURL, nil), acl.Timeout("CHECK"), acl.Timeout("LIST"), acl.Timeout("WRITE"))
	depts := catalog.NewDepartments(peer.New("catalog", cat.BaseURL, nil), cache, cat.Timeout(""))

	crypto := transit.New(peer.New("transit", cfg.Storage.OpenBaoAddr, nil), transit.Config{
		Mount: cfg.Storage.TransitMount, ErasureKeyTemplate: cfg.Storage.ErasureKeyTemplate,
		AuthRole: cfg.Storage.OpenBaoAuthRole, TokenFile: string(cfg.Storage.OpenBaoTokenFile), Timeout: time.Second,
	})
	def := cfg.Peers["WORKFLOW_DEFINITION"]
	definition := workflow.NewDefinition(peer.New("workflow_definition", def.BaseURL, nil), def.Timeout(""))

	tx := postgres.NewTransactor(pool)
	log := pgevidence.NewLog()
	store := pglc.NewStore(pool)
	writes := write.NewRunner(tx, pgidem.NewStore())
	access := svclc.NewAccess(depts, grants, store)
	lifecycle := lifecyclehttp.Services{
		Tenders: svclc.NewTenders(access, store, log, postgres.NewOutbox(), writes, crypto).
			WithEngine(engine.StageRetry(cfg, pool, logger)),
		Bindings: svclc.NewBindings(tx, store, definition, log),
		Failures: svclc.NewFailures(access, store, writes, log, crypto),
		Grants: svclc.NewGrants(svclc.GrantDeps{
			Store: store, ACL: grants, Engine: engine.Client(cfg), Writes: writes, Tx: tx, Evidence: log,
			Outbox: postgres.NewOutbox(), Cache: cache, Crypto: crypto, Log: logger,
		}),
		Sharing: svclc.NewSharing(access, tx, store, orgmembership.NewDepartments(peer.New("org_membership", org.BaseURL, nil), cache, org.Timeout("")), log, postgres.NewOutbox(), cache),
	}
	return httpadapter.Routes{User: lifecyclehttp.Routes(lifecycle)}
}
