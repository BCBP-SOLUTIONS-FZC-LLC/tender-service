package metrics

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/encryption"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/sealing"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// The service starts platform-events' metrics first, which register the dependency histogram under the same name, and
// the service's own recording joins that series (LLD §13.1).
func TestPeerCallsAreRecordedBesideTheEventLibrarysSeries(t *testing.T) {
	reg := prometheus.NewRegistry()
	_, err := events.InitMetrics(events.MetricsIdentity{Domain: "tender_management", Service: "tender-service", Environment: "dev"}, reg)
	require.NoError(t, err)

	m, err := New(reg, LabelWorkload)
	require.NoError(t, err)
	m.DependencyRequest("tender-acl", "batch_check", "error", time.Second)

	families, err := reg.Gather()
	require.NoError(t, err)
	var count uint64
	for _, f := range families {
		if f.GetName() != "platform_dependency_request_seconds" {
			continue
		}
		for _, s := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range s.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["dependency"] == "tender-acl" && labels["operation"] == "batch_check" && labels["outcome"] == "error" {
				count += s.GetHistogram().GetSampleCount()
				assert.Equal(t, "tender-service", labels["service"])
			}
		}
	}
	assert.Equal(t, uint64(1), count)
}

// The libraries keep their registrations for the life of the process, and platform-encryption and platform-sealing take
// only the process registry, so each order runs in a test process of its own (LLD §13.1).
func TestDependencyHistogramIsSharedWhicheverLibraryRegistersFirst(t *testing.T) {
	const orderVar = "METRICS_TEST_ORDER"
	if order := os.Getenv(orderVar); order != "" {
		registerInOrder(t, strings.Split(order, ","))
		return
	}
	for _, order := range []string{
		"events,sealing,encryption,service",
		"service,events,sealing,encryption",
		"sealing,service,encryption,events",
		"encryption,service,events,sealing",
	} {
		t.Run(order, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+strings.Split(t.Name(), "/")[0]+"$", "-test.v")
			cmd.Env = append(os.Environ(), orderVar+"="+order)
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, string(out))
			assert.Contains(t, string(out), "--- PASS", "the child process ran the registrations")
		})
	}
}

func registerInOrder(t *testing.T, order []string) {
	var m *Metrics
	register := map[string]func(){
		"events": func() {
			warnings, err := events.InitMetrics(events.MetricsIdentityFromLabels(gincommon.MetricsConstLabels()), gincommon.MetricsRegisterer())
			require.NoError(t, err)
			assert.Empty(t, warnings)
		},
		"sealing":    func() { assert.Empty(t, sealing.InitMetrics()) },
		"encryption": func() { assert.Empty(t, encryption.InitMetrics()) },
		"service": func() {
			var err error
			m, err = New(gincommon.MetricsRegisterer(), LabelWorkload)
			require.NoError(t, err)
		},
	}
	for _, name := range order {
		register[name]()
	}
	m.DependencyRequest("tender-acl", "batch_check", "error", time.Second)

	families, err := gincommon.MetricsGatherer().Gather()
	require.NoError(t, err)
	var bounds []float64
	for _, f := range families {
		if f.GetName() == "platform_dependency_request_seconds" {
			require.Len(t, f.GetMetric(), 1)
			for _, b := range f.GetMetric()[0].GetHistogram().GetBucket() {
				bounds = append(bounds, b.GetUpperBound())
			}
		}
	}
	assert.Equal(t, []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}, bounds)
}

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

func TestRateLimitedAndProfileResolutionSeries(t *testing.T) {
	reg := prometheus.NewRegistry()
	m, err := New(reg, LabelWorkload)
	require.NoError(t, err)
	m.RateLimited("generation", "user")
	m.RateLimited("generation", "user")
	m.RateLimited("render", "tenant")
	m.ProfileResolution("cache", time.Millisecond)
	m.ProfileResolution("origin", 2*time.Second)

	assert.InDelta(t, 2, testutil.ToFloat64(m.rateLimited.WithLabelValues("generation", "user")), 0)
	assert.InDelta(t, 1, testutil.ToFloat64(m.rateLimited.WithLabelValues("render", "tenant")), 0)
	families, err := reg.Gather()
	require.NoError(t, err)
	samples := map[string]uint64{}
	for _, f := range families {
		if f.GetName() != "tender_management_tender_service_profile_resolution_seconds" {
			continue
		}
		for _, metric := range f.GetMetric() {
			for _, l := range metric.GetLabel() {
				if l.GetName() == "source" {
					samples[l.GetValue()] = metric.GetHistogram().GetSampleCount()
				}
			}
		}
	}
	assert.Equal(t, map[string]uint64{"cache": 1, "origin": 1}, samples, "one sample per source")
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

// series gathers reg and gives every series as name{label="value",...} to its value, without the identity labels.
// increase() sees nothing in a series that first appears at 1, so the fixed names the alerts read exist at 0 from
// the start (LLD §13.3).
func TestCountersOfFixedNamesStartAtZero(t *testing.T) {
	reg := prometheus.NewRegistry()
	_, err := New(prometheus.NewRegistry(), LabelWorkload)
	require.NoError(t, err)
	_, err = New(reg, LabelWorkload)
	require.NoError(t, err)

	got := series(t, reg)

	const prefix = "tender_management_tender_service_"
	var want []string
	for _, event := range []string{
		"tenancy_violation", "caller_not_admitted", "fresh_auth_refused", "grant_read_failed", "key_destroyed",
		"erasure_applied", "export_download",
	} {
		want = append(want, prefix+`security_events_total{event="`+event+`"}`)
	}
	for _, reason := range []string{
		"engine_unavailable", "timeout", "canceled", "access_denied", "protocol_error", "key_misconfigured", "key_missing",
		"context_mismatch", "tampered",
	} {
		want = append(want, prefix+`decrypt_failures_total{reason="`+reason+`"}`)
	}
	for _, kind := range []string{"submission", "artifact"} {
		for _, reason := range []string{"missing", "mismatch"} {
			want = append(want, prefix+`evidence_integrity_failures_total{kind="`+kind+`",reason="`+reason+`"}`)
		}
	}
	want = append(want, prefix+`cache_requests_total{family="profile",result="stale"}`)
	for _, name := range want {
		value, ok := got[name]
		assert.True(t, ok, "%s is not there", name)
		assert.Zero(t, value, name)
	}
}

func series(t *testing.T, reg *prometheus.Registry) map[string]float64 {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	out := map[string]float64{}
	for _, f := range families {
		for _, metric := range f.GetMetric() {
			var labels []string
			for _, l := range metric.GetLabel() {
				switch l.GetName() {
				case "domain", "service", "environment":
				default:
					labels = append(labels, l.GetName()+`="`+l.GetValue()+`"`)
				}
			}
			v := metric.GetCounter().GetValue() + metric.GetGauge().GetValue()
			out[f.GetName()+"{"+strings.Join(labels, ",")+"}"] = v
		}
	}
	return out
}

func TestPeerUnmappedCountsByDependencyAndCode(t *testing.T) {
	reg := prometheus.NewRegistry()
	m, err := New(reg, LabelWorkload)
	require.NoError(t, err)
	m.PeerUnmapped("tender-acl", "GRANT_FROZEN")
	m.PeerUnmapped("tender-acl", "GRANT_FROZEN")
	m.PeerUnmapped("token-service", "401")

	got := series(t, reg)
	assert.InDelta(t, 2, got[`tender_management_tender_service_peer_unmapped_errors_total{code="GRANT_FROZEN",dependency="tender-acl"}`], 0)
	assert.InDelta(t, 1, got[`tender_management_tender_service_peer_unmapped_errors_total{code="401",dependency="token-service"}`], 0)
}

func TestDecryptFailuresCountByReason(t *testing.T) {
	reg := prometheus.NewRegistry()
	m, err := New(reg, LabelWorkload)
	require.NoError(t, err)
	m.DecryptFailure("key_missing")
	m.DecryptFailure("key_missing")
	m.DecryptFailure("context_mismatch")
	m.DecryptFailure("engine_unavailable")

	got := series(t, reg)
	assert.InDelta(t, 2, got[`tender_management_tender_service_decrypt_failures_total{reason="key_missing"}`], 0)
	assert.InDelta(t, 1, got[`tender_management_tender_service_decrypt_failures_total{reason="context_mismatch"}`], 0)
	assert.InDelta(t, 1, got[`tender_management_tender_service_decrypt_failures_total{reason="engine_unavailable"}`], 0)
}

func TestEvidenceIntegrityFailuresCountByKindAndReason(t *testing.T) {
	reg := prometheus.NewRegistry()
	m, err := New(reg, LabelWorkload)
	require.NoError(t, err)
	m.EvidenceIntegrityFailure("submission", "missing")
	m.EvidenceIntegrityFailure("artifact", "mismatch")
	m.EvidenceIntegrityFailure("artifact", "mismatch")

	got := series(t, reg)
	assert.InDelta(t, 1, got[`tender_management_tender_service_evidence_integrity_failures_total{kind="submission",reason="missing"}`], 0)
	assert.InDelta(t, 2, got[`tender_management_tender_service_evidence_integrity_failures_total{kind="artifact",reason="mismatch"}`], 0)
}

func TestResponseResultStoreFailuresCount(t *testing.T) {
	reg := prometheus.NewRegistry()
	m, err := New(reg, LabelWorkload)
	require.NoError(t, err)
	m.ResponseResultStoreFailure()
	m.ResponseResultStoreFailure()

	assert.InDelta(t, 2, series(t, reg)[`tender_management_tender_service_response_result_store_failures_total{}`], 0)
}

func TestCitationStoreFailuresCount(t *testing.T) {
	reg := prometheus.NewRegistry()
	m, err := New(reg, LabelWorkload)
	require.NoError(t, err)
	m.CitationStoreFailure()
	m.CitationStoreFailure()

	assert.InDelta(t, 2, series(t, reg)[`tender_management_tender_service_citation_store_failures_total{}`], 0)
}

func TestMoveCopyDeleteFailuresCount(t *testing.T) {
	reg := prometheus.NewRegistry()
	m, err := New(reg, LabelWorkload)
	require.NoError(t, err)
	m.MoveCopyDeleteFailure()
	m.MoveCopyDeleteFailure()

	assert.InDelta(t, 2, series(t, reg)[`tender_management_tender_service_move_copy_delete_failures_total{}`], 0)
}

func TestPackagesClosedCountByResult(t *testing.T) {
	reg := prometheus.NewRegistry()
	m, err := New(reg, LabelCronJob)
	require.NoError(t, err)
	m.PackageClosed("offers_received")
	m.PackageClosed("under_evaluation")
	m.PackageClosed("under_evaluation")

	got := series(t, reg)
	assert.InDelta(t, 1, got[`tender_management_tender_service_packages_closed_total{result="offers_received"}`], 0)
	assert.InDelta(t, 2, got[`tender_management_tender_service_packages_closed_total{result="under_evaluation"}`], 0)
}

func TestSecuritiesExpiredCount(t *testing.T) {
	reg := prometheus.NewRegistry()
	m, err := New(reg, LabelCronJob)
	require.NoError(t, err)
	m.SecurityExpired()
	m.SecurityExpired()

	assert.InDelta(t, 2, series(t, reg)[`tender_management_tender_service_securities_expired_total{}`], 0)
}

func TestCacheRequestsCountByFamilyAndResult(t *testing.T) {
	reg := prometheus.NewRegistry()
	m, err := New(reg, LabelWorkload)
	require.NoError(t, err)
	m.CacheRequest(port.CacheProfile, port.CacheStale)
	m.CacheRequest(port.CacheProfile, port.CacheStale)
	m.CacheRequest(port.CacheProfile, port.CacheHit)
	m.CacheRequest(port.CacheRateLimit, port.CacheError)

	got := series(t, reg)
	assert.InDelta(t, 2, got[`tender_management_tender_service_cache_requests_total{family="profile",result="stale"}`], 0)
	assert.InDelta(t, 1, got[`tender_management_tender_service_cache_requests_total{family="profile",result="hit"}`], 0)
	assert.InDelta(t, 1, got[`tender_management_tender_service_cache_requests_total{family="ratelimit",result="error"}`], 0)
}

func TestPeerUnmappedCodeIsCapped(t *testing.T) {
	reg := prometheus.NewRegistry()
	m, err := New(reg, LabelWorkload)
	require.NoError(t, err)
	for i := range maxLabelValues + 5 {
		m.PeerUnmapped("catalog", "CODE_"+strconv.Itoa(i))
	}
	m.InboundUnknownType("llm_document", "DocumentRenamed")

	got := series(t, reg)
	assert.InDelta(t, 5, got[`tender_management_tender_service_peer_unmapped_errors_total{code="__other__",dependency="catalog"}`], 0)
	assert.InDelta(t, 1, got[`tender_management_tender_service_inbound_unknown_type_total{queue="llm_document",type="DocumentRenamed"}`], 0,
		"event types do not use up the code values")
}

func TestConsumerAfterStepFailuresAreCountedByEventType(t *testing.T) {
	reg := prometheus.NewRegistry()
	m, err := New(reg, LabelWorkload)
	require.NoError(t, err)
	m.ConsumerAfterStepFailure("MembershipRevoked")
	m.ConsumerAfterStepFailure("MembershipRevoked")
	m.ConsumerAfterStepFailure("WorkflowTaskReassigned")

	got := series(t, reg)
	assert.InDelta(t, 2, got[`tender_management_tender_service_consumer_after_step_failures_total{event_type="MembershipRevoked"}`], 0)
	assert.InDelta(t, 1, got[`tender_management_tender_service_consumer_after_step_failures_total{event_type="WorkflowTaskReassigned"}`], 0)
}

func TestLoopStartedExportsALastSuccessOfZeroAndTheStaleThreshold(t *testing.T) {
	reg := prometheus.NewRegistry()
	m, err := New(reg, LabelWorkload)
	require.NoError(t, err)
	m.LoopStarted("document_encryption", 10*time.Minute)

	got := series(t, reg)
	assert.Contains(t, got, `tender_management_tender_service_job_last_success_timestamp_seconds{workload="document_encryption"}`)
	assert.InDelta(t, 0, got[`tender_management_tender_service_job_last_success_timestamp_seconds{workload="document_encryption"}`], 0)
	assert.InDelta(t, 600, got[`tender_management_tender_service_job_stale_after_seconds{workload="document_encryption"}`], 0)

	at := time.Unix(1_800_000_000, 0)
	m.JobRun("document_encryption", port.JobRun{Outcome: port.JobSuccess, Succeeded: true, At: at})
	m.LoopStarted("document_encryption", 10*time.Minute)
	got = series(t, reg)
	assert.InDelta(t, float64(at.Unix()), got[`tender_management_tender_service_job_last_success_timestamp_seconds{workload="document_encryption"}`], 0,
		"a start does not erase a success")
}

func TestLoopStartedExportsNothingForACronJob(t *testing.T) {
	reg := prometheus.NewRegistry()
	m, err := New(reg, LabelCronJob)
	require.NoError(t, err)
	m.LoopStarted("deadline", time.Minute)

	for name := range series(t, reg) {
		assert.NotContains(t, name, "job_last_success")
		assert.NotContains(t, name, "job_stale_after")
	}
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
	require.NoError(t, Push(context.Background(), "", "document_purge", reg), "no Pushgateway, no push")
}
