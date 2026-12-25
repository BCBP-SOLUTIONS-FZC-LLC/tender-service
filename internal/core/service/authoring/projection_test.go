package authoring

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
)

// A re-created file version is clean only when its final object is the file's encrypted object (LLD §7.3.26 item 2, §20.6).
func TestProjectionPassRecreatesTheScanStateOfAFileVersion(t *testing.T) {
	recorded := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	bound := uuid.New()
	encrypted := map[string]string{"wrapped-data-key": "vault:v3:k", "data-key-version": "3", "bound-version-id": bound.String(), "content-sha256": "h"}
	other := map[string]string{"wrapped-data-key": "vault:v3:k", "data-key-version": "3", "bound-version-id": bound.String(), "content-sha256": "other"}
	for _, c := range []struct {
		name    string
		head    port.ObjectInfo
		failed  error
		clean   bool
		missing int
		refused int
	}{
		{name: "the encrypted object is there", head: port.ObjectInfo{VersionID: "o1", Metadata: encrypted}, clean: true},
		{name: "the object holds other bytes", head: port.ObjectInfo{VersionID: "o1", Metadata: other}},
		{name: "the object is not encrypted", head: port.ObjectInfo{VersionID: "o1"}},
		{name: "the object is missing", failed: port.ErrObjectMissing, missing: 1},
		{name: "the store does not answer", failed: errors.New("down"), refused: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			tx, store, objects := mocks.NewMockTransactor(ctrl), authoringmocks.NewMockStore(ctrl), mocks.NewMockObjectStore(ctrl)
			ref := portauth.Ref{TenantID: uuid.New(), ID: uuid.New()}
			name, size, version := "bond.pdf", 4, uuid.New()
			payload, err := json.Marshal(map[string]any{"id": version, "tenant_id": ref.TenantID, "section_id": uuid.New(), "version_no": 1,
				"object_key": "tenants/t/v", "content_hash": "h", "file_name": name, "size_bytes": size, "created_at": recorded})
			require.NoError(t, err)
			inTx := false
			tx.EXPECT().RunInTenantTx(gomock.Any(), ref.TenantID, gomock.Any()).DoAndReturn(
				func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error {
					inTx = true
					defer func() { inTx = false }()
					return fn(ctx)
				}).AnyTimes()
			store.EXPECT().ClaimProjectionChains(gomock.Any(), gomock.Any(), gomock.Any(), 10).Return([]portauth.Ref{ref}, nil)
			store.EXPECT().ProjectionEntries(gomock.Any(), ref.TenantID, ref.ID, int64(0), projectionPage).
				Return([]authoring.LogEntry{{Seq: 1, Type: authoring.EntryContentSubmitted, Payload: payload}}, nil)
			store.EXPECT().ContentVersionRow(gomock.Any(), ref.TenantID, version).Return(authoring.ContentVersion{}, authoring.ErrNotFound)
			objects.EXPECT().Head(gomock.Any(), "tenants/t/v").DoAndReturn(func(context.Context, string) (port.ObjectInfo, error) {
				assert.False(t, inTx, "no storage call inside a transaction")
				return c.head, c.failed
			})
			var inserted []authoring.ContentVersion
			store.EXPECT().InsertContentVersion(gomock.Any(), gomock.Any()).DoAndReturn(
				func(_ context.Context, v authoring.ContentVersion) (authoring.ContentVersion, error) {
					inserted = append(inserted, v)
					return v, nil
				}).Times(1 - c.refused)

			report, err := New(Deps{Tx: tx, Store: store, Objects: objects}).ProjectionPass(context.Background(), nil, 10, true)

			require.NoError(t, err)
			assert.Equal(t, c.missing, report.MissingObjects)
			assert.Equal(t, c.refused, report.Failed)
			assert.Equal(t, 1-c.refused, report.Inserted)
			if c.refused == 1 {
				return
			}
			require.Len(t, inserted, 1)
			got := inserted[0]
			if !c.clean {
				assert.Empty(t, got.ScanState)
				assert.Nil(t, got.WrappedDataKey)
				return
			}
			assert.Equal(t, authoring.ScanClean, got.ScanState)
			assert.Equal(t, "vault:v3:k", *got.WrappedDataKey)
			assert.Equal(t, 3, *got.DataKeyVersion)
			assert.Equal(t, bound, *got.BoundVersionID)
			assert.Equal(t, "o1", *got.ObjectVersionID)
			assert.Equal(t, recorded, *got.EncryptedAt)
			assert.Equal(t, recorded, *got.ScanCompletedAt)
			assert.Equal(t, recorded, *got.ScanClearedAt)
		})
	}
}
