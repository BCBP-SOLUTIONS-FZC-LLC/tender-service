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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
)

func TestDropCopyKeepsTheObjectWhenTheMoveCommittedDespiteItsError(t *testing.T) {
	ctrl := gomock.NewController(t)
	store := documentsmocks.NewMockStore(ctrl)
	tenant := uuid.New()
	draft := documents.Version{ID: uuid.New(), TenantID: tenant}
	store.EXPECT().Get(gomock.Any(), tenant, draft.ID).Return(draft, nil)
	// The object store expects no call, so any delete of the copy fails the test.
	s := &Versions{store: store, objects: mocks.NewMockObjectStore(ctrl)}

	s.dropCopy(context.Background(), tenant, draft)
}

func TestMarkPurgedOfAVersionHandedToIngestionAnnouncesThePurge(t *testing.T) {
	tenant, at := uuid.New(), time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	library := documents.PurposeLibraryItem
	cases := map[string]struct {
		announced *time.Time
		events    int
	}{
		"handed over":       {announced: &at, events: 1},
		"never handed over": {},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			writer := documentsmocks.NewMockVersionWriter(ctrl)
			log, outbox := mocks.NewMockEvidenceLog(ctrl), mocks.NewMockOutbox(ctrl)
			v := documents.Version{ID: uuid.New(), TenantID: tenant, TenantLevel: true, TenantPurpose: &library, AnnouncedAt: c.announced}
			writer.EXPECT().GetForUpdate(gomock.Any(), tenant, v.ID).Return(v, nil)
			writer.EXPECT().MarkPurged(gomock.Any(), tenant, v.ID).Return(v, nil)
			log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, nil)
			var sent []port.Event
			outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, e ...port.Event) error {
				sent = append(sent, e...)
				return nil
			}).Times(c.events)
			s := &Versions{writer: writer, evidence: log, outbox: outbox, now: func() time.Time { return at }}

			_, err := s.markPurged(context.Background(), identity.Identity{TenantID: tenant, UserID: uuid.New()}, v, uuid.New(), nil)

			require.NoError(t, err)
			require.Len(t, sent, c.events)
			if c.events == 1 {
				assert.Equal(t, documents.EventDocumentPurged, sent[0].Type)
				assert.Equal(t, tenant, sent[0].OrderingKey)
			}
		})
	}
}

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
			keys.EXPECT().Rebind(gomock.Any(), tenant, versionTable, staged.ID, versionTable, newID, wrapped).Return("wrapped-for-copy", 4, nil)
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
