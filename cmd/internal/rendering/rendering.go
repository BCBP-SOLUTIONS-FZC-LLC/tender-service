// Package rendering wires the render of an artifact with a company's template for the programs that render.
package rendering

import (
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/converter"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/domainprofile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
)

// maxFilled bounds a filled template: the largest template and the text of its Sections.
const maxFilled = 64 << 20

func Templates(cfg *config.Config, pool *pgcommon.Pool, cache port.Cache, m port.Metrics) svcseal.TemplateDeps {
	p := cfg.Peers["DOMAIN_PROFILE"]
	service := peer.New("domain-profile", p.BaseURL, nil, peer.WithMetrics(m))
	return svcseal.TemplateDeps{
		Profiles:  domainprofile.New(service, cache, p.Timeout("READ")).WithMetrics(m),
		Files:     domainprofile.NewTemplates(service, p.Timeout("TEMPLATE")),
		Converter: converter.New(cfg.Rules.RendererBaseURL, nil, maxFilled, cfg.Rules.RenderConversionTimeout).WithMetrics(m),
		Tenders:   pglc.NewStore(pool),
	}
}
