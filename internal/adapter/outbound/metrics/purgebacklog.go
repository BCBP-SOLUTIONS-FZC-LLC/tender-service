package metrics

import (
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"

	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// PurgeBacklog exports the age of the oldest Tender due for purge, which the worker pods set from the database (LLD
// §19.2 rule 9, §13.4).
type PurgeBacklog struct {
	age *gincommon.GaugeVec
}

var _ portlc.PurgeBacklogMetrics = (*PurgeBacklog)(nil)

// NewPurgeBacklog registers the gauge on reg (nil is the library's registerer).
func NewPurgeBacklog(reg gincommon.Registerer) (*PurgeBacklog, error) {
	age, err := reuse(gincommon.NewGaugeVec(reg, "tender_management_tender_service_purge_oldest_due_age_seconds",
		"Age of the oldest Tender due for purge."))
	return &PurgeBacklog{age: age}, err
}

func (p *PurgeBacklog) PurgeOldestDueAge(age time.Duration) {
	p.age.WithLabelValues().Set(age.Seconds())
}
