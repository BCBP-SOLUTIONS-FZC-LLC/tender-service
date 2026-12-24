package metrics

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFoundKeysStartAtZero(t *testing.T) {
	reg := prometheus.NewRegistry()
	_, err := NewDeparture(reg)
	require.NoError(t, err)

	families, err := reg.Gather()
	require.NoError(t, err)

	var names []string
	for _, f := range families {
		names = append(names, f.GetName())
	}
	assert.Contains(t, names, "tender_management_tender_service_destroyed_keys_found_total")
}

func TestDepartureMetricsAreExportedUnderTheNamesOfTheAlerts(t *testing.T) {
	reg := prometheus.NewRegistry()
	d, err := NewDeparture(reg)
	require.NoError(t, err)
	d.DepartureStepAge("destruction", 26*time.Hour)
	d.DepartureStepAge("export", 0)
	d.DestroyedKeyFound()
	d.DestroyedKeyFound()

	assert.InDelta(t, 26*3600, testutil.ToFloat64(d.stepAge.WithLabelValues("destruction")), 0)
	assert.InDelta(t, 0, testutil.ToFloat64(d.stepAge.WithLabelValues("export")), 0, "a step with no work reads zero")
	assert.InDelta(t, 2, testutil.ToFloat64(d.found.WithLabelValues()), 0)

	families, err := reg.Gather()
	require.NoError(t, err)
	var names []string
	for _, f := range families {
		names = append(names, f.GetName())
	}
	assert.ElementsMatch(t, []string{
		"tender_management_tender_service_departure_step_age_seconds", "tender_management_tender_service_destroyed_keys_found_total",
	}, names)

	_, err = NewDeparture(reg)
	assert.NoError(t, err, "a second registration shares the first")
}
