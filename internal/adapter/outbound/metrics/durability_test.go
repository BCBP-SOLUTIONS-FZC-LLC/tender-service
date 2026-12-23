package metrics

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDurabilityRunSetsTheGaugesOfItsShard(t *testing.T) {
	m, err := New(prometheus.NewRegistry(), LabelCronJob)
	require.NoError(t, err)
	_, ok := m.Shard()
	assert.False(t, ok, "a run that reported no shard pushes under the cronjob group alone")

	m.DurabilityRun(7, map[string]int{"checksum": 2}, 3, true)
	assert.InDelta(t, 2, testutil.ToFloat64(m.durability.mismatches.WithLabelValues("checksum")), 0)
	assert.InDelta(t, 0, testutil.ToFloat64(m.durability.mismatches.WithLabelValues("no_entry")), 0, "a check found clean reads zero")
	assert.InDelta(t, 3, testutil.ToFloat64(m.durability.orphans.WithLabelValues()), 0)
	assert.Positive(t, testutil.ToFloat64(m.durability.shardSuccess.WithLabelValues()))
	shard, ok := m.Shard()
	assert.True(t, ok)
	assert.Equal(t, 7, shard)

	before := testutil.ToFloat64(m.durability.shardSuccess.WithLabelValues())
	m.DurabilityRun(8, nil, 0, false)
	assert.InDelta(t, before, testutil.ToFloat64(m.durability.shardSuccess.WithLabelValues()), 0, "an unfinished run keeps the last success")
	assert.InDelta(t, 0, testutil.ToFloat64(m.durability.orphans.WithLabelValues()), 0)
}

func TestLoopMetricsHaveNoDurabilityGauges(t *testing.T) {
	m, err := New(prometheus.NewRegistry(), LabelWorkload)
	require.NoError(t, err)
	m.DurabilityRun(1, nil, 0, true)
	_, ok := m.Shard()
	assert.False(t, ok)
}

func TestPushShardGroupsByCronJobAndShard(t *testing.T) {
	var method, path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	reg := prometheus.NewRegistry()
	m, err := New(reg, LabelCronJob)
	require.NoError(t, err)
	m.DurabilityRun(5, nil, 0, true)
	require.NoError(t, PushShard(context.Background(), srv.URL, "durability_reconciler", 5, reg))
	require.NoError(t, PushShard(context.Background(), "", "durability_reconciler", 5, reg), "no Pushgateway, no push")
	assert.Equal(t, http.MethodPost, method, "POST keeps the series a failed run leaves unset")
	// The push client writes grouping labels in map order, so the pairs are compared as a set.
	parts := strings.Split(strings.TrimPrefix(path, "/metrics/"), "/")
	require.Len(t, parts, 6, path)
	groups := map[string]string{}
	for i := 0; i+1 < len(parts); i += 2 {
		groups[parts[i]] = parts[i+1]
	}
	assert.Equal(t, map[string]string{"job": "tender-service-reconciler", "cronjob": "durability_reconciler", "shard": "5"}, groups)
}
