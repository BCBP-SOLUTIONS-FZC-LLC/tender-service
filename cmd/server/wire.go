package main

import (
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/engine"
	httpadapter "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/catalog"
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

func handlers(cfg *config.Config, pool *pgcommon.Pool, cache port.Cache, log port.Logger) *httpadapter.Handlers {
	acl := cfg.Peers["TENDER_ACL"]
	cat := cfg.Peers["CATALOG"]
	grants := tenderacl.New(peer.New("tender_acl", acl.BaseURL, nil), acl.Timeout("CHECK"))
	depts := catalog.NewDepartments(peer.New("catalog", cat.BaseURL, nil), cache, cat.Timeout(""))

	crypto := transit.New(peer.New("transit", cfg.Storage.OpenBaoAddr, nil), transit.Config{
		Mount: cfg.Storage.TransitMount, ErasureKeyTemplate: cfg.Storage.ErasureKeyTemplate,
		AuthRole: cfg.Storage.OpenBaoAuthRole, TokenFile: string(cfg.Storage.OpenBaoTokenFile), Timeout: time.Second,
	})
	store := pglc.NewStore(pool)
	writes := write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore())
	access := svclc.NewAccess(depts, grants, store)
	tenders := svclc.NewTenders(access, store, pgevidence.NewLog(), postgres.NewOutbox(), writes, crypto).
		WithEngine(engine.StageRetry(cfg, pool, log))

	def := cfg.Peers["WORKFLOW_DEFINITION"]
	catalog := workflow.NewDefinition(peer.New("workflow_definition", def.BaseURL, nil), def.Timeout(""))
	bindings := svclc.NewBindings(postgres.NewTransactor(pool), store, catalog, pgevidence.NewLog())

	return &httpadapter.Handlers{
		Tenders:  &httpadapter.TenderHandlers{Tenders: tenders},
		Bindings: &httpadapter.BindingHandlers{Bindings: bindings},
		Failures: &httpadapter.FailureHandlers{Failures: svclc.NewFailures(access, store, writes, pgevidence.NewLog(), crypto)},
	}
}
