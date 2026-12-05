package metrics

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

func TestOpenFailuresAreExportedByOperationAndDropWhenResolved(t *testing.T) {
	reg := prometheus.NewRegistry()
	g, err := NewFailureGauges(reg)
	require.NoError(t, err)

	g.OpenFailures([]portlc.FailureStat{
		{Operation: "stage_start", Open: 2, OldestAge: 20 * time.Minute},
		{Operation: "document_encryption", Open: 1, OldestAge: time.Minute},
	})
	assert.InDelta(t, 2, testutil.ToFloat64(g.open.WithLabelValues("stage_start")), 0)
	assert.InDelta(t, 1200, testutil.ToFloat64(g.oldest.WithLabelValues("stage_start")), 0)
	assert.Equal(t, 2, testutil.CollectAndCount(g.oldest))

	g.OpenFailures([]portlc.FailureStat{{Operation: "document_encryption", Open: 1, OldestAge: 2 * time.Minute}})
	assert.Equal(t, 1, testutil.CollectAndCount(g.oldest), "an operation with no open record has no series")
	assert.Equal(t, 1, testutil.CollectAndCount(g.open))
	assert.InDelta(t, 120, testutil.ToFloat64(g.oldest.WithLabelValues("document_encryption")), 0)

	_, err = NewFailureGauges(reg)
	assert.NoError(t, err, "a second registration shares the first")
}
