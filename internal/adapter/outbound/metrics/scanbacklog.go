package metrics

import (
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
)

// ScanBacklog exports the age of the oldest file that waits for its scan, which the worker pods set from the database
// (LLD §13.4, TenderScanBacklog).
type ScanBacklog struct {
	age *gincommon.GaugeVec
}

// NewScanBacklog registers the gauge on reg (nil is the library's registerer).
func NewScanBacklog(reg gincommon.Registerer) (*ScanBacklog, error) {
	age, err := reuse(gincommon.NewGaugeVec(reg, "tender_management_tender_service_document_scan_oldest_pending_age_seconds",
		"Age of the oldest document version that waits for its scan."))
	return &ScanBacklog{age: age}, err
}

func (b *ScanBacklog) OldestPendingScanAge(age time.Duration) {
	b.age.WithLabelValues().Set(age.Seconds())
}
