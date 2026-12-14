package documents

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
)

func TestSourceGetReadsTheVersionRow(t *testing.T) {
	ctrl := gomock.NewController(t)
	store := documentsmocks.NewMockStore(ctrl)
	tenant, id := uuid.New(), uuid.New()
	want := documents.Version{ID: id, TenantID: tenant}
	store.EXPECT().Get(gomock.Any(), tenant, id).Return(want, nil)
	got, err := (&Documents{store: store}).Source().Get(context.Background(), tenant, id)
	require.NoError(t, err)
	assert.Equal(t, want, got)

	missing := errors.New("missing")
	store.EXPECT().Get(gomock.Any(), tenant, id).Return(documents.Version{}, missing)
	_, err = (&Documents{store: store}).Source().Get(context.Background(), tenant, id)
	assert.ErrorIs(t, err, missing)
}

func TestSourceOpen(t *testing.T) {
	tenant := uuid.New()
	tender := uuid.New()
	plain := []byte("bill of quantities")
	key := bytes.Repeat([]byte{7}, 32)
	sealed, err := envelope.SealAll(key, plain)
	require.NoError(t, err)
	wrapped, objectVersion := "wrapped-key", "obj-v1"
	encrypted := documents.Version{ID: uuid.New(), TenantID: tenant, TenderID: &tender, ObjectKey: "tenants/x/doc", ObjectVersionID: &objectVersion,
		WrappedDataKey: &wrapped}
	staged := documents.Version{ID: uuid.New(), TenantID: tenant, TenderID: &tender}
	original := uuid.New()
	duplicate := documents.Version{ID: uuid.New(), TenantID: tenant, TenderID: &tender, DuplicateOfID: &original}

	read := func(t *testing.T, body io.ReadCloser, err error) string {
		t.Helper()
		require.NoError(t, err)
		defer func() { _ = body.Close() }()
		got, err := io.ReadAll(body)
		require.NoError(t, err)
		return string(got)
	}
	newDocs := func(t *testing.T) (*Documents, *mocks.MockObjectStore, *mocks.MockKeyService) {
		ctrl := gomock.NewController(t)
		objects, keys := mocks.NewMockObjectStore(ctrl), mocks.NewMockKeyService(ctrl)
		return &Documents{objects: objects, keys: keys}, objects, keys
	}

	t.Run("an encrypted version is decrypted with the key its row wraps", func(t *testing.T) {
		d, objects, keys := newDocs(t)
		keys.EXPECT().UnwrapDataKey(gomock.Any(), tenant, versionTable, encrypted.ID, wrapped).Return(key, nil)
		objects.EXPECT().Get(gomock.Any(), "tenants/x/doc", objectVersion).Return(io.NopCloser(bytes.NewReader(sealed)), nil)
		body, err := d.Source().Open(context.Background(), tenant, encrypted)
		assert.Equal(t, string(plain), read(t, body, err))
	})
	t.Run("a version not yet encrypted is read from its staging key", func(t *testing.T) {
		d, objects, _ := newDocs(t)
		objects.EXPECT().Get(gomock.Any(), documents.StagingKey(tenant, staged.ID), "").Return(io.NopCloser(bytes.NewReader(plain)), nil)
		body, err := d.Source().Open(context.Background(), tenant, staged)
		assert.Equal(t, string(plain), read(t, body, err))
	})
	t.Run("a duplicate is read from its original's staging key", func(t *testing.T) {
		d, objects, _ := newDocs(t)
		objects.EXPECT().Get(gomock.Any(), documents.StagingKey(tenant, original), "").Return(io.NopCloser(bytes.NewReader(plain)), nil)
		body, err := d.Source().Open(context.Background(), tenant, duplicate)
		assert.Equal(t, string(plain), read(t, body, err))
	})
	t.Run("a staged object that is gone is a version that is not found", func(t *testing.T) {
		d, objects, _ := newDocs(t)
		objects.EXPECT().Get(gomock.Any(), documents.StagingKey(tenant, staged.ID), "").Return(nil, port.ErrObjectMissing)
		_, err := d.Source().Open(context.Background(), tenant, staged)
		e, ok := errcode.As(err)
		require.True(t, ok)
		assert.Equal(t, errcode.DocumentVersionNotFound, e.Code)
	})
	t.Run("a data key that cannot be unwrapped fails", func(t *testing.T) {
		d, _, keys := newDocs(t)
		down := errors.New("key service down")
		keys.EXPECT().UnwrapDataKey(gomock.Any(), tenant, versionTable, encrypted.ID, wrapped).Return(nil, down)
		_, err := d.Source().Open(context.Background(), tenant, encrypted)
		assert.ErrorIs(t, err, down)
	})
	t.Run("a data key of the wrong length is refused before any byte is read", func(t *testing.T) {
		d, _, keys := newDocs(t)
		keys.EXPECT().UnwrapDataKey(gomock.Any(), tenant, versionTable, encrypted.ID, wrapped).Return([]byte("short"), nil)
		_, err := d.Source().Open(context.Background(), tenant, encrypted)
		e, ok := errcode.As(err)
		require.True(t, ok)
		assert.Equal(t, errcode.EncryptionUnavailable, e.Code)
	})
	t.Run("an encrypted object that is gone is a version that is not found", func(t *testing.T) {
		d, objects, keys := newDocs(t)
		keys.EXPECT().UnwrapDataKey(gomock.Any(), tenant, versionTable, encrypted.ID, wrapped).Return(key, nil)
		objects.EXPECT().Get(gomock.Any(), "tenants/x/doc", objectVersion).Return(nil, port.ErrObjectMissing)
		_, err := d.Source().Open(context.Background(), tenant, encrypted)
		e, ok := errcode.As(err)
		require.True(t, ok)
		assert.Equal(t, errcode.DocumentVersionNotFound, e.Code)
	})
}
