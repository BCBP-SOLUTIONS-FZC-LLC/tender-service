package filecontent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/test/datakey"
)

type objectStub struct {
	bytes []byte
	err   error
	asked []string
}

func (o *objectStub) Get(_ context.Context, key, version string) (io.ReadCloser, error) {
	o.asked = []string{key, version}
	if o.err != nil {
		return nil, o.err
	}
	return io.NopCloser(bytes.NewReader(o.bytes)), nil
}

func TestOpenAndRead(t *testing.T) {
	ctx := context.Background()
	plain := []byte("the bid file")
	sum := sha256.Sum256(plain)
	f := envelope.StoredFile{TenantID: uuid.New(), ObjectKey: "tenants/t/content/v", ObjectVersionID: "v1", WrappedKey: "wrapped",
		BoundRowID: uuid.New(), Size: int64(len(plain)), SHA256: hex.EncodeToString(sum[:])}
	source := datakey.NewSource(t)
	sealing := source.Key(f.BoundRowID)
	sealedBytes, err := envelope.SealAll(sealing, plain)
	require.NoError(t, err)
	wrapped := sealing.Wrapped()
	keys := func(t *testing.T) *mocks.MockKeyService {
		k := mocks.NewMockKeyService(gomock.NewController(t))
		k.EXPECT().UnwrapDataKey(gomock.Any(), f.TenantID, "content_version", f.BoundRowID, f.WrappedKey).
			Return(source.Unwrap(f.BoundRowID, wrapped), nil).AnyTimes()
		return k
	}
	t.Run("the plain bytes, from the version of the object", func(t *testing.T) {
		objects := &objectStub{bytes: sealedBytes}

		got, err := Read(ctx, objects, keys(t), f)

		require.NoError(t, err)
		assert.Equal(t, plain, got)
		assert.Equal(t, []string{f.ObjectKey, "v1"}, objects.asked)
	})
	t.Run("a changed object gives no bytes", func(t *testing.T) {
		changed := bytes.Clone(sealedBytes)
		changed[0] ^= 1

		got, err := Read(ctx, &objectStub{bytes: changed}, keys(t), f)

		assert.Empty(t, got)
		require.ErrorIs(t, err, envelope.ErrTampered)
		assertCode(t, err, errcode.InternalError)
	})
	t.Run("a store that fails", func(t *testing.T) {
		_, err := Read(ctx, &objectStub{err: errors.New("down")}, keys(t), f)

		assertCode(t, err, errcode.ObjectStoreUnavailable)
	})
	t.Run("a missing object stays itself", func(t *testing.T) {
		_, err := Open(ctx, &objectStub{err: port.ErrObjectMissing}, keys(t), f)

		require.ErrorIs(t, err, port.ErrObjectMissing)
	})
	t.Run("a key that cannot be opened", func(t *testing.T) {
		k := mocks.NewMockKeyService(gomock.NewController(t))
		k.EXPECT().UnwrapDataKey(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return(nil, errcode.New(errcode.EncryptionUnavailable, ""))

		_, err := Open(ctx, &objectStub{}, k, f)

		assertCode(t, err, errcode.EncryptionUnavailable)
	})
	t.Run("a key that is no key", func(t *testing.T) {
		k := mocks.NewMockKeyService(gomock.NewController(t))
		k.EXPECT().UnwrapDataKey(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)

		_, err := Open(ctx, &objectStub{}, k, f)

		assertCode(t, err, errcode.EncryptionUnavailable)
	})
	t.Run("a row without a usable hash", func(t *testing.T) {
		broken := f
		broken.SHA256 = "no"

		_, err := Open(ctx, &objectStub{bytes: sealedBytes}, keys(t), broken)

		assertCode(t, err, errcode.EncryptionUnavailable)
	})
}

func assertCode(t *testing.T, err error, code errcode.Code) {
	t.Helper()
	e, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, code, e.Code)
}
