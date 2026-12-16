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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	docmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

func TestArchivesReportTheirItemResults(t *testing.T) {
	tender, wrapped, objectVersion := uuid.New(), "vault:v1:k", "v1"
	pending, expanded := "pending", "done"
	archive := func(state *string) documents.Version {
		return documents.Version{ID: uuid.New(), TenantID: uuid.New(), TenderID: &tender, ArchiveExpansion: state,
			WrappedDataKey: &wrapped, ObjectVersionID: &objectVersion}
	}
	type rig struct {
		store    *docmocks.MockArchiveStore
		keys     *mocks.MockKeyService
		failures *lifecyclemocks.MockFailureRecorder
	}
	unwrap := func(r rig, err error) {
		r.keys.EXPECT().UnwrapDataKey(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, err)
	}
	tests := []struct {
		name   string
		v      documents.Version
		getErr error
		setup  func(r rig)
		done   int
		result string
	}{
		{"an archive already expanded is skipped", archive(&expanded), nil, func(rig) {}, 0, port.ItemSkipped},
		{"a failed read is retry", documents.Version{}, assert.AnError, func(rig) {}, 0, port.ItemRetry},
		{"a failure under its bound is retry", archive(&pending), nil, func(r rig) {
			unwrap(r, assert.AnError)
			r.store.EXPECT().FailArchive(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(1, nil)
		}, 0, port.ItemRetry},
		{"a failure that cannot be counted is retry", archive(&pending), nil, func(r rig) {
			unwrap(r, assert.AnError)
			r.store.EXPECT().FailArchive(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(3, nil)
			r.failures.EXPECT().Record(gomock.Any(), gomock.Any()).Return(assert.AnError)
		}, 0, port.ItemRetry},
		{"a failure at its bound is terminal", archive(&pending), nil, func(r rig) {
			unwrap(r, assert.AnError)
			r.store.EXPECT().FailArchive(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(3, nil)
			r.failures.EXPECT().Record(gomock.Any(), gomock.Any()).Return(nil)
			r.store.EXPECT().QuarantineArchive(gomock.Any(), gomock.Any(), gomock.Any(), documents.ArchiveFailed).Return(nil)
		}, 0, port.ItemTerminal},
		{"a refused archive is done", archive(&pending), nil, func(r rig) {
			unwrap(r, envelope.ErrTampered)
			r.store.EXPECT().QuarantineArchive(gomock.Any(), gomock.Any(), gomock.Any(), documents.ArchiveUnreadable).Return(nil)
		}, 1, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			r := rig{docmocks.NewMockArchiveStore(ctrl), mocks.NewMockKeyService(ctrl), lifecyclemocks.NewMockFailureRecorder(ctrl)}
			tx, log := mocks.NewMockTransactor(ctrl), mocks.NewMockLogger(ctrl)
			tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
				func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
			log.EXPECT().Error("archive expansion failed", gomock.Any()).AnyTimes()
			ref := portdoc.VersionRef{TenantID: uuid.New(), VersionID: uuid.New()}
			r.store.EXPECT().ClaimArchives(gomock.Any(), 1, time.Minute).Return([]portdoc.VersionRef{ref}, nil)
			r.store.EXPECT().Get(gomock.Any(), ref.TenantID, ref.VersionID).Return(tt.v, tt.getErr)
			tt.setup(r)
			cfg := ArchiveConfig{Lease: time.Minute, Policy: lifecycle.RetryPolicy{Base: time.Second, Cap: time.Minute, MaxTries: 3}}
			job := NewArchives(cfg, tx, r.store, &Documents{keys: r.keys}, r.failures, log)
			ctx, items := port.WithItemResults(context.Background())

			n, err := job.RunOnce(ctx)

			require.NoError(t, err)
			assert.Equal(t, tt.done, n, "only a finished archive counts as done")
			want := map[string]int{port.ItemSkipped: 0, port.ItemRetry: 0, port.ItemTerminal: 0}
			if tt.result != "" {
				want[tt.result] = 1
			}
			assert.Equal(t, want, items.Counts())
		})
	}
}
