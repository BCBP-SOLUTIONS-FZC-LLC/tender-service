package envelope

import "github.com/google/uuid"

// StoredFile is what reading one encrypted file takes: its object, the data key its row wraps and the row that key is
// bound to, and the size and hex SHA-256 of the plain bytes.
type StoredFile struct {
	TenantID        uuid.UUID
	ObjectKey       string
	ObjectVersionID string
	WrappedKey      string
	BoundRowID      uuid.UUID
	Size            int64
	SHA256          string
}
