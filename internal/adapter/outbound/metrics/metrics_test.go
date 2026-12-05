package metrics

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

func TestMain(m *testing.M) {
	_ = gincommon.ObservabilityMiddlewares(gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"})
	os.Exit(m.Run())
}

func TestMetricsAreRegisteredAndRecorded(t *testing.T) {
	reg := prometheus.NewRegistry()
	m, err := New(reg, LabelWorkload)
	require.NoError(t, err)

	m.StageEngineCall("start", "applied")
	m.TenderMoved("assessing")
	m.DocumentRecorded(3 * time.Second)
	m.ExtractionCall("accepted")
	m.ExtractionOutcome("found", 4)
	m.StagingHashMismatch()
	m.EvidenceAppend("tender")
	m.IdempotencyOutcome("replay")
	at := time.Unix(1_800_000_000, 0)
	m.JobRun("extraction", port.JobRun{Outcome: port.JobSuccess, Items: map[string]int{"done": 2}, Duration: time.Second, Succeeded: true, At: at, Backlog: true})

	assert.InDelta(t, 1, testutil.ToFloat64(m.engineCalls.WithLabelValues("start", "applied")), 0)
	assert.InDelta(t, 4, testutil.ToFloat64(m.extractionOutcomes.WithLabelValues("found")), 0)
	assert.InDelta(t, 1, testutil.ToFloat64(m.lastOutcome.WithLabelValues("extraction", "success")), 0)
	assert.InDelta(t, 0, testutil.ToFloat64(m.lastOutcome.WithLabelValues("extraction", "failure")), 0)
	assert.InDelta(t, float64(at.Unix()), testutil.ToFloat64(m.lastSuccess.WithLabelValues("extraction")), 0)
	assert.InDelta(t, 1, testutil.ToFloat64(m.backlog.WithLabelValues("extraction")), 0)

	families, err := reg.Gather()
	require.NoError(t, err)
	for _, f := range families {
		assert.Regexp(t, `^tender_management_tender_service_[a-z_]+$`, f.GetName())
		for _, metric := range f.GetMetric() {
			for _, l := range metric.GetLabel() {
				assert.NotRegexp(t, `_id$|^job$`, l.GetName(), f.GetName())
			}
		}
	}
}

func TestSecurityApprovalAndQuietRunSeries(t *testing.T) {
	m, err := New(prometheus.NewRegistry(), LabelCronJob)
	require.NoError(t, err)
	m.SecurityEvent("tenancy_violation")
	m.SecurityEvent("tenancy_violation")
	m.SecurityEvent("fresh_auth_refused")
	m.ApprovalStage("total", 2*time.Second)
	m.AutomationRunsQuiet(3)
	m.AutomationRunsQuiet(1)

	assert.InDelta(t, 2, testutil.ToFloat64(m.securityEvents.WithLabelValues("tenancy_violation")), 0)
	assert.InDelta(t, 1, testutil.ToFloat64(m.securityEvents.WithLabelValues("fresh_auth_refused")), 0)
	assert.InDelta(t, 1, testutil.ToFloat64(m.quietRuns.WithLabelValues()), 0, "a run of the job sets the gauge, not adds to it")
	assert.Equal(t, 1, testutil.CollectAndCount(m.approvalStages))
}

func TestCronJobMetricsHaveNoLoopSeries(t *testing.T) {
	m, err := New(prometheus.NewRegistry(), LabelCronJob)
	require.NoError(t, err)
	m.JobRun("document_purge", port.JobRun{Outcome: port.JobFailure, At: time.Now()})
	assert.Nil(t, m.lastTick)
	assert.InDelta(t, 0, testutil.CollectAndCount(m.lastSuccess), 0, "a failed run sets no last success")
}

func TestUnknownTypeLabelIsCapped(t *testing.T) {
	m, err := New(prometheus.NewRegistry(), LabelWorkload)
	require.NoError(t, err)
	for i := range maxLabelValues + 5 {
		m.InboundUnknownType("llm_document", "Type"+strconv.Itoa(i))
	}
	assert.InDelta(t, 5, testutil.ToFloat64(m.unknownType.WithLabelValues("llm_document", "__other__")), 0)
}

func TestPushGroupsByCronJobWithPostSemantics(t *testing.T) {
	var method, path, body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	reg := prometheus.NewRegistry()
	m, err := New(reg, LabelCronJob)
	require.NoError(t, err)
	m.JobRun("document_purge", port.JobRun{Outcome: port.JobSuccess, Succeeded: true, At: time.Now(),
		Interval: time.Hour, StaleAfter: 3 * time.Hour})
	require.NoError(t, Push(context.Background(), srv.URL, "document_purge", reg))
	assert.Equal(t, http.MethodPost, method, "POST keeps the series a failed run leaves unset")
	assert.Equal(t, "/metrics/job/tender-service-reconciler/cronjob/document_purge", path)
	assert.NotEmpty(t, body)
	assert.InDelta(t, 3600, testutil.ToFloat64(m.interval.WithLabelValues()), 0)
	assert.InDelta(t, 10800, testutil.ToFloat64(m.staleAfter.WithLabelValues()), 0)
}
