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
