package metrics

import (
	"errors"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
)

// integrityMetrics are the evidence integrity series of LLD §13.4. Each is a vector so that a job that never sets
// it pushes no series, and the Pushgateway group of another job keeps its own value.
type integrityMetrics struct {
	chainsBroken *gincommon.GaugeVec
	anchors      *gincommon.CounterVec
	defaultRows  *gincommon.GaugeVec
	refusals     gincommon.Counter
}

func newIntegrityMetrics(reg gincommon.Registerer) (integrityMetrics, error) {
	var m integrityMetrics
	var errs [4]error
	m.chainsBroken, errs[0] = reuse(gincommon.NewGaugeVec(reg, "tender_management_tender_service_chain_verification_broken",
		"Chains the verification run found broken.", "run"))
	m.anchors, errs[1] = reuse(gincommon.NewCounterVec(reg, "tender_management_tender_service_checkpoint_anchors_total",
		"Tenant checkpoint anchors by outcome.", "outcome"))
	m.defaultRows, errs[2] = reuse(gincommon.NewGaugeVec(reg, "tender_management_tender_service_evidence_default_partition_rows",
		"Rows in the default partition of the evidence log."))
	m.refusals, errs[3] = reuse(gincommon.NewCounter(reg, "tender_management_tender_service_chain_append_refusals_total",
		"Evidence appends the chain trigger refused."))
	return m, errors.Join(errs[:]...)
}

func (m *integrityMetrics) ChainVerificationBroken(run string, broken int) {
	m.chainsBroken.WithLabelValues(run).Set(float64(broken))
}

func (m *integrityMetrics) ChainAppendRefused() { m.refusals.Inc() }

func (m *integrityMetrics) CheckpointAnchor(outcome string) { m.anchors.WithLabelValues(outcome).Inc() }

func (m *integrityMetrics) EvidenceDefaultPartitionRows(rows int) {
	m.defaultRows.WithLabelValues().Set(float64(rows))
}
