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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	docmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
)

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
