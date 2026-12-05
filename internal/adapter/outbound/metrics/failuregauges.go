package metrics

import (
	"errors"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"

	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// FailureGauges exports the open terminal-failure records by operation, which the worker pods set from the database
// (LLD §13.4).
type FailureGauges struct {
	open, oldest *gincommon.GaugeVec
}

var _ portlc.FailureGaugeMetrics = (*FailureGauges)(nil)

// NewFailureGauges registers the gauges on reg (nil is the library's registerer).
func NewFailureGauges(reg gincommon.Registerer) (*FailureGauges, error) {
	var errs [2]error
	g := &FailureGauges{}
	g.open, errs[0] = reuse(gincommon.NewGaugeVec(reg, "tender_management_tender_service_failed_operations",
		"Open terminal-failure records by operation.", "operation"))
	g.oldest, errs[1] = reuse(gincommon.NewGaugeVec(reg, "tender_management_tender_service_terminal_failure_oldest_age_seconds",
		"Age of the oldest open terminal-failure record by operation.", "operation"))
	return g, errors.Join(errs[:]...)
}

// OpenFailures replaces the series: an operation with no open record drops out, so its alert resolves.
func (g *FailureGauges) OpenFailures(stats []portlc.FailureStat) {
	g.open.Reset()
	g.oldest.Reset()
	for _, s := range stats {
		g.open.WithLabelValues(s.Operation).Set(float64(s.Open))
		g.oldest.WithLabelValues(s.Operation).Set(s.OldestAge.Seconds())
	}
}
