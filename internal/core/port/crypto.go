package port

import (
	"context"

	"github.com/google/uuid"
)

type Protected struct {
	Table      string
	RowID      uuid.UUID
	Ciphertext string
}

type Encrypter interface {
	Encrypt(ctx context.Context, tenantID uuid.UUID, table string, rowID uuid.UUID, plaintext []byte) (string, error)
	Decrypt(ctx context.Context, tenantID uuid.UUID, items []Protected) ([][]byte, error)
}

// KeyService issues and unwraps the per-version data keys of document envelope encryption (LLD §7.2.19).
type KeyService interface {
	DataKey(ctx context.Context, tenantID uuid.UUID, table string, rowID uuid.UUID) (plain []byte, wrapped string, keyVersion int, err error)
	UnwrapDataKey(ctx context.Context, tenantID uuid.UUID, table string, rowID uuid.UUID, wrapped string) ([]byte, error)
}
