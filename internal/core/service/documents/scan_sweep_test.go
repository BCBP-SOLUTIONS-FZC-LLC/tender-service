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
	upload := "up-1"
	uploading := blocked
	uploading.UploadID = &upload
	// A file's object key ends in its upload, which also names the staged copy.
	uploadRow := uuid.New()
	file := "tenants/t/content/" + uploadRow.String()
	staged := documents.StagingKey(version.TenantID, uploadRow)
	missing := documents.ReasonObjectMissing
	unproved := blocked
	unproved.ScanState, unproved.QuarantineReason = documents.ScanFailed, &missing
	unprovedUploading := unproved
	unprovedUploading.UploadID = &upload
	for name, c := range map[string]struct {
		kind    string
		version documents.Version
		content documents.ScanState
		reason  *string
		readErr error
		delErr  error
		deleted []string
		result  string
		// uploadID is aborted at key before anything is deleted; abortErr fails that.
		uploadID, key string
		abortErr      error
	}{
		"an upload a block left is aborted before the deletes": {version: uploading, deleted: []string{staging, "k"}, uploadID: upload, key: "k"},
		"a failed abort deletes nothing":                       {version: uploading, uploadID: upload, key: "k", abortErr: assert.AnError, result: port.ItemRetry},
		"a blocked Deliverable file's upload is aborted": {kind: documents.TargetContentVersion, content: documents.ScanInfected,
			deleted: []string{staged, file}, uploadID: upload, key: file},
		// No verdict was given on the bytes of an object_missing file, so the object at its key may be its only copy.
		"an unproven file keeps its stored object":   {version: unproved, deleted: []string{staging}},
		"an unproven file's upload is still aborted": {version: unprovedUploading, deleted: []string{staging}, uploadID: upload, key: "k"},
		"an unproven Deliverable file keeps its stored object": {kind: documents.TargetContentVersion, content: documents.ScanFailed,
			reason: &missing, deleted: []string{staged}},
		"a clean file loses its staged copy":             {version: version, deleted: []string{staging}},
		"a blocked file loses every copy":                {version: blocked, deleted: []string{staging, "k"}},
		"a blocked Deliverable file loses every copy":    {kind: documents.TargetContentVersion, content: documents.ScanInfected, deleted: []string{staged, file}},
		"a clean Deliverable file loses its staged copy": {kind: documents.TargetContentVersion, content: documents.ScanClean, deleted: []string{staged}},
		"a file that is gone":                            {readErr: documents.ErrNotFound},
		"a failed read is retry":                         {readErr: assert.AnError, result: port.ItemRetry},
		"a failed delete is retry":                       {version: version, delErr: assert.AnError, deleted: []string{staging}, result: port.ItemRetry},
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
				f := portdoc.SweptFile{ObjectKey: file, State: c.content, Reason: c.reason}
				if c.uploadID != "" {
					f.UploadID = &c.uploadID
				}
				store.EXPECT().SweptContent(gomock.Any(), ref.TenantID, ref.VersionID).Return(f, c.readErr)
			} else {
				store.EXPECT().Get(gomock.Any(), ref.TenantID, ref.VersionID).Return(c.version, c.readErr)
			}
			var before []any
			if c.uploadID != "" {
				before = append(before, objects.EXPECT().AbortUpload(gomock.Any(), c.key, c.uploadID).Return(c.abortErr))
			}
			for _, k := range c.deleted {
				d := objects.EXPECT().DeleteStaged(gomock.Any(), k).Return(c.delErr)
				if len(before) > 0 {
					d.After(before[0].(*gomock.Call))
				}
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
