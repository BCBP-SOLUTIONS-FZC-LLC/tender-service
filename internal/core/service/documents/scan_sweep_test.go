package documents

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	docmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
)

// §7.2.22 step 16.
func TestByteSweep(t *testing.T) {
	version := documents.Version{ID: uuid.New(), TenantID: uuid.New(), ObjectKey: "k", ScanState: documents.ScanClean}
	blocked := version
	blocked.ScanState = documents.ScanInfected
	staging := documents.StagingKey(version.TenantID, version.ID)
	for name, c := range map[string]struct {
		kind    string
		version documents.Version
		content documents.ScanState
		readErr error
		delErr  error
		deleted []string
		result  string
	}{
		"a clean file loses its staged copy":        {version: version, deleted: []string{staging}},
		"a blocked file loses every copy":           {version: blocked, deleted: []string{staging, "k"}},
		"a blocked Deliverable file loses its copy": {kind: documents.TargetContentVersion, content: documents.ScanInfected, deleted: []string{"c"}},
		"a clean Deliverable file keeps its copy":   {kind: documents.TargetContentVersion, content: documents.ScanClean},
		"a file that is gone":                       {readErr: documents.ErrNotFound},
		"a failed read is retry":                    {readErr: assert.AnError, result: port.ItemRetry},
		"a failed delete is retry":                  {version: version, delErr: assert.AnError, deleted: []string{staging}, result: port.ItemRetry},
	} {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			store, objects, log := docmocks.NewMockSweepStore(ctrl), mocks.NewMockObjectStore(ctrl), mocks.NewMockLogger(ctrl)
			log.EXPECT().Error(gomock.Any(), gomock.Any()).AnyTimes()
			kind := c.kind
			if kind == "" {
				kind = documents.TargetDocumentVersion
			}
			ref := portdoc.SweptRef{TenantID: version.TenantID, Kind: kind, VersionID: version.ID}
			store.EXPECT().ClaimSwept(gomock.Any(), 7).Return([]portdoc.SweptRef{ref}, nil)
			if kind == documents.TargetContentVersion {
				store.EXPECT().SweptContent(gomock.Any(), ref.TenantID, ref.VersionID).Return("c", c.content, c.readErr)
			} else {
				store.EXPECT().Get(gomock.Any(), ref.TenantID, ref.VersionID).Return(c.version, c.readErr)
			}
			for _, k := range c.deleted {
				objects.EXPECT().DeleteStaged(gomock.Any(), k).Return(c.delErr)
			}
			if len(c.deleted) > 0 && c.delErr == nil {
				store.EXPECT().MarkBytesRemoved(gomock.Any(), ref.TenantID, kind, ref.VersionID, gomock.Any()).Return(nil)
			}
			ctx, items := port.WithItemResults(context.Background())

			n, err := NewByteSweep(7, passThrough(ctrl), store, objects, log).RunOnce(ctx)

			require.NoError(t, err)
			assert.Equal(t, 1, n)
			assert.Equal(t, itemResult(c.result), items.Counts())
		})
	}
	t.Run("a failed claim ends the run", func(t *testing.T) {
		store := docmocks.NewMockSweepStore(gomock.NewController(t))
		store.EXPECT().ClaimSwept(gomock.Any(), 7).Return(nil, assert.AnError)
		_, err := NewByteSweep(7, nil, store, nil, nil).RunOnce(context.Background())
		assert.ErrorIs(t, err, assert.AnError)
	})
}
