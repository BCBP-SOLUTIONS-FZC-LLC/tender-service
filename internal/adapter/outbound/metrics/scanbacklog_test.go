package metrics

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScanOldestPendingAgeIsExportedUnderTheRegistryName(t *testing.T) {
	reg := prometheus.NewRegistry()
	b, err := NewScanBacklog(reg)
	require.NoError(t, err)
	b.OldestPendingScanAge(31 * time.Minute)

	families, err := reg.Gather()
	require.NoError(t, err)
	require.Len(t, families, 1)
	assert.Equal(t, "tender_management_tender_service_document_scan_oldest_pending_age_seconds", families[0].GetName())
	assert.InDelta(t, 31*60, testutil.ToFloat64(b.age.WithLabelValues()), 0)

	_, err = NewScanBacklog(reg)
	assert.NoError(t, err, "a second registration shares the first")
}
