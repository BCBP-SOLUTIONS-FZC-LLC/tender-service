package metrics

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func restoreHoldValue(t *testing.T, reg *prometheus.Registry) float64 {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	require.Len(t, families, 1)
	assert.Equal(t, "tender_management_tender_service_restore_hold", families[0].GetName())
	require.Len(t, families[0].GetMetric(), 1)
	return families[0].GetMetric()[0].GetGauge().GetValue()
}

func TestRestoreHoldReadsOneWhileHeld(t *testing.T) {
	reg := prometheus.NewRegistry()
	require.NoError(t, NewRestoreHold(reg, true))
	assert.InDelta(t, 1, restoreHoldValue(t, reg), 0)
}

func TestRestoreHoldReadsZeroWhenNotHeld(t *testing.T) {
	reg := prometheus.NewRegistry()
	require.NoError(t, NewRestoreHold(reg, false))
	assert.InDelta(t, 0, restoreHoldValue(t, reg), 0)
}
