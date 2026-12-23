package documents

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	docmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
)

type ersDocRig struct {
	svc     *Erasure
	store   *docmocks.MockErasureStore
	objects *mocks.MockObjectStore
	tenant  uuid.UUID
	entries []evidence.Draft
	events  []port.Event
	deleted []string
	// order is the calls of one erasure in sequence: the transaction edges, the store writes and the object removal.
	order []string
}

func newErsDocRig(t *testing.T) *ersDocRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	r := &ersDocRig{store: docmocks.NewMockErasureStore(ctrl), objects: mocks.NewMockObjectStore(ctrl), tenant: uuid.New()}
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error {
			r.order = append(r.order, "tx begin")
			defer func() { r.order = append(r.order, "tx end") }()
			return fn(ctx)
		}).AnyTimes()
	log := mocks.NewMockEvidenceLog(ctrl)
	log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		r.entries = append(r.entries, d)
		return evidence.Entry{Draft: d}, nil
	}).AnyTimes()
	out := mocks.NewMockOutbox(ctrl)
	out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, ev ...port.Event) error {
		r.events = append(r.events, ev...)
		return nil
	}).AnyTimes()
	r.objects.EXPECT().Delete(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, key, _ string) error {
		r.deleted = append(r.deleted, key)
		r.order = append(r.order, "remove object")
		return nil
	}).AnyTimes()
	r.objects.EXPECT().DeleteStaged(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, key string) error {
		r.deleted = append(r.deleted, key)
		r.order = append(r.order, "remove object")
		return nil
	}).AnyTimes()
	r.svc = NewErasure(tx, r.store, r.objects, log, out)
	return r
}

func TestEraseVersionPurgesAndRecordsIt(t *testing.T) {
	tender := uuid.New()
	deletedAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name        string
		deletedAt   *time.Time
		wantDeleted bool
	}{
		{name: "a live version is deleted with the reason erasure, then purged", wantDeleted: true},
		{name: "a version a person deleted keeps that deletion and its entry", deletedAt: &deletedAt},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newErsDocRig(t)
			v := documents.Version{ID: uuid.New(), TenantID: r.tenant, TenderID: &tender, DocumentID: uuid.New(), VersionNo: 1, DeletedAt: c.deletedAt}
			r.store.EXPECT().Get(gomock.Any(), r.tenant, v.ID).Return(v, nil)
			r.store.EXPECT().ObjectSharers(gomock.Any(), r.tenant, v.ID, gomock.Any()).Return(0, nil)
			now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
			erased := v
			reason := documents.ReasonErasure
			erased.DeletedAt, erased.DeletedReason, erased.PurgeDueAt = &now, &reason, &now
			r.store.EXPECT().EraseNow(gomock.Any(), r.tenant, v.ID).Return(erased, nil)
			r.store.EXPECT().Purge(gomock.Any(), r.tenant, v.ID).Return(erased, nil)

			purged, err := r.svc.EraseVersion(context.Background(), r.tenant, v.ID)

			require.NoError(t, err)
			assert.True(t, purged)
			assert.Len(t, r.deleted, 1, "the object is removed outside the transaction")
			var types []string
			for _, e := range r.entries {
				types = append(types, e.EntryType)
				assert.Equal(t, tender, e.ChainKey, "the entries are in the Tender's chain")
				assert.Equal(t, evidence.JobActor("erasure"), e.Actor)
			}
			if c.wantDeleted {
				assert.Equal(t, []string{documents.EntryDeleted, documents.EntryPurged}, types)
			} else {
				assert.Equal(t, []string{documents.EntryPurged}, types)
			}
			require.Len(t, r.events, 1)
			assert.Equal(t, documents.EventDocumentPurged, r.events[0].Type)
		})
	}
}

func TestEraseVersionAnnouncesATenantLevelPurgeOnlyForAVersionHandedToIngestion(t *testing.T) {
	library, prequal := documents.PurposeLibraryItem, documents.PurposeVendorPrequalification
	announced := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name      string
		purpose   *string
		announced *time.Time
		wantEvent bool
	}{
		{name: "a library item handed to ingestion announces its purge", purpose: &library, announced: &announced, wantEvent: true},
		{name: "a library item not yet handed to ingestion announces nothing", purpose: &library},
		{name: "a vendor prequalification version announces nothing", purpose: &prequal},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newErsDocRig(t)
			v := documents.Version{
				ID: uuid.New(), TenantID: r.tenant, TenantLevel: true, TenantPurpose: c.purpose, AnnouncedAt: c.announced,
				DocumentID: uuid.New(), VersionNo: 1,
			}
			now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
			erased := v
			reason := documents.ReasonErasure
			erased.DeletedAt, erased.DeletedReason, erased.PurgeDueAt = &now, &reason, &now
			r.store.EXPECT().Get(gomock.Any(), r.tenant, v.ID).Return(v, nil)
			r.store.EXPECT().ObjectSharers(gomock.Any(), r.tenant, v.ID, gomock.Any()).Return(0, nil)
			r.store.EXPECT().EraseNow(gomock.Any(), r.tenant, v.ID).Return(erased, nil)
			r.store.EXPECT().Purge(gomock.Any(), r.tenant, v.ID).Return(erased, nil)

			purged, err := r.svc.EraseVersion(context.Background(), r.tenant, v.ID)

			require.NoError(t, err)
			assert.True(t, purged)
			var types []string
			for _, e := range r.entries {
				types = append(types, e.EntryType)
				assert.Equal(t, r.tenant, e.ChainKey, "a tenant-level version's entries are in the tenant's chain")
			}
			assert.Equal(t, []string{documents.EntryDeleted, documents.EntryPurged}, types)
			if c.wantEvent {
				require.Len(t, r.events, 1)
				assert.Equal(t, documents.EventDocumentPurged, r.events[0].Type)
				assert.Equal(t, r.tenant, r.events[0].OrderingKey)
			} else {
				assert.Empty(t, r.events)
			}
		})
	}
}

func TestEraseVersionDeletesBeforeItRemovesTheObjectAndPurgesAfter(t *testing.T) {
	r := newErsDocRig(t)
	tender := uuid.New()
	v := documents.Version{ID: uuid.New(), TenantID: r.tenant, TenderID: &tender, DocumentID: uuid.New(), VersionNo: 1}
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	erased := v
	reason := documents.ReasonErasure
	erased.DeletedAt, erased.DeletedReason, erased.PurgeDueAt = &now, &reason, &now
	r.store.EXPECT().Get(gomock.Any(), r.tenant, v.ID).Return(v, nil)
	r.store.EXPECT().ObjectSharers(gomock.Any(), r.tenant, v.ID, gomock.Any()).Return(0, nil)
	r.store.EXPECT().EraseNow(gomock.Any(), r.tenant, v.ID).DoAndReturn(func(context.Context, uuid.UUID, uuid.UUID) (documents.Version, error) {
		r.order = append(r.order, "delete row")
		return erased, nil
	})
	r.store.EXPECT().Purge(gomock.Any(), r.tenant, v.ID).DoAndReturn(func(context.Context, uuid.UUID, uuid.UUID) (documents.Version, error) {
		r.order = append(r.order, "purge row")
		return erased, nil
	})

	purged, err := r.svc.EraseVersion(context.Background(), r.tenant, v.ID)

	require.NoError(t, err)
	assert.True(t, purged)
	assert.Equal(t, []string{"tx begin", "delete row", "tx end", "remove object", "tx begin", "purge row", "tx end"}, r.order,
		"the cited check and the deletion commit before the bytes go, and the purge follows the removal (§19.4 step 6)")
}

func TestEraseVersionLeavesADeletedVersionWhenTheObjectCannotBeRemovedAndTheNextRunPurgesIt(t *testing.T) {
	r := newErsDocRig(t)
	tender := uuid.New()
	v := documents.Version{ID: uuid.New(), TenantID: r.tenant, TenderID: &tender, DocumentID: uuid.New(), VersionNo: 1}
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	erased := v
	reason := documents.ReasonErasure
	erased.DeletedAt, erased.DeletedReason, erased.PurgeDueAt = &now, &reason, &now
	gomock.InOrder(
		r.store.EXPECT().Get(gomock.Any(), r.tenant, v.ID).Return(v, nil),
		r.store.EXPECT().Get(gomock.Any(), r.tenant, v.ID).Return(erased, nil),
	)
	r.store.EXPECT().ObjectSharers(gomock.Any(), r.tenant, v.ID, gomock.Any()).Return(0, nil).Times(2)
	r.store.EXPECT().EraseNow(gomock.Any(), r.tenant, v.ID).Return(erased, nil).Times(2)
	r.store.EXPECT().Purge(gomock.Any(), r.tenant, v.ID).Return(erased, nil).Times(1)
	objects := mocks.NewMockObjectStore(gomock.NewController(t))
	gomock.InOrder(
		objects.EXPECT().DeleteStaged(gomock.Any(), gomock.Any()).Return(errors.New("bucket down")),
		objects.EXPECT().DeleteStaged(gomock.Any(), gomock.Any()).Return(nil),
	)
	r.svc.objects = objects

	purged, err := r.svc.EraseVersion(context.Background(), r.tenant, v.ID)
	require.ErrorContains(t, err, "bucket down")
	assert.False(t, purged)
	require.Len(t, r.entries, 1)
	assert.Equal(t, documents.EntryDeleted, r.entries[0].EntryType, "the deletion is recorded and the version is not purged")
	assert.Empty(t, r.events)

	purged, err = r.svc.EraseVersion(context.Background(), r.tenant, v.ID)
	require.NoError(t, err, "a version the erasure deleted itself is not refused")
	assert.True(t, purged)
	require.Len(t, r.entries, 2)
	assert.Equal(t, documents.EntryPurged, r.entries[1].EntryType, "the deleted entry is not appended twice")
	require.Len(t, r.events, 1)
}

func TestEraseVersionPurgeThatMatchesNoRow(t *testing.T) {
	tender := uuid.New()
	purgedAt := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name      string
		reread    documents.Version
		rereadErr error
		wantErr   errcode.Code
		wantPlain string
	}{
		{name: "a version a record cited after the deletion", reread: documents.Version{TenderID: &tender, Cited: true}, wantErr: errcode.ErasureRefusedCited},
		{name: "a version another run purged", reread: documents.Version{TenderID: &tender, PurgedAt: &purgedAt}},
		{name: "a version that is gone", rereadErr: documents.ErrNotFound},
		{name: "a re-read that fails", rereadErr: errors.New("read failed"), wantPlain: "read failed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newErsDocRig(t)
			v := documents.Version{ID: uuid.New(), TenantID: r.tenant, TenderID: &tender, DocumentID: uuid.New(), VersionNo: 1}
			now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
			erased := v
			reason := documents.ReasonErasure
			erased.DeletedAt, erased.DeletedReason, erased.PurgeDueAt = &now, &reason, &now
			gomock.InOrder(
				r.store.EXPECT().Get(gomock.Any(), r.tenant, v.ID).Return(v, nil),
				r.store.EXPECT().Get(gomock.Any(), r.tenant, v.ID).Return(c.reread, c.rereadErr),
			)
			r.store.EXPECT().ObjectSharers(gomock.Any(), r.tenant, v.ID, gomock.Any()).Return(0, nil)
			r.store.EXPECT().EraseNow(gomock.Any(), r.tenant, v.ID).Return(erased, nil)
			r.store.EXPECT().Purge(gomock.Any(), r.tenant, v.ID).Return(documents.Version{}, documents.ErrNotFound)

			purged, err := r.svc.EraseVersion(context.Background(), r.tenant, v.ID)

			assert.False(t, purged)
			switch {
			case c.wantErr != (errcode.Code{}):
				e, ok := errcode.As(err)
				require.True(t, ok, "%v", err)
				assert.Equal(t, c.wantErr, e.Code)
			case c.wantPlain != "":
				require.ErrorContains(t, err, c.wantPlain)
			default:
				require.NoError(t, err)
			}
			assert.Empty(t, r.events)
		})
	}
}

func TestEraseVersionEncryptedDuringItsRemovalRemovesTheEncryptedObjectToo(t *testing.T) {
	r := newErsDocRig(t)
	tender := uuid.New()
	staged := documents.Version{ID: uuid.New(), TenantID: r.tenant, TenderID: &tender, DocumentID: uuid.New(), VersionNo: 1, ObjectKey: "tenants/t/documents/o"}
	version, wrapped, at := "v1", "w", time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	encrypted := staged
	reason := documents.ReasonErasure
	encrypted.ObjectVersionID, encrypted.WrappedDataKey, encrypted.EncryptedAt = &version, &wrapped, &at
	encrypted.DeletedAt, encrypted.DeletedReason, encrypted.PurgeDueAt = &at, &reason, &at
	gomock.InOrder(
		r.store.EXPECT().Get(gomock.Any(), r.tenant, staged.ID).Return(staged, nil),
		r.store.EXPECT().Get(gomock.Any(), r.tenant, staged.ID).Return(encrypted, nil),
	)
	r.store.EXPECT().ObjectSharers(gomock.Any(), r.tenant, staged.ID, gomock.Any()).Return(0, nil).Times(2)
	r.store.EXPECT().EraseNow(gomock.Any(), r.tenant, staged.ID).Return(encrypted, nil).Times(2)
	r.store.EXPECT().Purge(gomock.Any(), r.tenant, staged.ID).Return(encrypted, nil).Times(2)

	purged, err := r.svc.EraseVersion(context.Background(), r.tenant, staged.ID)

	require.NoError(t, err)
	assert.True(t, purged)
	assert.Equal(t, []string{documents.StagingKey(r.tenant, staged.ID), staged.ObjectKey}, r.deleted,
		"the object the encryption recorded is removed too (§7.2.19 step 7)")
	types := make([]string, len(r.entries))
	for i, d := range r.entries {
		types[i] = d.EntryType
	}
	assert.Equal(t, []string{documents.EntryDeleted, documents.EntryPurged}, types)
}

func TestEraseVersionRefusals(t *testing.T) {
	tender := uuid.New()
	purgedAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name      string
		v         documents.Version
		getErr    error
		eraseErr  error
		wantErr   errcode.Code
		wantPlain string
		purged    bool
	}{
		{name: "a version the tenant does not hold", getErr: documents.ErrNotFound},
		{name: "a version already purged", v: documents.Version{TenderID: &tender, PurgedAt: &purgedAt}},
		{name: "a cited version", v: documents.Version{TenderID: &tender, Cited: true}, wantErr: errcode.ErasureRefusedCited},
		{name: "a version a record cites between the read and the write", v: documents.Version{TenderID: &tender}, eraseErr: documents.ErrNotFound,
			wantErr: errcode.ErasureRefusedCited},
		{name: "a store that fails", v: documents.Version{TenderID: &tender}, eraseErr: errors.New("database down"), wantPlain: "database down"},
		{name: "a read that fails", getErr: errors.New("read failed"), wantPlain: "read failed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newErsDocRig(t)
			c.v.ID, c.v.TenantID = uuid.New(), r.tenant
			r.store.EXPECT().Get(gomock.Any(), r.tenant, gomock.Any()).Return(c.v, c.getErr)
			r.store.EXPECT().ObjectSharers(gomock.Any(), r.tenant, gomock.Any(), gomock.Any()).Return(0, nil).AnyTimes()
			r.store.EXPECT().EraseNow(gomock.Any(), r.tenant, gomock.Any()).Return(c.v, c.eraseErr).AnyTimes()

			purged, err := r.svc.EraseVersion(context.Background(), r.tenant, c.v.ID)

			assert.False(t, purged)
			switch {
			case c.wantErr != (errcode.Code{}):
				e, ok := errcode.As(err)
				require.True(t, ok, "%v", err)
				assert.Equal(t, c.wantErr, e.Code)
			case c.wantPlain != "":
				require.ErrorContains(t, err, c.wantPlain)
			default:
				require.NoError(t, err)
			}
			assert.Empty(t, r.entries)
			assert.Empty(t, r.events)
		})
	}
}

func TestEraseVersionKeepsTheRowWhenTheObjectCannotBeRemoved(t *testing.T) {
	r := newErsDocRig(t)
	tender := uuid.New()
	v := documents.Version{ID: uuid.New(), TenantID: r.tenant, TenderID: &tender}
	r.store.EXPECT().Get(gomock.Any(), r.tenant, v.ID).Return(v, nil)
	r.store.EXPECT().ObjectSharers(gomock.Any(), r.tenant, v.ID, gomock.Any()).Return(0, errors.New("sharers failed"))
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	erased := v
	reason := documents.ReasonErasure
	erased.DeletedAt, erased.DeletedReason, erased.PurgeDueAt = &now, &reason, &now
	r.store.EXPECT().EraseNow(gomock.Any(), r.tenant, v.ID).Return(erased, nil)

	purged, err := r.svc.EraseVersion(context.Background(), r.tenant, v.ID)

	require.ErrorContains(t, err, "sharers failed")
	assert.False(t, purged)
	assert.Empty(t, r.events, "the version is deleted and not purged")
}
