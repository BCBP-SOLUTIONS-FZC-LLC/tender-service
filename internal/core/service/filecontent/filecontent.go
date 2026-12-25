// Package filecontent reads the stored bytes of a clean file version, decrypted and checked (LLD §7.2.19).
package filecontent

import (
	"context"
	"errors"
	"io"

	libenv "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// Objects reads a stored object.
type Objects interface {
	Get(ctx context.Context, key, versionID string) (io.ReadCloser, error)
}

// fileTable is the row kind a file version's data key is bound to (LLD §3.10).
const fileTable = "content_version"

// Unwrap opens a wrapped data key for the row it was wrapped for.
type Unwrap func(ctx context.Context, tenantID uuid.UUID, table string, rowID uuid.UUID, wrapped string) (*libenv.DataKey, error)

// Open streams the file, its last part held back until the whole of it matched the row's size and hash. A store that
// does not hold the object answers port.ErrObjectMissing.
func Open(ctx context.Context, objects Objects, keys port.KeyService, f envelope.StoredFile) (io.ReadCloser, error) {
	return OpenWith(ctx, objects, keys.UnwrapDataKey, fileTable, f)
}

// OpenWith is Open for the object of a row of another table or key purpose.
func OpenWith(ctx context.Context, objects Objects, unwrap Unwrap, table string, f envelope.StoredFile) (io.ReadCloser, error) {
	key, err := unwrap(ctx, f.TenantID, table, f.BoundRowID, f.WrappedKey)
	if err != nil {
		return nil, err
	}
	if err := envelope.CheckKey(key); err != nil {
		return nil, errcode.Wrap(errcode.EncryptionUnavailable, "", err)
	}
	object, err := objects.Get(ctx, f.ObjectKey, f.ObjectVersionID)
	if err != nil {
		key.Close()
		if errors.Is(err, port.ErrObjectMissing) {
			return nil, err
		}
		return nil, errcode.Wrap(errcode.ObjectStoreUnavailable, "", err)
	}
	plain, err := envelope.NewVerifiedReader(key, f.Size, f.SHA256, object)
	if err != nil {
		key.Close()
		_ = object.Close()
		return nil, errcode.Wrap(errcode.EncryptionUnavailable, "", err)
	}
	return &file{ReadCloser: plain, close: []func(){func() { _ = object.Close() }, key.Close}}, nil
}

type file struct {
	io.ReadCloser
	close []func()
}

func (f *file) Close() error {
	err := f.ReadCloser.Close()
	for _, c := range f.close {
		c()
	}
	return err
}

// Read is Open with the whole file read, for a step that builds from it.
func Read(ctx context.Context, objects Objects, keys port.KeyService, f envelope.StoredFile) ([]byte, error) {
	body, err := Open(ctx, objects, keys, f)
	if err != nil {
		return nil, err
	}
	defer func() { _ = body.Close() }()
	plain, err := io.ReadAll(body)
	switch {
	case errors.Is(err, envelope.ErrTampered):
		return nil, errcode.Wrap(errcode.InternalError, "", err)
	case err != nil:
		return nil, errcode.Wrap(errcode.ObjectStoreUnavailable, "", err)
	}
	return plain, nil
}
