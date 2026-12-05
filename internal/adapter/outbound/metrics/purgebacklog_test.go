package metrics

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPurgeOldestDueAgeIsExportedUnderTheRegistryName(t *testing.T) {
	reg := prometheus.NewRegistry()
	p, err := NewPurgeBacklog(reg)
	require.NoError(t, err)
	p.PurgeOldestDueAge(36 * time.Hour)

	families, err := reg.Gather()
	require.NoError(t, err)
	require.Len(t, families, 1)
	assert.Equal(t, "tender_management_tender_service_purge_oldest_due_age_seconds", families[0].GetName())
	require.Len(t, families[0].GetMetric(), 1)
	for _, l := range families[0].GetMetric()[0].GetLabel() {
		assert.Contains(t, []string{"domain", "environment", "service"}, l.GetName(), "the registry names no label of its own")
	}
	assert.InDelta(t, 36*3600, testutil.ToFloat64(p.age.WithLabelValues()), 0)

	p.PurgeOldestDueAge(0)
	assert.InDelta(t, 0, testutil.ToFloat64(p.age.WithLabelValues()), 0, "no Tender due reads zero")

	_, err = NewPurgeBacklog(reg)
	assert.NoError(t, err, "a second registration shares the first")
}
