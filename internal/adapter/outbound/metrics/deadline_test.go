package metrics

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeadlineWarningLagIsObserved(t *testing.T) {
	reg := prometheus.NewRegistry()
	d, err := NewDeadline(reg)
	require.NoError(t, err)
	d.DeadlineWarningLag("submission_deadline", 5*time.Minute)

	families, err := reg.Gather()
	require.NoError(t, err)
	found := false
	for _, f := range families {
		if f.GetName() == "tender_management_tender_service_deadline_warning_lag_seconds" {
			found = true
			assert.Equal(t, uint64(1), f.GetMetric()[0].GetHistogram().GetSampleCount())
			assert.InDelta(t, 300, f.GetMetric()[0].GetHistogram().GetSampleSum(), 0)
		}
	}
	assert.True(t, found)

	_, err = NewDeadline(reg)
	assert.NoError(t, err, "a second registration shares the first")
}
