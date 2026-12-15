package metrics

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestErasureOldestPendingAgeIsExportedUnderTheRegistryName(t *testing.T) {
	reg := prometheus.NewRegistry()
	p, err := NewErasureBacklog(reg)
	require.NoError(t, err)
	p.ErasureOldestPendingAge(26 * time.Hour)

	families, err := reg.Gather()
	require.NoError(t, err)
	require.Len(t, families, 1)
	assert.Equal(t, "tender_management_tender_service_erasure_oldest_pending_age_seconds", families[0].GetName())
	assert.InDelta(t, 26*3600, testutil.ToFloat64(p.age.WithLabelValues()), 0)

	p.ErasureOldestPendingAge(0)
	assert.InDelta(t, 0, testutil.ToFloat64(p.age.WithLabelValues()), 0, "no pending request reads zero")

	_, err = NewErasureBacklog(reg)
	assert.NoError(t, err, "a second registration shares the first")
}
