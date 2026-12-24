package port

import (
	"errors"
	"io"
	"sync/atomic"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
)

// Metrics records the service metrics of LLD §13.4 and §13.5 that the built code emits.
type Metrics interface {
	StageEngineCall(call, result string)
	TenderMoved(toState string)
	DocumentRecorded(d time.Duration)
	ArchiveExpansion(result string)
	// HandoverResult counts what the mail intake path did (LLD §17.2).
	HandoverResult(result string)
	IngestionRetry(outcome string)
	ExtractionCall(result string)
	ExtractionOutcome(outcome string, n int)
	StagingHashMismatch()
	// ScanRequestRefused counts a 401 or 403 of the Document Scan Service (§13.4).
	ScanRequestRefused(status int)
	// ScanVerdict counts a scan verdict applied to files.
	ScanVerdict(verdict string)
	EvidenceAppend(chain string)
	IdempotencyOutcome(result string)
	InboundUnmatched(eventType string)
	InboundUnknownType(queue, eventType string)
	// ConsumerAfterStepFailure counts an after-commit step of an inbound event that failed and was acknowledged (§6.3.2 step 10).
	ConsumerAfterStepFailure(eventType string)
	// LoopStarted exports a loop's series before its first pass: a last success of 0 until a pass succeeds, and the
	// threshold after which TenderJobStale reads the loop as stale (§13.5).
	LoopStarted(name string, staleAfter time.Duration)
	// ChainVerificationBroken sets the broken chains a verification run found; run is daily or full (§13.4).
	ChainVerificationBroken(run string, broken int)
	// CheckpointAnchor counts a tenant checkpoint's anchor by outcome, success or error (§13.4).
	CheckpointAnchor(outcome string)
	// EvidenceDefaultPartitionRows sets the rows found in the default partition of the evidence log (§13.4).
	EvidenceDefaultPartitionRows(rows int)
	// ChainAppendRefused counts an evidence append the chain trigger refused (§10.5 rule 7).
	ChainAppendRefused()
	// SecurityEvent counts a security event of §12.16 rule 9 by its fixed name.
	SecurityEvent(event string)
	// AutomationRunsQuiet sets the live Automation runs found with no generation event past the quiet bound (§7.3.26 item 4).
	AutomationRunsQuiet(runs int)
	// ApprovalStage records the time of one step of a Deliverable approval, or of the whole call as stage total (§14.2).
	ApprovalStage(stage string, d time.Duration)
	// DurabilityRun sets the gauges of one durability reconciler run for its shard: the mismatches by check, the orphan
	// sealed objects, and the shard's last success when the run read every tenant (§7.4.14 step 12).
	DurabilityRun(shard int, mismatches map[string]int, orphans int, finished bool)
	// JobRun records one pass of a loop or one CronJob run under name.
	JobRun(name string, r JobRun)
	// PeerUnmapped counts a peer answer that no mapping covers. dependency is the §13.1 peer name and code the peer's
	// errorCode, else its HTTP status (§16.1.5 rule 4).
	PeerUnmapped(dependency, code string)
	// DecryptFailure counts a failed decrypt or data key unwrap by reason: engine_unavailable, key_missing or
	// context_mismatch (§13.4).
	DecryptFailure(reason string)
	// CacheRequest counts one cache read of a family by result: hit, miss, stale or error (§11.1 rule 8).
	CacheRequest(family, result string)
	// EvidenceIntegrityFailure counts a sealed copy that a download found missing or failing its integrity check, by kind
	// (submission or artifact) and reason (missing or mismatch).
	EvidenceIntegrityFailure(kind, reason string)
	// ResponseResultStoreFailure counts an outside answer result, or its terminal-failure record, that was not stored
	// after the retry.
	ResponseResultStoreFailure()
	// CitationStoreFailure counts an Assistance draft whose citation row was not stored, so a later accept or
	// regenerate of that draft finds no citation.
	CitationStoreFailure()
	// RateLimited counts a call a limiter refused with 429 RATE_LIMITED, by limiter and the scope whose window was full:
	// user or tenant (§13.4).
	RateLimited(limiter, scope string)
	// ProfileResolution records the time of one Domain Profile resolution by source: cache when no call to the Domain
	// Profile Service was made, origin when one was (§13.4).
	ProfileResolution(source string, d time.Duration)
	// MoveCopyDeleteFailure counts an object that a version move copied into the target Tender and could not delete
	// after the move did not commit, so the object stays orphaned (§7.2.7 step 3).
	MoveCopyDeleteFailure()
	// PackageClosed counts a Package the deadline job closed at its offer due date, by the state it reached:
	// offers_received or under_evaluation (§13.4).
	PackageClosed(result string)
	// SecurityExpired counts a security the deadline job moved to expired (§13.4).
	SecurityExpired()
}

type JobRun struct {
	Outcome  string
	Items    map[string]int
	Duration time.Duration
	// Succeeded is true when the run finished every item it claimed.
	Succeeded bool
	At        time.Time
	Backlog   bool
	// Interval and StaleAfter are a CronJob's schedule interval and staleness threshold (§15.2).
	Interval   time.Duration
	StaleAfter time.Duration
}

// Outcomes of a job run (§13.5).
const (
	JobSuccess = "success"
	JobFailure = "failure"
	JobError   = "error"
)

// NopMetrics records nothing; services start with it until the composition root sets the real one.
type NopMetrics struct{}

var _ Metrics = NopMetrics{}

func (NopMetrics) StageEngineCall(string, string)          {}
func (NopMetrics) TenderMoved(string)                      {}
func (NopMetrics) DocumentRecorded(time.Duration)          {}
func (NopMetrics) ArchiveExpansion(string)                 {}
func (NopMetrics) HandoverResult(string)                   {}
func (NopMetrics) IngestionRetry(string)                   {}
func (NopMetrics) ExtractionCall(string)                   {}
func (NopMetrics) ExtractionOutcome(string, int)           {}
func (NopMetrics) StagingHashMismatch()                    {}
func (NopMetrics) ScanRequestRefused(int)                  {}
func (NopMetrics) ScanVerdict(string)                      {}
func (NopMetrics) EvidenceAppend(string)                   {}
func (NopMetrics) IdempotencyOutcome(string)               {}
func (NopMetrics) InboundUnmatched(string)                 {}
func (NopMetrics) InboundUnknownType(string, string)       {}
func (NopMetrics) ConsumerAfterStepFailure(string)         {}
func (NopMetrics) LoopStarted(string, time.Duration)       {}
func (NopMetrics) JobRun(string, JobRun)                   {}
func (NopMetrics) PeerUnmapped(string, string)             {}
func (NopMetrics) DecryptFailure(string)                   {}
func (NopMetrics) CacheRequest(string, string)             {}
func (NopMetrics) EvidenceIntegrityFailure(string, string) {}
func (NopMetrics) ResponseResultStoreFailure()             {}
func (NopMetrics) CitationStoreFailure()                   {}
func (NopMetrics) MoveCopyDeleteFailure()                  {}
func (NopMetrics) PackageClosed(string)                    {}
func (NopMetrics) SecurityExpired()                        {}
func (NopMetrics) RateLimited(string, string)              {}
func (NopMetrics) ProfileResolution(string, time.Duration) {}

func (NopMetrics) ChainAppendRefused()                          {}
func (NopMetrics) SecurityEvent(string)                         {}
func (NopMetrics) AutomationRunsQuiet(int)                      {}
func (NopMetrics) ApprovalStage(string, time.Duration)          {}
func (NopMetrics) ChainVerificationBroken(string, int)          {}
func (NopMetrics) CheckpointAnchor(string)                      {}
func (NopMetrics) EvidenceDefaultPartitionRows(int)             {}
func (NopMetrics) DurabilityRun(int, map[string]int, int, bool) {}

// CountTampered counts an object read that failed its integrity check under reason tampered (LLD §16.16 rule 5).
func CountTampered(m Metrics, err error) error {
	if m != nil && errors.Is(err, envelope.ErrTampered) {
		m.DecryptFailure("tampered")
	}
	return err
}

// TamperCounting counts the first tampered error of r once (LLD §16.16 rule 5).
func TamperCounting(m Metrics, r io.Reader) io.Reader {
	return &tamperReader{m: m, r: r}
}

type tamperReader struct {
	m       Metrics
	r       io.Reader
	counted bool
}

func (t *tamperReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if err != nil && !t.counted && errors.Is(err, envelope.ErrTampered) {
		t.counted = true
		_ = CountTampered(t.m, err)
	}
	return n, err
}

// TamperCountingAt counts the first tampered error of r once (LLD §16.16 rule 5).
func TamperCountingAt(m Metrics, r io.ReaderAt) io.ReaderAt {
	return &tamperReaderAt{m: m, r: r}
}

type tamperReaderAt struct {
	m       Metrics
	r       io.ReaderAt
	counted atomic.Bool
}

func (t *tamperReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := t.r.ReadAt(p, off)
	if err != nil && errors.Is(err, envelope.ErrTampered) && t.counted.CompareAndSwap(false, true) {
		_ = CountTampered(t.m, err)
	}
	return n, err
}
