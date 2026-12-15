package metrics

import (
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"

	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// ErasureBacklog exports the age of the oldest pending erasure request, which the erasure job sets at the end of each run
// (LLD §19.4, §13.4).
type ErasureBacklog struct {
	age *gincommon.GaugeVec
}

var _ portlc.ErasureBacklogMetrics = (*ErasureBacklog)(nil)

// NewErasureBacklog registers the gauge on reg (nil is the library's registerer).
func NewErasureBacklog(reg gincommon.Registerer) (*ErasureBacklog, error) {
	age, err := reuse(gincommon.NewGaugeVec(reg, "tender_management_tender_service_erasure_oldest_pending_age_seconds",
		"Age of the oldest pending erasure request."))
	return &ErasureBacklog{age: age}, err
}

func (p *ErasureBacklog) ErasureOldestPendingAge(age time.Duration) {
	p.age.WithLabelValues().Set(age.Seconds())
}
