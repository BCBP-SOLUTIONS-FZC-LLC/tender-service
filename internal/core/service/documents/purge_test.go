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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	docmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

func TestPurgeReportsItsItemResults(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, tx, log := docmocks.NewMockPurgeStore(ctrl), mocks.NewMockTransactor(ctrl), mocks.NewMockLogger(ctrl)
	evidenceLog := mocks.NewMockEvidenceLog(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	log.EXPECT().Error("document purge failed", gomock.Any())
	version := func() documents.Version {
		return documents.Version{ID: uuid.New(), TenantID: uuid.New(), TenantLevel: true}
	}
	failing, gone, due := version(), version(), version()
	store.EXPECT().DeleteUnnamed(gomock.Any(), 10).Return(nil, nil)
	store.EXPECT().DuePurges(gomock.Any(), 10).Return([]documents.Version{failing, gone, due}, nil)
	store.EXPECT().ObjectSharers(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(1, nil).Times(3)
	store.EXPECT().Purge(gomock.Any(), failing.TenantID, failing.ID).Return(documents.Version{}, assert.AnError)
	store.EXPECT().Purge(gomock.Any(), gone.TenantID, gone.ID).Return(documents.Version{}, documents.ErrNotFound)
	store.EXPECT().Purge(gomock.Any(), due.TenantID, due.ID).Return(due, nil)
	evidenceLog.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, nil)
	// §7.2.22 step 17: the run ends by removing the scan requests no file needs.
	store.EXPECT().DeleteOrphanScanRequests(gomock.Any(), 10).Return(0, nil)
	ctx, items := port.WithItemResults(context.Background())

	n, err := NewPurge(tx, store, mocks.NewMockObjectStore(ctrl), evidenceLog, mocks.NewMockOutbox(ctrl), log, 10).RunOnce(ctx)

	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, map[string]int{port.ItemSkipped: 1, port.ItemRetry: 1, port.ItemTerminal: 0}, items.Counts(),
		"a version already purged is skipped, and the failed one waits for the next run")
}

// §7.2.9 step 7: after the versions, the text of the handovers that are ready is cleared.
func TestPurgeClearsTheTextOfDecidedHandovers(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, tx, log := docmocks.NewMockPurgeStore(ctrl), mocks.NewMockTransactor(ctrl), mocks.NewMockLogger(ctrl)
	text := lifecyclemocks.NewMockHandoverTextPurger(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	store.EXPECT().DeleteUnnamed(gomock.Any(), 10).Return(nil, nil).AnyTimes()
	store.EXPECT().DuePurges(gomock.Any(), 10).Return(nil, nil).AnyTimes()
	store.EXPECT().DeleteOrphanScanRequests(gomock.Any(), 10).Return(0, nil).AnyTimes()
	job := NewPurge(tx, store, mocks.NewMockObjectStore(ctrl), mocks.NewMockEvidenceLog(ctrl), mocks.NewMockOutbox(ctrl), log, 10).
		WithHandoverText(text)
	first, second := lifecycle.Handover{ID: uuid.New()}, lifecycle.Handover{ID: uuid.New()}

	text.EXPECT().ReadyToClear(gomock.Any(), 10).Return([]lifecycle.Handover{first, second}, nil)
	text.EXPECT().ClearText(gomock.Any(), first.ID).Return(nil)
	text.EXPECT().ClearText(gomock.Any(), second.ID).Return(nil)
	_, err := job.RunOnce(context.Background())
	require.NoError(t, err)

	text.EXPECT().ReadyToClear(gomock.Any(), 10).Return(nil, assert.AnError)
	log.EXPECT().Error("document purge failed", gomock.Any())
	_, err = job.RunOnce(context.Background())
	require.NoError(t, err, "the next run clears them")
}

func TestPurgeAnnouncesWhatIngestionSaw(t *testing.T) {
	tenant, tender := uuid.New(), uuid.New()
	announced := time.Now()
	purpose := func(p string) *string { return &p }
	version := func(tenderID *uuid.UUID, p *string, at *time.Time) documents.Version {
		return documents.Version{ID: uuid.New(), TenantID: tenant, TenderID: tenderID, TenantLevel: tenderID == nil, TenantPurpose: p,
			AnnouncedAt: at, DocumentID: uuid.New(), VersionNo: 1}
	}
	tests := []struct {
		name      string
		v         documents.Version
		wantChain uuid.UUID
		wantEvent bool
	}{
		{"a version of a Tender", version(&tender, nil, &announced), tender, true},
		{"a library_item version handed to ingestion", version(nil, purpose(documents.PurposeLibraryItem), &announced), tenant, true},
		{"a library_item version never announced", version(nil, purpose(documents.PurposeLibraryItem), nil), tenant, false},
		{"a vendor_prequalification version", version(nil, purpose(documents.PurposeVendorPrequalification), nil), tenant, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			store, tx, objects := docmocks.NewMockPurgeStore(ctrl), mocks.NewMockTransactor(ctrl), mocks.NewMockObjectStore(ctrl)
			log, out := mocks.NewMockEvidenceLog(ctrl), mocks.NewMockOutbox(ctrl)
			store.EXPECT().ObjectSharers(gomock.Any(), tenant, tt.v.ID, gomock.Any()).Return(1, nil)
			tx.EXPECT().RunInTenantTx(gomock.Any(), tenant, gomock.Any()).DoAndReturn(
				func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) })
			store.EXPECT().Purge(gomock.Any(), tenant, tt.v.ID).Return(tt.v, nil)
			log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
				assert.Equal(t, tt.wantChain, d.ChainKey)
				assert.Equal(t, documents.EntryPurged, d.EntryType)
				return evidence.Entry{}, nil
			})
			if tt.wantEvent {
				out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, evs ...port.Event) error {
					require.Len(t, evs, 1)
					assert.Equal(t, documents.EventDocumentPurged, evs[0].Type)
					assert.Equal(t, tt.wantChain, evs[0].OrderingKey)
					payload, ok := evs[0].Payload.(map[string]any)
					require.True(t, ok)
					if tt.v.TenderID == nil {
						assert.NotContains(t, payload, "tender_id", "a tenant-level version has no Tender")
					} else {
						assert.Equal(t, tender, payload["tender_id"])
					}
					return nil
				})
			}
			p := NewPurge(tx, store, objects, log, out, nil, 10)

			done, err := p.purge(context.Background(), tt.v)

			require.NoError(t, err)
			assert.True(t, done)
		})
	}
}

func TestPurgeOfAVersionEncryptedAfterItWasClaimedWaitsForTheNextRun(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, tx, objects := docmocks.NewMockPurgeStore(ctrl), mocks.NewMockTransactor(ctrl), mocks.NewMockObjectStore(ctrl)
	v := documents.Version{ID: uuid.New(), TenantID: uuid.New(), TenantLevel: true}
	wrapped := "vault:v1:k"
	encrypted := v
	encrypted.WrappedDataKey = &wrapped
	store.EXPECT().ObjectSharers(gomock.Any(), v.TenantID, v.ID, gomock.Any()).Return(0, nil)
	objects.EXPECT().DeleteStaged(gomock.Any(), documents.StagingKey(v.TenantID, v.ID)).Return(nil)
	tx.EXPECT().RunInTenantTx(gomock.Any(), v.TenantID, gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) })
	store.EXPECT().Purge(gomock.Any(), v.TenantID, v.ID).Return(encrypted, nil)

	done, err := NewPurge(tx, store, objects, mocks.NewMockEvidenceLog(ctrl), mocks.NewMockOutbox(ctrl), nil, 10).purge(context.Background(), v)

	require.ErrorIs(t, err, errEncryptedMeanwhile, "the transaction rolls back, so the next run reads the final object's key")
	assert.False(t, done)
}
