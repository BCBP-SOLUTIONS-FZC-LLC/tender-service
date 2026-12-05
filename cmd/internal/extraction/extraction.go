// Package extraction builds the Key Tender Information extraction service for the server and the worker.
package extraction

import (
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/domainprofile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/entitlements"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/generation"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const job = "kti_extraction"

// Entitlements is the cached Entitlements client of §11.5.
func Entitlements(cfg *config.Config, cache port.Cache, m port.Metrics) *entitlements.Client {
	p := cfg.Peers["ENTITLEMENTS"]
	return entitlements.New(peer.New("entitlements", p.BaseURL, nil, peer.WithMetrics(m)), cache, p.Timeout("")).WithMetrics(m)
}

// Profiles is the cached Domain Profile client of §11.3.
func Profiles(cfg *config.Config, cache port.Cache, m port.Metrics) *domainprofile.Client {
	p := cfg.Peers["DOMAIN_PROFILE"]
	return domainprofile.New(peer.New("domain-profile", p.BaseURL, nil, peer.WithMetrics(m)), cache, p.Timeout("READ")).WithMetrics(m)
}

// Service serves the request route through tenders, and the loop when tenders is a lock gate.
func Service(cfg *config.Config, pool *pgcommon.Pool, cache port.Cache, tenders svclc.Gate, m port.Metrics, log port.Logger) *svcdoc.Extractions {
	r, gen := cfg.Rules, cfg.Peers["LLM_GENERATION"]
	lcStore, tx := pglc.NewStore(pool), postgres.NewTransactor(pool)
	return svcdoc.NewExtractions(svcdoc.ExtractionConfig{
		Batch: int(r.ExtractionBatch), Lease: r.ExtractionLease, Window: r.ExtractionCoalesceWindow,
		Policy: lifecycle.RetryPolicy{Base: r.ExtractionRetryBase, Cap: r.EngineRetryCap, MaxTries: int(r.EngineRetryMaxAttempts)},
	}, svcdoc.ExtractionDeps{
		Tx: tx, Tenders: tenders, Requests: lcStore, Entitlements: Entitlements(cfg, cache, m), Profiles: Profiles(cfg, cache, m),
		Keys: pgdoc.NewStore(pool), Extractor: generation.New(peer.New("llm-generation", gen.BaseURL, nil, peer.WithMetrics(m)), gen.Timeout("START"), gen.Timeout("READ")),
		Failures: svclc.NewRecorder(lcStore, pgevidence.NewLog().WithMetrics(m), job),
		Writes:   write.NewRunner(tx, pgidem.NewStore()).WithMetrics(m), Log: log,
	}).WithMetrics(m)
}
