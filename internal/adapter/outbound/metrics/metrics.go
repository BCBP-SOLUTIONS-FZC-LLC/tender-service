// Package metrics registers the service metrics of LLD §13.1, §13.4 and §13.5 through the platform
// HTTP library, which adds the identity labels and checks the names.
package metrics

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/push"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// Buckets of every duration histogram (§13.1 type rule 3).
var buckets = []float64{0.05, 0.3, 0.5, 10, 120, 900}

// maxLabelValues caps a label that carries a peer's values (§13.1 label rule 4).
const maxLabelValues = 50

// Workload label keys: a loop's series carry workload, a CronJob's carry cronjob (§13.1 label rule 3).
const (
	LabelWorkload = "workload"
	LabelCronJob  = "cronjob"
)

type Metrics struct {
	engineCalls, moves, archives, ingestionRetries, extractionCalls, extractionOutcomes            *gincommon.CounterVec
	evidence, idempotency, unmatched, unknownType, securityEvents, peerUnmapped, afterStepFailures *gincommon.CounterVec
	decryptFailures, cacheRequests, evidenceFailures, rateLimited, packagesClosed                  *gincommon.CounterVec
	approvalStages, profileResolution                                                              *gincommon.HistogramVec
	quietRuns                                                                                      *gincommon.GaugeVec
	stagingMismatches, resultStoreFailures, citationStoreFailures, moveCopyDeleteFailures          gincommon.Counter
	securitiesExpired                                                                              gincommon.Counter
	recorded, dependency                                                                           *gincommon.HistogramVec
	lastSuccess, lastOutcome, lastItems, lastDuration, lastTick, backlog                           *gincommon.GaugeVec
	interval, staleAfter                                                                           *gincommon.GaugeVec
	loops                                                                                          bool
	integrityMetrics
	durability *durabilityGauges

	// Each label that carries a peer's values keeps its own set of the first maxLabelValues values.
	mu    sync.Mutex
	types map[string]bool
	codes map[string]bool
}

var _ port.Metrics = (*Metrics)(nil)

// New registers the metrics on reg (nil is the library's registerer). jobLabel is LabelWorkload in the
// worker. In the reconciler it is LabelCronJob, and the job series carry no label of their own: the
// Pushgateway's grouping key adds cronjob to every pushed series.
func New(reg gincommon.Registerer, jobLabel string) (*Metrics, error) {
	m := &Metrics{loops: jobLabel == LabelWorkload, types: map[string]bool{}, codes: map[string]bool{}}
	var jobLabels []string
	if m.loops {
		jobLabels = []string{jobLabel}
	}
	var errs []error
	add := func(err error) { errs = append(errs, err) }
	var err error
	m.engineCalls, err = reuse(gincommon.NewCounterVec(reg, "tender_management_tender_service_stage_engine_calls_total", "Workflow Engine calls of the Stage retry job.", "call", "result"))
	add(err)
	m.moves, err = reuse(gincommon.NewCounterVec(reg, "tender_management_tender_service_tender_moves_total", "Tender moves by target state.", "to_state"))
	add(err)
	m.archives, err = reuse(gincommon.NewCounterVec(reg, "tender_management_tender_service_archive_expansions_total", "Archive expansions by result.", "result"))
	add(err)
	m.ingestionRetries, err = reuse(gincommon.NewCounterVec(reg, "tender_management_tender_service_ingestion_retries_total", "Quarantine retries by outcome.", "outcome"))
	add(err)
	m.extractionCalls, err = reuse(gincommon.NewCounterVec(reg, "tender_management_tender_service_extraction_calls_total", "Coalesced extraction calls by result.", "result"))
	add(err)
	m.extractionOutcomes, err = reuse(gincommon.NewCounterVec(reg, "tender_management_tender_service_extraction_outcomes_total", "Extracted fields by outcome.", "result"))
	add(err)
	m.evidence, err = reuse(gincommon.NewCounterVec(reg, "tender_management_tender_service_evidence_appends_total", "Evidence appends by chain kind.", "chain"))
	add(err)
	m.idempotency, err = reuse(gincommon.NewCounterVec(reg, "tender_management_tender_service_idempotency_outcomes_total", "Idempotency key outcomes.", "result"))
	add(err)
	m.unmatched, err = reuse(gincommon.NewCounterVec(reg, "tender_management_tender_service_inbound_unmatched_total", "Inbound events that name no row.", "event_type"))
	add(err)
	m.unknownType, err = reuse(gincommon.NewCounterVec(reg, "tender_management_tender_service_inbound_unknown_type_total", "Inbound events of a type no handler takes.", "queue", "type"))
	add(err)
	m.afterStepFailures, err = reuse(gincommon.NewCounterVec(reg, "tender_management_tender_service_consumer_after_step_failures_total", "After-commit steps of inbound events that failed and were acknowledged.", "event_type"))
	add(err)
	m.securityEvents, err = reuse(gincommon.NewCounterVec(reg, "tender_management_tender_service_security_events_total", "Security events by name.", "event"))
	add(err)
	m.peerUnmapped, err = reuse(gincommon.NewCounterVec(reg, "tender_management_tender_service_peer_unmapped_errors_total", "Peer answers that no mapping covers.", "dependency", "code"))
	add(err)
	m.decryptFailures, err = reuse(gincommon.NewCounterVec(reg, "tender_management_tender_service_decrypt_failures_total", "Failed decrypts and data key unwraps by reason.", "reason"))
	add(err)
	m.cacheRequests, err = reuse(gincommon.NewCounterVec(reg, "tender_management_tender_service_cache_requests_total", "Cache requests by family and result.", "family", "result"))
	add(err)
	m.evidenceFailures, err = reuse(gincommon.NewCounterVec(reg, "tender_management_tender_service_evidence_integrity_failures_total",
		"Sealed copies a download found missing or failing their integrity check.", "kind", "reason"))
	add(err)
	m.resultStoreFailures, err = reuse(gincommon.NewCounter(reg, "tender_management_tender_service_response_result_store_failures_total",
		"Outside answer results, or their terminal-failure records, that were not stored after the retry."))
	add(err)
	m.citationStoreFailures, err = reuse(gincommon.NewCounter(reg, "tender_management_tender_service_citation_store_failures_total",
		"Assistance drafts whose citation row was not stored."))
	add(err)
	m.moveCopyDeleteFailures, err = reuse(gincommon.NewCounter(reg, "tender_management_tender_service_move_copy_delete_failures_total",
		"Objects copied for a version move that did not commit and could not be deleted."))
	add(err)
	m.packagesClosed, err = reuse(gincommon.NewCounterVec(reg, "tender_management_tender_service_packages_closed_total",
		"Packages closed at their offer due date, by the state they reached.", "result"))
	add(err)
	m.securitiesExpired, err = reuse(gincommon.NewCounter(reg, "tender_management_tender_service_securities_expired_total",
		"Securities the deadline job moved to expired."))
	add(err)
	m.approvalStages, err = reuse(gincommon.NewHistogramVec(reg, "tender_management_tender_service_approval_stage_duration_seconds",
		"Time of each step of a Deliverable approval, and of the whole call.", buckets, "stage"))
	add(err)
	m.rateLimited, err = reuse(gincommon.NewCounterVec(reg, "tender_management_tender_service_rate_limited_total",
		"Calls a limiter refused with 429 RATE_LIMITED.", "limiter", "scope"))
	add(err)
	m.profileResolution, err = reuse(gincommon.NewHistogramVec(reg, "tender_management_tender_service_profile_resolution_seconds",
		"Time of one Domain Profile resolution.", buckets, "source"))
	add(err)
	m.quietRuns, err = reuse(gincommon.NewGaugeVec(reg, "tender_management_tender_service_automation_runs_quiet",
		"Live Automation runs with no generation event past the quiet bound."))
	add(err)
	m.stagingMismatches, err = reuse(gincommon.NewCounter(reg, "tender_management_tender_service_staging_hash_mismatches_total",
		"Staging objects that differ from their declared hash."))
	add(err)
	m.recorded, err = reuse(gincommon.NewHistogramVec(reg, "tender_management_tender_service_document_recorded_seconds",
		"From a version's receipt to the commit that announces it.", buckets))
	add(err)
	m.lastSuccess, err = reuse(gincommon.NewGaugeVec(reg, "tender_management_tender_service_job_last_success_timestamp_seconds", "Time of the last run that finished every item.", jobLabels...))
	add(err)
	m.lastOutcome, err = reuse(gincommon.NewGaugeVec(reg, "tender_management_tender_service_job_last_run_outcome", "Outcome of the latest run.", append(jobLabels, "outcome")...))
	add(err)
	m.lastItems, err = reuse(gincommon.NewGaugeVec(reg, "tender_management_tender_service_job_last_run_items", "Items of the latest run by result.", append(jobLabels, "result")...))
	add(err)
	m.lastDuration, err = reuse(gincommon.NewGaugeVec(reg, "tender_management_tender_service_job_last_run_duration_seconds", "Length of the latest run.", jobLabels...))
	add(err)
	m.staleAfter, err = reuse(gincommon.NewGaugeVec(reg, "tender_management_tender_service_job_stale_after_seconds", "The workload's staleness threshold.", jobLabels...))
	add(err)
	if !m.loops {
		m.interval, err = reuse(gincommon.NewGaugeVec(reg, "tender_management_tender_service_job_interval_seconds", "The CronJob's schedule interval.", jobLabels...))
		add(err)
	}
	if m.loops {
		m.lastTick, err = reuse(gincommon.NewGaugeVec(reg, "tender_management_tender_service_loop_last_tick_timestamp_seconds", "Time of the loop's last tick.", jobLabels...))
		add(err)
		m.backlog, err = reuse(gincommon.NewGaugeVec(reg, "tender_management_tender_service_loop_backlog", "1 when the latest pass left due items.", jobLabels...))
		add(err)
	}
	m.dependency, err = dependencyHistogram(reg)
	add(err)
	m.integrityMetrics, err = newIntegrityMetrics(reg)
	add(err)
	if !m.loops {
		m.durability, err = newDurabilityGauges(reg)
		add(err)
	}
	if err := errors.Join(errs...); err != nil {
		return m, err
	}
	m.startAtZero()
	return m, nil
}

// startAtZero creates the series of the fixed label values the alerts read. increase() sees nothing in a series that
// first appears at 1, so the first event of each would raise no alert (LLD §13.3).
func (m *Metrics) startAtZero() {
	for _, event := range []string{
		"tenancy_violation", "caller_not_admitted", "fresh_auth_refused", "grant_read_failed", "key_destroyed",
		"erasure_applied", "export_download",
	} {
		m.securityEvents.WithLabelValues(event)
	}
	for _, reason := range []string{
		"engine_unavailable", "timeout", "canceled", "access_denied", "protocol_error", "key_misconfigured", "key_missing",
		"context_mismatch", "tampered",
	} {
		m.decryptFailures.WithLabelValues(reason)
	}
	for _, kind := range []string{"submission", "artifact"} {
		for _, reason := range []string{"missing", "mismatch"} {
			m.evidenceFailures.WithLabelValues(kind, reason)
		}
	}
	m.cacheRequests.WithLabelValues("profile", port.CacheStale)
}

func (m *Metrics) StageEngineCall(call, result string) {
	m.engineCalls.WithLabelValues(call, result).Inc()
}
func (m *Metrics) TenderMoved(toState string) { m.moves.WithLabelValues(toState).Inc() }
func (m *Metrics) DocumentRecorded(d time.Duration) {
	m.recorded.WithLabelValues().Observe(d.Seconds())
}
func (m *Metrics) ArchiveExpansion(result string)    { m.archives.WithLabelValues(result).Inc() }
func (m *Metrics) IngestionRetry(outcome string)     { m.ingestionRetries.WithLabelValues(outcome).Inc() }
func (m *Metrics) ExtractionCall(result string)      { m.extractionCalls.WithLabelValues(result).Inc() }
func (m *Metrics) StagingHashMismatch()              { m.stagingMismatches.Inc() }
func (m *Metrics) EvidenceAppend(chain string)       { m.evidence.WithLabelValues(chain).Inc() }
func (m *Metrics) IdempotencyOutcome(result string)  { m.idempotency.WithLabelValues(result).Inc() }
func (m *Metrics) InboundUnmatched(eventType string) { m.unmatched.WithLabelValues(eventType).Inc() }

// DependencyRequest records one call to a peer on platform_dependency_request_seconds (LLD §13.1).
func (m *Metrics) DependencyRequest(dependency, operation, outcome string, d time.Duration) {
	m.dependency.WithLabelValues(dependency, operation, outcome).Observe(d.Seconds())
}

const dependencyMetric = "platform_dependency_request_seconds"

// Bucket bounds of a peer call, up to the longest read timeout.
var dependencyBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}

// dependencyHistogram gives platform_dependency_request_seconds. platform-events registers this histogram first, for
// its queue calls, with its own help text, and gincommon's shared constructor would conflict with that. A collector built
// with platform-events' help text is the same descriptor, so registering it hands back the one already held.
func dependencyHistogram(reg gincommon.Registerer) (*gincommon.HistogramVec, error) {
	if reg == nil {
		reg = gincommon.MetricsRegisterer()
	}
	var help string
	for _, e := range events.MetricsRegistry() {
		if e.Name == dependencyMetric {
			help = e.HelpText()
		}
	}
	// metric-guard: shared with platform-events
	h := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: dependencyMetric, Help: help, ConstLabels: gincommon.MetricsConstLabels(), Buckets: dependencyBuckets,
	}, []string{"dependency", "operation", "outcome"})
	return reuse(h, reg.Register(h))
}

func (m *Metrics) PeerUnmapped(dependency, code string) {
	m.peerUnmapped.WithLabelValues(dependency, m.capped(m.codes, code)).Inc()
}

func (m *Metrics) DecryptFailure(reason string) { m.decryptFailures.WithLabelValues(reason).Inc() }
func (m *Metrics) EvidenceIntegrityFailure(kind, reason string) {
	m.evidenceFailures.WithLabelValues(kind, reason).Inc()
}

func (m *Metrics) ResponseResultStoreFailure() { m.resultStoreFailures.Inc() }
func (m *Metrics) CitationStoreFailure()       { m.citationStoreFailures.Inc() }
func (m *Metrics) MoveCopyDeleteFailure()      { m.moveCopyDeleteFailures.Inc() }
func (m *Metrics) PackageClosed(result string) { m.packagesClosed.WithLabelValues(result).Inc() }
func (m *Metrics) SecurityExpired()            { m.securitiesExpired.Inc() }

func (m *Metrics) RateLimited(limiter, scope string) {
	m.rateLimited.WithLabelValues(limiter, scope).Inc()
}

func (m *Metrics) ProfileResolution(source string, d time.Duration) {
	m.profileResolution.WithLabelValues(source).Observe(d.Seconds())
}

func (m *Metrics) CacheRequest(family, result string) {
	m.cacheRequests.WithLabelValues(family, result).Inc()
}

func (m *Metrics) SecurityEvent(event string)   { m.securityEvents.WithLabelValues(event).Inc() }
func (m *Metrics) AutomationRunsQuiet(runs int) { m.quietRuns.WithLabelValues().Set(float64(runs)) }
func (m *Metrics) ApprovalStage(stage string, d time.Duration) {
	m.approvalStages.WithLabelValues(stage).Observe(d.Seconds())
}

func (m *Metrics) ExtractionOutcome(outcome string, n int) {
	m.extractionOutcomes.WithLabelValues(outcome).Add(float64(n))
}

func (m *Metrics) ConsumerAfterStepFailure(eventType string) {
	m.afterStepFailures.WithLabelValues(eventType).Inc()
}

func (m *Metrics) InboundUnknownType(queue, eventType string) {
	m.unknownType.WithLabelValues(queue, m.capped(m.types, eventType)).Inc()
}

// capped keeps the first 50 values of a peer-supplied label, tracked in seen, and folds the rest into __other__.
func (m *Metrics) capped(seen map[string]bool, v string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if seen[v] {
		return v
	}
	if len(seen) >= maxLabelValues {
		return "__other__"
	}
	seen[v] = true
	return v
}

// reuse takes the collector already registered under the same name, so building the metrics twice in one
// process, as the reconciler's tests do, shares one set.
func reuse[C any](c C, err error) (C, error) {
	var are prometheus.AlreadyRegisteredError
	if errors.As(err, &are) {
		if existing, ok := are.ExistingCollector.(C); ok {
			return existing, nil
		}
	}
	return c, err
}

// job gives a job series' label values: the workload name for a loop, none for a pushed CronJob.
func (m *Metrics) job(name string, extra ...string) []string {
	if !m.loops {
		return extra
	}
	return append([]string{name}, extra...)
}

// LoopStarted creates the loop's last-success series at 0, which a later success replaces, and sets its staleness
// threshold. CronJobs have no loop series.
func (m *Metrics) LoopStarted(name string, staleAfter time.Duration) {
	if !m.loops {
		return
	}
	m.lastSuccess.WithLabelValues(m.job(name)...)
	m.staleAfter.WithLabelValues(m.job(name)...).Set(staleAfter.Seconds())
}

func (m *Metrics) JobRun(name string, r port.JobRun) {
	for _, o := range []string{port.JobSuccess, port.JobFailure, port.JobError} {
		v := 0.0
		if o == r.Outcome {
			v = 1
		}
		m.lastOutcome.WithLabelValues(m.job(name, o)...).Set(v)
	}
	for result, n := range r.Items {
		m.lastItems.WithLabelValues(m.job(name, result)...).Set(float64(n))
	}
	m.lastDuration.WithLabelValues(m.job(name)...).Set(r.Duration.Seconds())
	if r.StaleAfter > 0 {
		m.staleAfter.WithLabelValues(m.job(name)...).Set(r.StaleAfter.Seconds())
	}
	if r.Interval > 0 && m.interval != nil {
		m.interval.WithLabelValues(m.job(name)...).Set(r.Interval.Seconds())
	}
	if r.Succeeded {
		m.lastSuccess.WithLabelValues(m.job(name)...).Set(float64(r.At.Unix()))
	}
	if m.loops {
		m.lastTick.WithLabelValues(m.job(name)...).Set(float64(r.At.Unix()))
		backlog := 0.0
		if r.Backlog {
			backlog = 1
		}
		m.backlog.WithLabelValues(m.job(name)...).Set(backlog)
	}
}

// pushJob is the Pushgateway job name of every CronJob run (§15.5).
const pushJob = "tender-service-reconciler"

// Push sends the registry's series to the Pushgateway, grouped by cronjob. POST semantics keep the series
// a failed run does not set, so a last success survives it (§15.5).
func Push(ctx context.Context, url, cronjob string, g gincommon.Gatherer) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return push.New(url, pushJob).Grouping(LabelCronJob, cronjob).Gatherer(g).AddContext(ctx)
}
