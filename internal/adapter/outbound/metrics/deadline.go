package metrics

import (
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"

	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// Deadline records the deadline job's warning lag (§7.1.33 rule 11, §13.4).
type Deadline struct {
	lag *gincommon.HistogramVec
}

var _ portlc.DeadlineMetrics = (*Deadline)(nil)

// NewDeadline registers the lag histogram on reg (nil is the library's registerer).
func NewDeadline(reg gincommon.Registerer) (*Deadline, error) {
	lag, err := reuse(gincommon.NewHistogramVec(reg, "tender_management_tender_service_deadline_warning_lag_seconds",
		"From a date warning's due time to its outbox row.", buckets, "kind"))
	return &Deadline{lag: lag}, err
}

func (d *Deadline) DeadlineWarningLag(kind string, lag time.Duration) {
	d.lag.WithLabelValues(kind).Observe(lag.Seconds())
}
