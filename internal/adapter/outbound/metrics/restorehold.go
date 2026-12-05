package metrics

import (
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
)

// NewRestoreHold registers the gauge on reg (nil is the library's registerer) and sets it to 1 while held, which
// TenderRestoreHoldOn reads (LLD §13.1, §20.3).
func NewRestoreHold(reg gincommon.Registerer, held bool) error {
	hold, err := reuse(gincommon.NewGaugeVec(reg, "tender_management_tender_service_restore_hold",
		"1 while RESTORE_HOLD is set."))
	if err != nil {
		return err
	}
	value := 0.0
	if held {
		value = 1
	}
	hold.WithLabelValues().Set(value)
	return nil
}
