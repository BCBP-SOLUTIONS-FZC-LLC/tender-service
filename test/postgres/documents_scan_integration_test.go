//go:build integration

package postgres_test

import (
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// fakeScan is the Document Scan Service: it keeps each request and answers as the test says.
type fakeScan struct {
	mu       sync.Mutex
	requests []portdoc.ScanRequest
	reads    []uuid.UUID
	onSend   func(portdoc.ScanRequest) (portdoc.ScanReport, error)
	onRead   func(uuid.UUID) (portdoc.ScanReport, error)
	tags     *scanTags
	// tagged records whether the tag was already set when each request arrived.
	tagged []bool
}

func (f *fakeScan) RequestScan(_ context.Context, r portdoc.ScanRequest) (portdoc.ScanReport, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r)
	f.tagged = append(f.tagged, f.tags.has(r.ObjectKey+"@"+r.ObjectVersionID))
	if f.onSend != nil {
		return f.onSend(r)
	}
	return portdoc.ScanReport{}, nil
}

func (f *fakeScan) ScanStatus(_ context.Context, _, requestID uuid.UUID) (portdoc.ScanReport, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads = append(f.reads, requestID)
	if f.onRead != nil {
		return f.onRead(requestID)
	}
	return portdoc.ScanReport{}, portdoc.ErrScanUnknown
}

type scanTags struct {
	mu   sync.Mutex
	set  map[string]bool
	fail error
}

func (s *scanTags) MarkRecorded(_ context.Context, key, version string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		return s.fail
	}
	s.set[key+"@"+version] = true
	return nil
}

func (s *scanTags) CheckBucket(context.Context) error { return nil }

func (s *scanTags) has(k string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.set[k]
}

type scanMetrics struct {
	port.NopMetrics
	refused   []int
	unmatched int
	verdicts  []string
}

func (m *scanMetrics) ScanVerdict(state string) { m.verdicts = append(m.verdicts, state) }

func (m *scanMetrics) ScanRequestRefused(status int) { m.refused = append(m.refused, status) }
func (m *scanMetrics) InboundUnmatched(string)       { m.unmatched++ }

// ownedScans claims only the test's own versions, so one run never takes another test's rows.
type ownedScans struct {
	portdoc.ScanStore
	refs *[]portdoc.VersionRef
}

func (o ownedScans) ClaimScans(context.Context, int, time.Duration) ([]portdoc.VersionRef, error) {
	return *o.refs, nil
}

type scanEnv struct {
	*versionsEnv
	client   *fakeScan
	tags     *scanTags
	metrics  *scanMetrics
	refs     []portdoc.VersionRef
	verdicts *svcdoc.ScanVerdicts
}

const scanMaxAttempts = 2

func newScanEnv(t *testing.T) *scanEnv {
	t.Helper()
	tags := &scanTags{set: map[string]bool{}}
	e := &scanEnv{versionsEnv: newVersionsEnv(t), tags: tags, client: &fakeScan{tags: tags}, metrics: &scanMetrics{}}
	pool := tenantPool(t, postgres.RoleLoop)
	gate := svclc.NewLockGate(pglc.NewStore(pool))
	store := pgauth.NewStore(pool)
	files := svcauth.New(svcauth.Deps{Tx: postgres.NewTransactor(pool), Store: store, Reads: store, Tenders: gate, Engine: &fakeEngine{},
		Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(),
		Artifacts: svcseal.NewArtifacts(pgseal.NewStore(pool), nil, nil, pgevidence.NewLog())})
	e.verdicts = svcdoc.NewScanVerdicts(postgres.NewTransactor(pool), pgdoc.NewStore(pool), gate,
		pgevidence.NewLog(), postgres.NewOutbox(), e.metrics, nopLog{}, scanMaxAttempts).WithFiles(pgdoc.NewStore(pool).Files(), files)
	return e
}

// job builds the scan job; statusAfter and timeout of zero make the next run read the status or end the attempt.
func (e *scanEnv) job(t *testing.T, statusAfter, timeout time.Duration) *svcdoc.ScanJob {
	t.Helper()
	pool := tenantPool(t, postgres.RoleLoop)
	return svcdoc.NewScanJob(svcdoc.ScanJobConfig{Batch: 100, Lease: time.Minute, StatusAfter: statusAfter, AttemptTimeout: timeout,
		Policy: lifecycle.RetryPolicy{Base: time.Minute, Cap: time.Hour}, Bucket: "documents"},
		postgres.NewTransactor(pool), ownedScans{ScanStore: pgdoc.NewStore(pool), refs: &e.refs}, e.objects, e.tags, e.client, e.verdicts, nopLog{}).
		WithMetrics(e.metrics)
}

func (e *scanEnv) run(t *testing.T, statusAfter, timeout time.Duration, versions ...documents.Version) {
	t.Helper()
	e.refs = e.refs[:0]
	for _, v := range versions {
		e.refs = append(e.refs, portdoc.VersionRef{TenantID: v.TenantID, VersionID: v.ID})
	}
	_, err := e.job(t, statusAfter, timeout).RunOnce(context.Background())
	require.NoError(t, err)
}

// §7.2.22 step 3: a staging object the storage says is missing blocks the version and everything sharing its bytes.
func TestScanBlocksAFileWhoseStagingObjectIsMissing(t *testing.T) {
	e := newScanEnv(t)
	tender := e.tender(t)
	content := []byte("lost upload")
	original := e.recordPending(t, tender, "a.pdf", content)
	duplicate := e.recordPending(t, tender, "b.pdf", content)
	require.NoError(t, e.objects.DeleteStaged(context.Background(), documents.StagingKey(e.id.TenantID, original.ID)))

	e.run(t, time.Hour, time.Hour, original)

	for _, v := range []documents.Version{original, duplicate} {
		got := scanOf(t, v.ID)
		assert.Equal(t, scanColumns{State: "failed", Ingest: "quarantined", Reason: "object_missing"}, got)
		assert.Equal(t, []string{"user:" + e.id.UserID.String()}, toldAbout(t, v.ID))
	}
	assert.Empty(t, e.client.requests, "no scan is asked for")
	assert.Equal(t, "0", schemaScalar(t, `SELECT count(*)::text FROM scan_request WHERE target_id = $1`, original.ID))
	assert.Equal(t, []string{"failed"}, e.metrics.verdicts)
}

type scanColumns struct {
	State, Ingest, Reason, Request, Object string
	Attempts                               int
	Requested, Accepted, Waiting           bool
}

func scanOf(t *testing.T, version uuid.UUID) scanColumns {
	t.Helper()
	var c scanColumns
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT scan_state::text, ingest_state::text, COALESCE(quarantine_reason, ''),
		COALESCE(scan_request_id::text, ''), COALESCE(scan_object_version_id, ''), scan_attempts, scan_requested_at IS NOT NULL,
		scan_accepted_at IS NOT NULL, COALESCE(scan_next_attempt_at > clock_timestamp(), false) FROM document_version WHERE id = $1`, version).
		Scan(&c.State, &c.Ingest, &c.Reason, &c.Request, &c.Object, &c.Attempts, &c.Requested, &c.Accepted, &c.Waiting))
	return c
}

// report is the completed answer to a request.
func report(r portdoc.ScanRequest, state documents.ScanState, reason string, threats ...string) portdoc.ScanReport {
	return portdoc.ScanReport{Completed: true, ObjectKey: r.ObjectKey, ObjectVersionID: r.ObjectVersionID, SHA256: r.SHA256,
		Verdict: state, Reason: reason, Threats: threats, Engine: "stub 1", ScannedAt: time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)}
}

func (e *scanEnv) roles(t *testing.T) *svcdoc.Roles {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	return svcdoc.NewRoles(tx, svclc.NewGate(e.tenders), pgdoc.NewStore(pool), fixedProfile{testProfile(t)}, &fakeIngestion{},
		pgevidence.NewLog(), postgres.NewOutbox(), write.NewRunner(tx, pgidem.NewStore()), time.Minute)
}

func (e *scanEnv) download(t *testing.T, tender uuid.UUID, v documents.Version) (string, error) {
	t.Helper()
	_, body, err := e.docs.Content(e.ctx, e.id, tender, v.DocumentID, v.ID)
	if err != nil {
		return "", err
	}
	defer func() { _ = body.Close() }()
	b, err := io.ReadAll(body)
	require.NoError(t, err)
	return string(b), nil
}

func assertCode(t *testing.T, want errcode.Code, err error) {
	t.Helper()
	got, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, want, got.Code)
}

// §7.2.22 steps 1 to 4: a recorded file is closed, its request is stored and its object tagged before the request is
// sent, and an accepted request waits for its answer.
func TestScanJobSendsAStoredRequestForAPendingFile(t *testing.T) {
	e := newScanEnv(t)
	tender := e.tender(t)
	v := e.recordPending(t, tender, "boq.pdf", []byte("bill of quantities"))
	assert.Equal(t, "pending", scanOf(t, v.ID).State, "a recorded file waits for its scan")
	_, err := e.download(t, tender, v)
	assertCode(t, errcode.DocumentScanPending, err)

	e.run(t, time.Hour, time.Hour, v)

	require.Len(t, e.client.requests, 1)
	sent, got := e.client.requests[0], scanOf(t, v.ID)
	assert.Equal(t, got.Request, sent.RequestID.String())
	assert.Equal(t, documents.StagingKey(e.id.TenantID, v.ID), sent.ObjectKey)
	assert.Equal(t, got.Object, sent.ObjectVersionID)
	assert.Equal(t, v.ContentHash, sent.SHA256)
	assert.Equal(t, v.SizeBytes, sent.SizeBytes)
	assert.Equal(t, []bool{true}, e.client.tagged, "the staging version is tagged before the request is sent")
	assert.True(t, got.Accepted)
	assert.True(t, got.Waiting, "the next step waits for SCAN_STATUS_AFTER")
	assert.Equal(t, "1", schemaScalar(t, `SELECT count(*)::text FROM scan_request WHERE tenant_id = $1 AND request_id = $2 AND target_id = $3`,
		e.id.TenantID, sent.RequestID, v.ID))
	_, err = e.download(t, tender, v)
	assertCode(t, errcode.DocumentScanPending, err)
}

// §7.2.22 step 5: an accepted request with no event is read through the status route and applied.
func TestScanJobAppliesAnAnswerWhoseEventWasLost(t *testing.T) {
	e := newScanEnv(t)
	tender := e.tender(t)
	v := e.recordPending(t, tender, "boq.pdf", []byte("bill of quantities"))
	e.run(t, 0, time.Hour, v)
	e.client.onRead = func(uuid.UUID) (portdoc.ScanReport, error) {
		return report(e.client.requests[0], documents.ScanClean, ""), nil
	}

	e.run(t, 0, time.Hour, v)

	assert.Equal(t, "clean", scanOf(t, v.ID).State)
	require.Len(t, e.client.requests, 1, "the request is not sent again")
}

// §7.2.22 step 4: an outage keeps the request and counts nothing; a refusal is counted for its alert.
func TestScanJobRepeatsTheSameRequestWhileTheServiceCannotAnswer(t *testing.T) {
	for name, fail := range map[string]error{
		"unavailable":  portdoc.ErrScanUnavailable,
		"rate limited": &portdoc.ScanBusyError{RetryAfter: 2 * time.Hour},
		"refused":      &portdoc.ScanRefusedError{Status: 403},
	} {
		t.Run(name, func(t *testing.T) {
			e := newScanEnv(t)
			v := e.recordPending(t, e.tender(t), "boq.pdf", []byte("bill of quantities"))
			e.client.onSend = func(portdoc.ScanRequest) (portdoc.ScanReport, error) { return portdoc.ScanReport{}, fail }

			e.run(t, time.Hour, time.Hour, v)
			first := scanOf(t, v.ID)
			e.run(t, time.Hour, time.Hour, v)

			require.Len(t, e.client.requests, 2)
			assert.Equal(t, e.client.requests[0].RequestID, e.client.requests[1].RequestID)
			assert.Equal(t, "pending", first.State)
			assert.Zero(t, first.Attempts)
			assert.False(t, first.Accepted)
			assert.True(t, first.Waiting, "the next send backs off")
			if name == "refused" {
				assert.Equal(t, []int{403, 403}, e.metrics.refused)
			}
			if name == "rate limited" {
				assert.Equal(t, "true", schemaScalar(t,
					`SELECT (scan_next_attempt_at > clock_timestamp() + interval '90 minutes')::text FROM document_version WHERE id = $1`, v.ID),
					"the service's Retry-After is kept")
			}
		})
	}
}

// §7.2.22 step 3: a tag that cannot be set sends nothing.
func TestScanJobSendsNothingWhileTheTagCannotBeSet(t *testing.T) {
	e := newScanEnv(t)
	v := e.recordPending(t, e.tender(t), "boq.pdf", []byte("bill of quantities"))
	e.tags.fail = assert.AnError

	e.run(t, time.Hour, time.Hour, v)

	assert.Empty(t, e.client.requests)
	assert.True(t, scanOf(t, v.ID).Waiting)
}

// §7.2.22 steps 4 and 7: a rejected request is a counted failure, and SCAN_MAX_ATTEMPTS of them quarantine the file.
// Step 10: only then a Tender Admin's retry returns it to pending.
func TestScanJobCountsRejectedRequestsUpToTheBound(t *testing.T) {
	e := newScanEnv(t)
	tender := e.tender(t)
	v := e.recordPending(t, tender, "boq.pdf", []byte("bill of quantities"))
	e.client.onSend = func(portdoc.ScanRequest) (portdoc.ScanReport, error) {
		return portdoc.ScanReport{}, portdoc.ErrScanRejected
	}

	e.run(t, time.Hour, time.Hour, v)
	first := scanOf(t, v.ID)
	assert.Equal(t, 1, first.Attempts)
	assert.Equal(t, "pending", first.State)
	e.run(t, time.Hour, time.Hour, v)

	got := scanOf(t, v.ID)
	assert.Equal(t, "failed", got.State)
	assert.Equal(t, "quarantined", got.Ingest)
	assert.Equal(t, documents.ReasonEngineError, got.Reason)
	require.Len(t, e.client.requests, 2)
	assert.NotEqual(t, e.client.requests[0].RequestID, e.client.requests[1].RequestID, "a new attempt has a new request id")
	_, err := e.download(t, tender, v)
	assertCode(t, errcode.DocumentBlocked, err)

	retried, err := e.roles(t).Retry(e.ctx, e.id, e.key(), tender, v.DocumentID, v.ID)
	require.NoError(t, err)
	assert.Equal(t, documents.ScanPending, retried.ScanState)
	after := scanOf(t, v.ID)
	assert.Equal(t, "received", after.Ingest)
	assert.Zero(t, after.Attempts)
	assert.False(t, after.Requested)
}

// §7.2.22 step 5: at SCAN_ATTEMPT_TIMEOUT the status decides whether the attempt counts.
func TestScanJobEndsAnAttemptThatRanOutOfTime(t *testing.T) {
	for name, c := range map[string]struct {
		read     error
		attempts int
	}{
		"the service holds no verdict": {portdoc.ErrScanUnknown, 1},
		"the service cannot be asked":  {portdoc.ErrScanUnavailable, 0},
	} {
		t.Run(name, func(t *testing.T) {
			e := newScanEnv(t)
			v := e.recordPending(t, e.tender(t), "boq.pdf", []byte("bill of quantities"))
			e.run(t, time.Hour, time.Hour, v)
			e.client.onRead = func(uuid.UUID) (portdoc.ScanReport, error) { return portdoc.ScanReport{}, c.read }

			e.run(t, time.Hour, 0, v)

			got := scanOf(t, v.ID)
			assert.Equal(t, c.attempts, got.Attempts)
			assert.Equal(t, "pending", got.State)
			assert.False(t, got.Requested, "a new attempt starts")
		})
	}
}

// §7.2.22 step 12: the same bytes recorded again take the object and the state of the live original.
func TestADuplicateTakesTheScanStateOfItsOriginal(t *testing.T) {
	e := newScanEnv(t)
	tender := e.tender(t)
	content := []byte("site drawing")
	original := e.recordPending(t, tender, "a.pdf", content)
	pending := e.recordPending(t, tender, "b.pdf", content)
	assert.Equal(t, "pending", scanOf(t, pending.ID).State)
	e.client.onSend = func(r portdoc.ScanRequest) (portdoc.ScanReport, error) {
		return report(r, documents.ScanClean, ""), nil
	}

	e.run(t, time.Hour, time.Hour, original)
	later := e.recordPending(t, tender, "c.pdf", content)

	assert.Equal(t, "clean", scanOf(t, pending.ID).State, "the verdict applies to every version that shares the object")
	assert.Equal(t, "clean", scanOf(t, later.ID).State)
}

// Another tenant sees neither the file nor its scan request.
func TestAScannedFileStaysInvisibleToAnotherTenant(t *testing.T) {
	e := newScanEnv(t)
	tender := e.tender(t)
	v := e.recordPending(t, tender, "boq.pdf", []byte("bill of quantities"))
	e.run(t, time.Hour, time.Hour, v)
	other := e.id
	other.TenantID = uuid.New()

	_, _, err := e.docs.Content(asTenant(other.TenantID), other, tender, v.DocumentID, v.ID)
	require.Error(t, err)
	store := pgdoc.NewStore(tenantPool(t, postgres.RoleApp))
	_, err = store.ScanRequest(asTenant(other.TenantID), other.TenantID, e.client.requests[0].RequestID)
	assert.ErrorIs(t, err, documents.ErrNotFound)
}

// §4.2.5 and §13.4: the job claims due versions across tenants under a lease, and the gauge reads the oldest one under
// the system role.
func TestScanJobClaimsDueVersionsAndTheirAgeIsRead(t *testing.T) {
	e := newScanEnv(t)
	v := e.recordPending(t, e.tender(t), "boq.pdf", []byte("bill of quantities"))
	ref := portdoc.VersionRef{TenantID: v.TenantID, VersionID: v.ID, Kind: documents.TargetDocumentVersion}

	age, err := pgdoc.NewStore(tenantPool(t, postgres.RoleSystem)).OldestPendingScanAge(context.Background())
	require.NoError(t, err)
	assert.Positive(t, age)

	store := pgdoc.NewStore(tenantPool(t, postgres.RoleLoop))
	first, err := store.ClaimScans(context.Background(), 100000, time.Minute)
	require.NoError(t, err)
	assert.Contains(t, first, ref)
	again, err := store.ClaimScans(context.Background(), 100000, time.Minute)
	require.NoError(t, err)
	assert.NotContains(t, again, ref, "a claimed version is leased")
}
