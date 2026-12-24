package commercial

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	commercialmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/commercial"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

type copiesRig struct {
	svc    *Copies
	store  *commercialmocks.MockCopyStore
	cited  *commercialmocks.MockCopyCiter
	tenant uuid.UUID
}

func newCopiesRig(t *testing.T) *copiesRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	r := &copiesRig{store: commercialmocks.NewMockCopyStore(ctrl), cited: commercialmocks.NewMockCopyCiter(ctrl), tenant: uuid.New()}
	r.svc = NewCopies(r.store, r.cited)
	return r
}

func (r *copiesRig) locked(state commercial.CopyState) {
	r.store.EXPECT().EnsureState(gomock.Any(), r.tenant).Return(nil)
	r.store.EXPECT().LockState(gomock.Any(), r.tenant).Return(state, nil)
}

func TestCopiesApplyFirstEventSetsBothEpochs(t *testing.T) {
	r := newCopiesRig(t)
	doc := uuid.New()
	rec := commercial.CopyRecord{Vendor: &commercial.VendorCopy{ID: uuid.New(), PrequalificationDocumentIDs: []uuid.UUID{doc}}}
	r.locked(commercial.CopyState{})
	r.store.EXPECT().SetFirstEpoch(gomock.Any(), r.tenant, 3).Return(nil)
	r.store.EXPECT().Upsert(gomock.Any(), r.tenant, 3, rec).Return(nil)
	r.cited.EXPECT().MarkTenantLevelCited(gomock.Any(), r.tenant, []uuid.UUID{doc}).Return(nil)

	require.NoError(t, r.svc.Apply(context.Background(), r.tenant, 3, rec))
}

func TestCopiesApplyEventOfTheWantedEpochWritesTheRow(t *testing.T) {
	r := newCopiesRig(t)
	rec := commercial.CopyRecord{Client: &commercial.ClientCopy{ID: uuid.New()}}
	r.locked(commercial.CopyState{RestoreEpoch: 2, WantedEpoch: 2})
	r.store.EXPECT().Upsert(gomock.Any(), r.tenant, 2, rec).Return(nil)

	require.NoError(t, r.svc.Apply(context.Background(), r.tenant, 2, rec), "a client names no document, so nothing is cited")
}

func TestCopiesApplyHigherEpochRequestsAResync(t *testing.T) {
	r := newCopiesRig(t)
	rec := commercial.CopyRecord{Client: &commercial.ClientCopy{ID: uuid.New()}}
	r.locked(commercial.CopyState{RestoreEpoch: 2, WantedEpoch: 2})
	r.store.EXPECT().RequestResync(gomock.Any(), r.tenant, 3).Return(nil)
	r.store.EXPECT().Upsert(gomock.Any(), r.tenant, 3, rec).Return(nil)

	require.NoError(t, r.svc.Apply(context.Background(), r.tenant, 3, rec))
}

func TestCopiesApplyLowerEpochChangesNothing(t *testing.T) {
	r := newCopiesRig(t)
	r.locked(commercial.CopyState{RestoreEpoch: 1, WantedEpoch: 2})

	require.NoError(t, r.svc.Apply(context.Background(), r.tenant, 1, commercial.CopyRecord{Client: &commercial.ClientCopy{ID: uuid.New()}}))
}

func TestCopiesApplyReturnsTheStoreError(t *testing.T) {
	r := newCopiesRig(t)
	boom := errors.New("connection reset")
	r.store.EXPECT().EnsureState(gomock.Any(), r.tenant).Return(boom)

	assert.ErrorIs(t, r.svc.Apply(context.Background(), r.tenant, 1, commercial.CopyRecord{}), boom)
}

func TestCopiesApplyEventParsesThePayload(t *testing.T) {
	r := newCopiesRig(t)
	vendor := uuid.MustParse("0197a3c2-0000-7000-8000-000000000002")
	r.locked(commercial.CopyState{RestoreEpoch: 3, WantedEpoch: 3})
	r.store.EXPECT().Upsert(gomock.Any(), r.tenant, 3, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, _ int, rec commercial.CopyRecord) error {
			require.NotNil(t, rec.Vendor)
			assert.Equal(t, vendor, rec.Vendor.ID)
			return nil
		})

	err := r.svc.ApplyEvent(context.Background(), r.tenant, commercial.EventVendorChanged, []byte(`{"vendor_id":"`+vendor.String()+
		`","record_version":2,"restore_epoch":3,"name":"Gulf Steel","client_approvals":{},"prequalification_document_ids":[]}`))

	require.NoError(t, err)
}

func TestCopiesApplyEventRefusesAnUnreadablePayload(t *testing.T) {
	r := newCopiesRig(t)

	assert.ErrorIs(t, r.svc.ApplyEvent(context.Background(), r.tenant, commercial.EventVendorChanged, []byte(`{`)), ErrInvalidCopy)
	assert.ErrorIs(t, r.svc.ApplyEvent(context.Background(), r.tenant, "CompanyContactChanged", []byte(`{}`)), ErrInvalidCopy)
	assert.ErrorIs(t, r.svc.ApplyEvent(context.Background(), uuid.Nil, commercial.EventVendorChanged, []byte(`{}`)), ErrInvalidCopy,
		"an event for no tenant cannot be applied")
}

type resyncRig struct {
	svc      *Resync
	store    *commercialmocks.MockCopyStore
	cited    *commercialmocks.MockCopyCiter
	records  *commercialmocks.MockRecordsSource
	failures *lifecyclemocks.MockFailureRecorder
}

func newResyncRig(t *testing.T) *resyncRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	log := mocks.NewMockLogger(ctrl)
	log.EXPECT().Warn(gomock.Any(), gomock.Any()).AnyTimes()
	r := &resyncRig{
		store: commercialmocks.NewMockCopyStore(ctrl), cited: commercialmocks.NewMockCopyCiter(ctrl),
		records: commercialmocks.NewMockRecordsSource(ctrl), failures: lifecyclemocks.NewMockFailureRecorder(ctrl),
	}
	r.svc = NewResync(ResyncDeps{Tx: tx, Store: r.store, Cited: r.cited, Records: r.records, Failures: r.failures, Log: log})
	return r
}

func TestResyncReplacesTheCopyFromEveryPage(t *testing.T) {
	r := newResyncRig(t)
	tenant, at := uuid.New(), time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	doc := uuid.New()
	first := commercial.CopyRecord{Client: &commercial.ClientCopy{ID: uuid.New()}}
	second := commercial.CopyRecord{Library: &commercial.LibraryVersionCopy{ID: uuid.New(), DocumentVersionIDs: []uuid.UUID{doc}}}
	r.store.EXPECT().ClaimResyncs(gomock.Any(), ResyncBatch, ResyncLease).Return(
		[]portcomm.ResyncClaim{{TenantID: tenant, TargetEpoch: 4, ClaimedAt: at}}, nil)
	gomock.InOrder(
		r.records.EXPECT().RecordsPage(gomock.Any(), tenant, "").Return(portcomm.RecordsPage{Records: []commercial.CopyRecord{first}, NextCursor: "c2"}, nil),
		r.store.EXPECT().ExtendResyncLease(gomock.Any(), tenant, ResyncLease).Return(nil),
		r.records.EXPECT().RecordsPage(gomock.Any(), tenant, "c2").Return(portcomm.RecordsPage{Records: []commercial.CopyRecord{second}}, nil),
		r.store.EXPECT().ExtendResyncLease(gomock.Any(), tenant, ResyncLease).Return(nil),
		r.store.EXPECT().LockState(gomock.Any(), tenant).Return(commercial.CopyState{RestoreEpoch: 3, WantedEpoch: 4}, nil),
		r.store.EXPECT().Upsert(gomock.Any(), tenant, 4, first).Return(nil),
		r.store.EXPECT().Upsert(gomock.Any(), tenant, 4, second).Return(nil),
		r.cited.EXPECT().MarkTenantLevelCited(gomock.Any(), tenant, []uuid.UUID{doc}).Return(nil),
		r.store.EXPECT().RetireBefore(gomock.Any(), tenant, 4).Return(nil),
		r.store.EXPECT().CompleteResync(gomock.Any(), tenant, 4, at).Return(nil),
	)

	n, err := r.svc.RunOnce(context.Background())

	require.NoError(t, err)
	assert.Equal(t, 1, n)
}

func TestResyncFailedReadDefersTheTenantAndGoesOn(t *testing.T) {
	r := newResyncRig(t)
	failing, next := uuid.New(), uuid.New()
	r.store.EXPECT().ClaimResyncs(gomock.Any(), ResyncBatch, ResyncLease).Return(
		[]portcomm.ResyncClaim{{TenantID: failing, TargetEpoch: 2}, {TenantID: next, TargetEpoch: 5}}, nil)
	r.records.EXPECT().RecordsPage(gomock.Any(), failing, "").Return(portcomm.RecordsPage{}, errors.New("503"))
	r.store.EXPECT().DeferResync(gomock.Any(), failing).Return(3, nil)
	r.records.EXPECT().RecordsPage(gomock.Any(), next, "").Return(portcomm.RecordsPage{}, nil)
	r.store.EXPECT().ExtendResyncLease(gomock.Any(), next, ResyncLease).Return(nil)
	r.store.EXPECT().LockState(gomock.Any(), next).Return(commercial.CopyState{WantedEpoch: 5}, nil)
	r.store.EXPECT().RetireBefore(gomock.Any(), next, 5).Return(nil)
	r.store.EXPECT().CompleteResync(gomock.Any(), next, 5, time.Time{}).Return(nil)

	n, err := r.svc.RunOnce(context.Background())

	require.NoError(t, err, "a failed read keeps the copy as it was and is retried with backoff")
	assert.Equal(t, 1, n)
}

func TestResyncTwentyFourthFailureRecordsATerminalFailure(t *testing.T) {
	r := newResyncRig(t)
	tenant := uuid.New()
	r.store.EXPECT().ClaimResyncs(gomock.Any(), ResyncBatch, ResyncLease).Return([]portcomm.ResyncClaim{{TenantID: tenant, TargetEpoch: 2}}, nil)
	r.records.EXPECT().RecordsPage(gomock.Any(), tenant, "").Return(portcomm.RecordsPage{}, errors.New("timeout"))
	r.store.EXPECT().DeferResync(gomock.Any(), tenant).Return(ResyncTerminalTry, nil)
	var got portlc.TerminalFailure
	r.failures.EXPECT().Record(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, f portlc.TerminalFailure) error {
		got = f
		return nil
	})

	n, err := r.svc.RunOnce(context.Background())

	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Equal(t, commercial.OperationCompanyCopyResync, got.Operation)
	assert.Equal(t, tenant, got.TenantID)
	assert.Equal(t, ResyncTerminalTry, got.Attempts)
	assert.Nil(t, got.TenderID, "the failure is on the tenant chain")
}

func TestResyncLaterFailuresRecordNoFurtherTerminalFailure(t *testing.T) {
	r := newResyncRig(t)
	tenant := uuid.New()
	r.store.EXPECT().ClaimResyncs(gomock.Any(), ResyncBatch, ResyncLease).Return([]portcomm.ResyncClaim{{TenantID: tenant, TargetEpoch: 2}}, nil)
	r.records.EXPECT().RecordsPage(gomock.Any(), tenant, "").Return(portcomm.RecordsPage{}, errors.New("timeout"))
	r.store.EXPECT().DeferResync(gomock.Any(), tenant).Return(ResyncTerminalTry+1, nil)

	_, err := r.svc.RunOnce(context.Background())

	require.NoError(t, err, "the job keeps retrying at the cap and records the failure once")
}

func TestResyncFailedWriteDefersTheTenantGoesOnAndFailsTheRun(t *testing.T) {
	r := newResyncRig(t)
	failing, next := uuid.New(), uuid.New()
	boom := errors.New("duplicate key")
	r.store.EXPECT().ClaimResyncs(gomock.Any(), ResyncBatch, ResyncLease).Return(
		[]portcomm.ResyncClaim{{TenantID: failing, TargetEpoch: 2}, {TenantID: next, TargetEpoch: 5}}, nil)
	for _, tenant := range []uuid.UUID{failing, next} {
		r.records.EXPECT().RecordsPage(gomock.Any(), tenant, "").Return(portcomm.RecordsPage{}, nil)
		r.store.EXPECT().ExtendResyncLease(gomock.Any(), tenant, ResyncLease).Return(nil)
	}
	r.store.EXPECT().LockState(gomock.Any(), failing).Return(commercial.CopyState{}, boom)
	r.store.EXPECT().DeferResync(gomock.Any(), failing).Return(ResyncTerminalTry, nil)
	var got portlc.TerminalFailure
	r.failures.EXPECT().Record(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, f portlc.TerminalFailure) error {
		got = f
		return nil
	})
	r.store.EXPECT().LockState(gomock.Any(), next).Return(commercial.CopyState{WantedEpoch: 5}, nil)
	r.store.EXPECT().RetireBefore(gomock.Any(), next, 5).Return(nil)
	r.store.EXPECT().CompleteResync(gomock.Any(), next, 5, time.Time{}).Return(nil)

	n, err := r.svc.RunOnce(context.Background())

	require.ErrorIs(t, err, boom, "the job shows the failed write")
	assert.Equal(t, 1, n)
	assert.Equal(t, "INTERNAL_ERROR", got.ErrorCode, "a failed write is not Company Records being unavailable")
}

func TestResyncFailedPostponeDoesNotStopTheOtherTenants(t *testing.T) {
	r := newResyncRig(t)
	failing, next := uuid.New(), uuid.New()
	boom := errors.New("connection refused")
	r.store.EXPECT().ClaimResyncs(gomock.Any(), ResyncBatch, ResyncLease).Return(
		[]portcomm.ResyncClaim{{TenantID: failing, TargetEpoch: 2}, {TenantID: next, TargetEpoch: 5}}, nil)
	r.records.EXPECT().RecordsPage(gomock.Any(), failing, "").Return(portcomm.RecordsPage{}, errors.New("503"))
	r.store.EXPECT().DeferResync(gomock.Any(), failing).Return(0, boom)
	r.records.EXPECT().RecordsPage(gomock.Any(), next, "").Return(portcomm.RecordsPage{}, nil)
	r.store.EXPECT().ExtendResyncLease(gomock.Any(), next, ResyncLease).Return(nil)
	r.store.EXPECT().LockState(gomock.Any(), next).Return(commercial.CopyState{WantedEpoch: 5}, nil)
	r.store.EXPECT().RetireBefore(gomock.Any(), next, 5).Return(nil)
	r.store.EXPECT().CompleteResync(gomock.Any(), next, 5, time.Time{}).Return(nil)

	n, err := r.svc.RunOnce(context.Background())

	require.ErrorIs(t, err, boom)
	assert.Equal(t, 1, n)
}

func TestResyncClaimErrorStopsTheRun(t *testing.T) {
	r := newResyncRig(t)
	boom := errors.New("connection refused")
	r.store.EXPECT().ClaimResyncs(gomock.Any(), ResyncBatch, ResyncLease).Return(nil, boom)

	_, err := r.svc.RunOnce(context.Background())

	assert.ErrorIs(t, err, boom)
}
