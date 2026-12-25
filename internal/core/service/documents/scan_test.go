package documents

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	docmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
)

type scanJobRig struct {
	store   *docmocks.MockScanStore
	objects *mocks.MockObjectStore
	tags    *mocks.MockStagingTagger
	client  *docmocks.MockScanClient
	job     *ScanJob
	now     time.Time
}

func passThrough(ctrl *gomock.Controller) *mocks.MockTransactor {
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	return tx
}

func newScanJobRig(t *testing.T) *scanJobRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	log := mocks.NewMockLogger(ctrl)
	log.EXPECT().Error(gomock.Any(), gomock.Any()).AnyTimes()
	log.EXPECT().Warn(gomock.Any(), gomock.Any()).AnyTimes()
	r := &scanJobRig{
		store: docmocks.NewMockScanStore(ctrl), objects: mocks.NewMockObjectStore(ctrl), tags: mocks.NewMockStagingTagger(ctrl),
		client: docmocks.NewMockScanClient(ctrl), now: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC),
	}
	tx := passThrough(ctrl)
	verdicts := NewScanVerdicts(tx, r.store, nil, nil, nil, port.NopMetrics{}, log, 3)
	r.job = NewScanJob(ScanJobConfig{Batch: 5, Lease: time.Minute, StatusAfter: 5 * time.Minute, AttemptTimeout: time.Hour,
		Policy: lifecycle.RetryPolicy{Base: time.Minute, Cap: 10 * time.Minute}, Bucket: "b"},
		tx, r.store, r.objects, r.tags, r.client, verdicts, log).WithMetrics(port.NopMetrics{})
	return r
}

// pending is a version with an open, accepted attempt of the given age.
func (r *scanJobRig) pending(age time.Duration) documents.Version {
	request, object := uuid.New(), "s1"
	at := r.now.Add(-age)
	return documents.Version{ID: uuid.New(), TenantID: uuid.New(), ScanState: documents.ScanPending, ScanRequestID: &request,
		ScanRequestedAt: &at, ScanAcceptedAt: &at, ScanObjectVersionID: &object}
}

// run claims v, or fails its read with getErr, and answers the item results.
func (r *scanJobRig) run(t *testing.T, v documents.Version, getErr error) map[string]int {
	t.Helper()
	ref := portdoc.VersionRef{TenantID: v.TenantID, VersionID: v.ID}
	r.store.EXPECT().ClaimScans(gomock.Any(), 5, time.Minute).Return([]portdoc.VersionRef{ref}, nil)
	r.store.EXPECT().Get(gomock.Any(), v.TenantID, v.ID).Return(v, getErr)
	if getErr == nil {
		r.store.EXPECT().Now(gomock.Any()).Return(r.now, nil)
	}
	ctx, items := port.WithItemResults(context.Background())
	n, err := r.job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	return items.Counts()
}

func itemResult(result string) map[string]int {
	out := map[string]int{port.ItemSkipped: 0, port.ItemRetry: 0, port.ItemTerminal: 0}
	if result != "" {
		out[result] = 1
	}
	return out
}

func TestScanJobClaimFailureEndsTheRun(t *testing.T) {
	r := newScanJobRig(t)
	r.store.EXPECT().ClaimScans(gomock.Any(), 5, time.Minute).Return(nil, assert.AnError)
	_, err := r.job.RunOnce(context.Background())
	assert.ErrorIs(t, err, assert.AnError)
}

func TestScanJobSkipsAFileThatNeedsNoStep(t *testing.T) {
	t.Run("gone", func(t *testing.T) {
		r := newScanJobRig(t)
		assert.Equal(t, itemResult(port.ItemSkipped), r.run(t, documents.Version{}, documents.ErrNotFound))
	})
	t.Run("no longer pending", func(t *testing.T) {
		r := newScanJobRig(t)
		assert.Equal(t, itemResult(port.ItemSkipped), r.run(t, documents.Version{ScanState: documents.ScanClean}, nil))
	})
	t.Run("a failed read is retry", func(t *testing.T) {
		r := newScanJobRig(t)
		assert.Equal(t, itemResult(port.ItemRetry), r.run(t, documents.Version{}, assert.AnError))
	})
	t.Run("the status is not due yet", func(t *testing.T) {
		r := newScanJobRig(t)
		v := r.pending(time.Minute)
		r.store.EXPECT().ScheduleScan(gomock.Any(), v.TenantID, v.ID, 4*time.Minute).Return(nil)
		assert.Equal(t, itemResult(port.ItemSkipped), r.run(t, v, nil))
	})
}

func TestScanJobStartOfAnAttempt(t *testing.T) {
	unopened := func() documents.Version {
		return documents.Version{ID: uuid.New(), TenantID: uuid.New(), ScanState: documents.ScanPending}
	}
	t.Run("a staging object that cannot be read waits for the cap", func(t *testing.T) {
		for name, head := range map[string]error{"unreadable": assert.AnError, "timed out": context.DeadlineExceeded, "unversioned": nil} {
			t.Run(name, func(t *testing.T) {
				r := newScanJobRig(t)
				v := unopened()
				r.objects.EXPECT().Head(gomock.Any(), documents.StagingKey(v.TenantID, v.ID)).Return(port.ObjectInfo{}, head)
				r.store.EXPECT().ScheduleScan(gomock.Any(), v.TenantID, v.ID, 10*time.Minute).Return(nil)
				assert.Equal(t, itemResult(port.ItemRetry), r.run(t, v, nil))
			})
		}
	})
	t.Run("a missing staging object blocks the version", func(t *testing.T) {
		for name, c := range map[string]struct {
			read   error
			result string
		}{"gone by the block": {read: documents.ErrNotFound, result: port.ItemTerminal}, "block fails": {read: assert.AnError, result: port.ItemRetry}} {
			t.Run(name, func(t *testing.T) {
				r := newScanJobRig(t)
				v := unopened()
				r.objects.EXPECT().Head(gomock.Any(), gomock.Any()).Return(port.ObjectInfo{}, port.ErrObjectMissing)
				r.tags.EXPECT().CheckBucket(gomock.Any()).Return(nil)
				r.store.EXPECT().Get(gomock.Any(), v.TenantID, v.ID).Return(v, nil)
				r.store.EXPECT().Get(gomock.Any(), v.TenantID, v.ID).Return(documents.Version{}, c.read)
				if c.result == port.ItemRetry {
					r.store.EXPECT().ScheduleScan(gomock.Any(), v.TenantID, v.ID, 10*time.Minute).Return(nil)
				}
				r.store.EXPECT().ClaimScans(gomock.Any(), 5, time.Minute).Return([]portdoc.VersionRef{{TenantID: v.TenantID, VersionID: v.ID}}, nil)
				r.store.EXPECT().Now(gomock.Any()).Return(r.now, nil)
				ctx, items := port.WithItemResults(context.Background())

				_, err := r.job.RunOnce(ctx)

				require.NoError(t, err)
				assert.Equal(t, itemResult(c.result), items.Counts())
			})
		}
	})
	t.Run("a bucket that does not answer blocks nothing and waits", func(t *testing.T) {
		r := newScanJobRig(t)
		v := unopened()
		r.objects.EXPECT().Head(gomock.Any(), gomock.Any()).Return(port.ObjectInfo{}, port.ErrObjectMissing)
		r.tags.EXPECT().CheckBucket(gomock.Any()).Return(assert.AnError)
		r.store.EXPECT().ScheduleScan(gomock.Any(), v.TenantID, v.ID, 10*time.Minute).Return(nil)
		assert.Equal(t, itemResult(port.ItemRetry), r.run(t, v, nil))
	})
	t.Run("an attempt another run opened is left to it", func(t *testing.T) {
		r := newScanJobRig(t)
		v := unopened()
		r.objects.EXPECT().Head(gomock.Any(), gomock.Any()).Return(port.ObjectInfo{VersionID: "s1"}, nil)
		taken := v
		taken.ScanRequestedAt = &r.now
		r.store.EXPECT().GetForUpdate(gomock.Any(), v.TenantID, v.ID).Return(taken, nil)
		assert.Equal(t, itemResult(port.ItemSkipped), r.run(t, v, nil))
	})
	t.Run("a failed lock is retry", func(t *testing.T) {
		r := newScanJobRig(t)
		v := unopened()
		r.objects.EXPECT().Head(gomock.Any(), gomock.Any()).Return(port.ObjectInfo{VersionID: "s1"}, nil)
		r.store.EXPECT().GetForUpdate(gomock.Any(), v.TenantID, v.ID).Return(documents.Version{}, assert.AnError)
		assert.Equal(t, itemResult(port.ItemRetry), r.run(t, v, nil))
	})
}

func TestScanJobAfterTheSend(t *testing.T) {
	// unaccepted is an attempt still to be sent.
	unaccepted := func(r *scanJobRig) documents.Version {
		v := r.pending(2 * time.Minute)
		v.ScanAcceptedAt = nil
		return v
	}
	t.Run("a failed store of the acceptance is retry", func(t *testing.T) {
		r := newScanJobRig(t)
		v := unaccepted(r)
		r.tags.EXPECT().MarkRecorded(gomock.Any(), gomock.Any(), "s1").Return(nil)
		r.client.EXPECT().RequestScan(gomock.Any(), gomock.Any()).Return(portdoc.ScanReport{}, nil)
		r.store.EXPECT().MarkScanAccepted(gomock.Any(), v.TenantID, v.ID, *v.ScanRequestID).Return(assert.AnError)
		assert.Equal(t, itemResult(port.ItemRetry), r.run(t, v, nil))
	})
	t.Run("the next send waits as long as the attempt is old", func(t *testing.T) {
		r := newScanJobRig(t)
		v := unaccepted(r)
		r.tags.EXPECT().MarkRecorded(gomock.Any(), gomock.Any(), "s1").Return(nil)
		r.client.EXPECT().RequestScan(gomock.Any(), gomock.Any()).Return(portdoc.ScanReport{}, portdoc.ErrScanUnavailable)
		r.store.EXPECT().ScheduleScan(gomock.Any(), v.TenantID, v.ID, 2*time.Minute).Return(nil)
		assert.Equal(t, itemResult(port.ItemRetry), r.run(t, v, nil))
	})
}

func TestScanJobStatusRead(t *testing.T) {
	for name, c := range map[string]struct {
		report portdoc.ScanReport
		err    error
		result string
	}{
		"not completed":     {result: ""},
		"refused":           {err: &portdoc.ScanRefusedError{Status: 401}, result: port.ItemRetry},
		"cannot be applied": {report: portdoc.ScanReport{Completed: true}, result: port.ItemRetry},
	} {
		t.Run(name, func(t *testing.T) {
			r := newScanJobRig(t)
			v := r.pending(10 * time.Minute)
			r.client.EXPECT().ScanStatus(gomock.Any(), v.TenantID, *v.ScanRequestID).Return(c.report, c.err)
			if c.report.Completed {
				r.store.EXPECT().ScanRequest(gomock.Any(), v.TenantID, *v.ScanRequestID).Return(documents.ScanRequestRecord{}, assert.AnError)
			} else {
				r.store.EXPECT().ScheduleScan(gomock.Any(), v.TenantID, v.ID, 5*time.Minute).Return(nil)
			}
			assert.Equal(t, itemResult(c.result), r.run(t, v, nil))
		})
	}
}

func TestScanJobAttemptEndAtItsTimeout(t *testing.T) {
	t.Run("an attempt already ended is left", func(t *testing.T) {
		r := newScanJobRig(t)
		v := r.pending(time.Hour)
		r.client.EXPECT().ScanStatus(gomock.Any(), v.TenantID, *v.ScanRequestID).Return(portdoc.ScanReport{}, portdoc.ErrScanUnavailable)
		r.store.EXPECT().EndScanAttempt(gomock.Any(), v.TenantID, v.ID, *v.ScanRequestID, false).Return(0, documents.ErrNotFound)
		assert.Equal(t, itemResult(port.ItemRetry), r.run(t, v, nil))
	})
	t.Run("an answer that arrived is applied", func(t *testing.T) {
		r := newScanJobRig(t)
		v := r.pending(time.Hour)
		r.client.EXPECT().ScanStatus(gomock.Any(), v.TenantID, *v.ScanRequestID).
			Return(portdoc.ScanReport{Completed: true, ObjectKey: stagedKey(v.TenantID, v), ObjectVersionID: "s1"}, nil)
		r.store.EXPECT().ScanRequest(gomock.Any(), v.TenantID, *v.ScanRequestID).Return(documents.ScanRequestRecord{}, documents.ErrNotFound)
		assert.Equal(t, itemResult(""), r.run(t, v, nil))
	})
	// §7.2.22 step 5: a report for other bytes would otherwise be read again for ever.
	t.Run("an answer that does not apply counts as a failed attempt", func(t *testing.T) {
		r := newScanJobRig(t)
		v := r.pending(time.Hour)
		request := documents.ScanRequestRecord{RequestID: *v.ScanRequestID, TargetKind: documents.TargetDocumentVersion, TargetID: v.ID,
			ObjectKey: stagedKey(v.TenantID, v), ObjectVersionID: "s1"}
		r.client.EXPECT().ScanStatus(gomock.Any(), v.TenantID, *v.ScanRequestID).Return(portdoc.ScanReport{Completed: true,
			Verdict: documents.ScanClean, ObjectKey: request.ObjectKey, ObjectVersionID: "s0"}, nil)
		r.store.EXPECT().ScanRequest(gomock.Any(), v.TenantID, *v.ScanRequestID).Return(request, nil)
		r.store.EXPECT().Get(gomock.Any(), v.TenantID, v.ID).Return(v, nil).Times(2)
		r.store.EXPECT().GetForUpdate(gomock.Any(), v.TenantID, v.ID).Return(v, nil)
		r.store.EXPECT().EndScanAttempt(gomock.Any(), v.TenantID, v.ID, *v.ScanRequestID, true).Return(1, nil)
		r.store.EXPECT().RecordScanVerdict(gomock.Any(), v.TenantID, *v.ScanRequestID, documents.ScanFailed, documents.ReasonEngineError).
			Return(nil)
		assert.Equal(t, itemResult(port.ItemRetry), r.run(t, v, nil))
	})
}
