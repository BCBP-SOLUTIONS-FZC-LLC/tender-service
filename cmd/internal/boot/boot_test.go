package boot

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/obsregistry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/metrics"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

func TestStartNamesMissingVariables(t *testing.T) {
	var stderr bytes.Buffer
	_, _, ok := Start(config.API, config.MapSource(map[string]string{}), &stderr)
	assert.False(t, ok)
	assert.Contains(t, stderr.String(), "tender-service api")
	assert.Contains(t, stderr.String(), "APP_ENV")
}

func TestStartLoadsAndWarns(t *testing.T) {
	src := config.MapSource(map[string]string{"APP_ENV": "dev", "MIGRATION_DATABASE_URL_FILE": "/m"})
	cfg, log, ok := Start(config.Migrate, src, &bytes.Buffer{})
	require.True(t, ok)
	assert.NotNil(t, log)
	assert.Equal(t, "dev", cfg.Process.AppEnv)
}

func TestStartReportsLoggerFailure(t *testing.T) {
	orig := newLogger
	t.Cleanup(func() { newLogger = orig })
	newLogger = func(string) (port.Logger, error) { return nil, errors.New("no sink") }
	var stderr bytes.Buffer
	src := config.MapSource(map[string]string{"APP_ENV": "dev", "MIGRATION_DATABASE_URL_FILE": "/m"})
	_, _, ok := Start(config.Migrate, src, &stderr)
	assert.False(t, ok)
	assert.Contains(t, stderr.String(), "no sink")
}

func TestGinConfigCarriesIdentity(t *testing.T) {
	cfg := &config.Config{Process: config.Process{
		AppEnv: "staging", ServiceName: "tender-service", ObservabilityDomain: "tender_management",
		OTLPEndpoint: "otel:4317", TraceSampleRatio: 0.1,
	}}
	g := GinConfig(cfg, nil)
	assert.Equal(t, "tender-service", g.ServiceName)
	assert.Equal(t, "tender_management", g.Domain)
	assert.Equal(t, "staging", g.Environment)
	assert.Equal(t, "otel:4317", g.Tracing.Endpoint)
	assert.InDelta(t, 0.1, *g.Tracing.SampleRatio, 0)
	assert.Equal(t, ":8080", NewServer(8080, nil).Addr)
}

func TestJobRunsAreAlwaysSampledAndOtherWorkloadsUseTheConfiguredRatio(t *testing.T) {
	cfg := &config.Config{Process: config.Process{TraceSampleRatio: 0.1}}
	assert.InDelta(t, 1, traceRatio(cfg, metrics.LabelCronJob), 0, "a CronJob process holds only job runs (§13.6 rule 9)")
	assert.InDelta(t, 0.1, traceRatio(cfg, metrics.LabelWorkload), 0)
}

func TestNewServerBoundsReadsAndIdleConnectionsButNotStreamedResponses(t *testing.T) {
	srv := NewServer(8080, nil)
	assert.Equal(t, 5*time.Second, srv.ReadHeaderTimeout)
	assert.Equal(t, 30*time.Second, srv.ReadTimeout, "a request, whose body is at most 1 MiB of JSON, is read within the request deadline")
	assert.Equal(t, 60*time.Second, srv.IdleTimeout, "an idle keep-alive connection is closed")
	assert.Zero(t, srv.WriteTimeout, "a document, artifact or Submission record download streams as long as the client reads it")
}

func TestSignalStop(t *testing.T) {
	stop := SignalStop()
	require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGTERM))
	select {
	case <-stop:
	case <-time.After(30 * time.Second):
		t.Fatal("SIGTERM did not close the stop channel")
	}
}

// TestStandard_LibrariesShareRegistryCollectors scrapes the registry that Telemetry builds, with every
// service collector set, and checks it against the Platform Observability Registry. make metrics-lint
// runs it with METRICS_SCRAPE_OUT and lints the scrape.
func TestStandard_LibrariesShareRegistryCollectors(t *testing.T) {
	cfg := &config.Config{Process: config.Process{ServiceName: "tender-service", ObservabilityDomain: "tender_management", AppEnv: "dev"}}
	log, err := newLogger("dev")
	require.NoError(t, err)
	m, flush, err := Telemetry(cfg, log, metrics.LabelWorkload)
	require.NoError(t, err)
	t.Cleanup(flush)
	m.StageEngineCall("start", "applied")
	m.TenderMoved("assessing")
	m.DocumentRecorded(time.Second)
	m.ArchiveExpansion("done")
	m.IngestionRetry("success")
	m.ExtractionCall("accepted")
	m.ExtractionOutcome("found", 1)
	m.StagingHashMismatch()
	m.EvidenceAppend("tender")
	m.IdempotencyOutcome("new")
	m.InboundUnmatched("DocumentIndexed")
	m.InboundUnknownType("llm_document", "DocumentRenamed")
	m.ChainAppendRefused()
	m.SecurityEvent("tenancy_violation")
	m.AutomationRunsQuiet(0)
	m.ApprovalStage("total", time.Second)
	m.PeerUnmapped("tender-acl", "GRANT_FROZEN")
	m.DecryptFailure("key_missing")
	m.CacheRequest("profile", "stale")
	m.EvidenceIntegrityFailure("submission", "missing")
	m.ResponseResultStoreFailure()
	m.MoveCopyDeleteFailure()
	m.RateLimited("generation", "user")
	m.ProfileResolution("origin", time.Second)
	failures, err := metrics.NewFailureGauges(gincommon.MetricsRegisterer())
	require.NoError(t, err)
	failures.OpenFailures([]portlc.FailureStat{{Operation: "stage_start", Open: 1, OldestAge: time.Minute}})
	backlog, err := metrics.NewPurgeBacklog(gincommon.MetricsRegisterer())
	require.NoError(t, err)
	backlog.PurgeOldestDueAge(time.Hour)
	require.NoError(t, metrics.NewRestoreHold(gincommon.MetricsRegisterer(), false))
	m.JobRun("extraction", port.JobRun{Outcome: port.JobSuccess, Items: map[string]int{"done": 1}, Succeeded: true, At: time.Now(), StaleAfter: time.Minute})

	gathered, err := gincommon.MetricsGatherer().Gather()
	require.NoError(t, err)
	names := map[string]bool{}
	for _, f := range gathered {
		names[f.GetName()] = true
	}
	for _, want := range []string{"platform_build_info", "tender_management_tender_service_stage_engine_calls_total",
		"tender_management_tender_service_loop_last_tick_timestamp_seconds",
		"tender_management_tender_service_peer_unmapped_errors_total", "tender_management_tender_service_decrypt_failures_total",
		"tender_management_tender_service_cache_requests_total"} {
		assert.True(t, names[want], "%s must be exported", want)
	}
	rep, err := obsregistry.Validate(gincommon.MetricsGatherer(), obsregistry.Options{})
	require.NoError(t, err)
	assert.Empty(t, rep.Errors(), "the scrape conforms to the Platform Observability Registry")

	if out := os.Getenv("METRICS_SCRAPE_OUT"); out != "" {
		scrape := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil)
		req.Header.Set("Accept", "text/plain")
		gincommon.MetricsHandler().ServeHTTP(scrape, req)
		require.NoError(t, os.WriteFile(out, scrape.Body.Bytes(), 0o600))
	}
}
