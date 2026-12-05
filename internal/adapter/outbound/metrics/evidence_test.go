package metrics

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIntegritySeriesAreSetByTheirJobs(t *testing.T) {
	reg := prometheus.NewRegistry()
	m, err := New(reg, LabelCronJob)
	require.NoError(t, err)

	families, err := reg.Gather()
	require.NoError(t, err)
	for _, f := range families {
		assert.NotContains(t, f.GetName(), "chain_verification_broken", "a job that sets no result pushes no series")
		assert.NotContains(t, f.GetName(), "default_partition_rows")
	}

	m.ChainVerificationBroken("daily", 2)
	m.ChainVerificationBroken("daily", 0)
	m.ChainVerificationBroken("full", 3)
	m.CheckpointAnchor("success")
	m.CheckpointAnchor("error")
	m.CheckpointAnchor("error")
	m.EvidenceDefaultPartitionRows(4)
	m.ChainAppendRefused()
	m.ChainAppendRefused()

	assert.InDelta(t, 0, testutil.ToFloat64(m.chainsBroken.WithLabelValues("daily")), 0, "a run sets the gauge, not adds to it")
	assert.InDelta(t, 3, testutil.ToFloat64(m.chainsBroken.WithLabelValues("full")), 0)
	assert.InDelta(t, 1, testutil.ToFloat64(m.anchors.WithLabelValues("success")), 0)
	assert.InDelta(t, 2, testutil.ToFloat64(m.anchors.WithLabelValues("error")), 0)
	assert.InDelta(t, 4, testutil.ToFloat64(m.defaultRows.WithLabelValues()), 0)
	assert.InDelta(t, 2, testutil.ToFloat64(m.refusals), 0)
}
