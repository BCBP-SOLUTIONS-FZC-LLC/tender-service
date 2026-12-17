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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
)

func TestCopyToTargetOfAVersionWhoseStagedObjectIsGone(t *testing.T) {
	tenant, tender, target, document := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	newID, newDocument := uuid.New(), uuid.New()
	staged := documents.Version{ID: uuid.New(), TenantID: tenant, TenderID: &tender, DocumentID: document, ContentHash: "hash", ObjectKey: "final/source"}
	wrapped, objectVersion, keyVersion, at := "wrapped-key", "obj-v1", 3, time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	encrypted := staged
	encrypted.WrappedDataKey, encrypted.ObjectVersionID, encrypted.DataKeyVersion, encrypted.EncryptedAt = &wrapped, &objectVersion, &keyVersion, &at

	run := func(t *testing.T, second documents.Version, expect func(*mocks.MockObjectStore, *mocks.MockKeyService)) (documents.Version, bool, error) {
		ctrl := gomock.NewController(t)
		store, objects, keys := documentsmocks.NewMockStore(ctrl), mocks.NewMockObjectStore(ctrl), mocks.NewMockKeyService(ctrl)
		gomock.InOrder(
			store.EXPECT().Get(gomock.Any(), tenant, staged.ID).Return(staged, nil),
			store.EXPECT().LiveOriginal(gomock.Any(), tenant, target, "hash").Return(documents.Version{}, documents.ErrNotFound),
			objects.EXPECT().Copy(gomock.Any(), documents.StagingKey(tenant, staged.ID), "", documents.StagingKey(tenant, newID)).
				Return(port.ObjectInfo{}, port.ErrObjectMissing),
			store.EXPECT().Get(gomock.Any(), tenant, staged.ID).Return(second, nil),
		)
		expect(objects, keys)
		s := &Versions{store: store, objects: objects, keys: keys}
		return s.copyToTarget(context.Background(), tenant, tender, document, staged.ID, target, newID, newDocument)
	}

	t.Run("encrypted meanwhile, its final object is copied", func(t *testing.T) {
		got, copied, err := run(t, encrypted, func(objects *mocks.MockObjectStore, keys *mocks.MockKeyService) {
			keys.EXPECT().UnwrapDataKey(gomock.Any(), tenant, versionTable, staged.ID, wrapped).Return([]byte("key"), nil)
			keys.EXPECT().WrapDataKey(gomock.Any(), tenant, versionTable, newID, gomock.Any()).Return("wrapped-for-copy", 4, nil)
			objects.EXPECT().Copy(gomock.Any(), "final/source", objectVersion, documents.ObjectKey(tenant, target, newID)).
				Return(port.ObjectInfo{VersionID: "copy-v1"}, nil)
		})
		require.NoError(t, err)
		assert.True(t, copied)
		assert.Equal(t, "copy-v1", *got.ObjectVersionID)
		assert.Equal(t, "wrapped-for-copy", *got.WrappedDataKey)
		assert.Equal(t, at, *got.EncryptedAt)
	})
	t.Run("not encrypted, the version is not found", func(t *testing.T) {
		_, copied, err := run(t, staged, func(*mocks.MockObjectStore, *mocks.MockKeyService) {})
		e, ok := errcode.As(err)
		require.True(t, ok)
		assert.Equal(t, errcode.DocumentVersionNotFound, e.Code)
		assert.False(t, copied)
	})
}
