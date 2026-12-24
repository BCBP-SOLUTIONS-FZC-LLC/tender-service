package metrics

import (
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"

	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// Departure exports what the departure job and the destruction reconciler observe (LLD §13.4, §20.4 rule 6). Both run as
// cron jobs and push their registry, so each sets its value on every run.
type Departure struct {
	stepAge *gincommon.GaugeVec
	found   *gincommon.CounterVec
}

var _ portlc.DepartureMetrics = (*Departure)(nil)

// NewDeparture registers the metrics on reg (nil is the library's registerer).
func NewDeparture(reg gincommon.Registerer) (*Departure, error) {
	age, err := reuse(gincommon.NewGaugeVec(reg, "tender_management_tender_service_departure_step_age_seconds",
		"Age of the oldest departing tenant with work in a step.", "step"))
	if err != nil {
		return nil, err
	}
	found, err := reuse(gincommon.NewCounterVec(reg, "tender_management_tender_service_destroyed_keys_found_total",
		"Erasure keys the destruction reconciler found present after their destruction."))
	if err != nil {
		return nil, err
	}
	// At 0 from the start, so increase() sees the first key found (LLD §13.3).
	found.WithLabelValues()
	return &Departure{stepAge: age, found: found}, nil
}

func (d *Departure) DepartureStepAge(step string, age time.Duration) {
	d.stepAge.WithLabelValues(step).Set(age.Seconds())
}

func (d *Departure) DestroyedKeyFound() { d.found.WithLabelValues().Inc() }
