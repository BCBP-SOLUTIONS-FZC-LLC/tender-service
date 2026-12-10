package documents

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
)

// EncryptionReplay resets the retry count of a version whose encryption failed for good (§7.2.19 step 9).
type EncryptionReplay struct{ store portdoc.EncryptionStore }

func NewEncryptionReplay(store portdoc.EncryptionStore) *EncryptionReplay {
	return &EncryptionReplay{store: store}
}

func (r *EncryptionReplay) Replay(ctx context.Context, tenantID, versionID uuid.UUID) error {
	return r.store.ResetEncryption(ctx, tenantID, versionID)
}

// ArchiveReplay returns a quarantined archive to Received with its expansion pending (§7.1.30 step 4, §7.2.3 step 9).
type ArchiveReplay struct{ store portdoc.RoleStore }

func NewArchiveReplay(store portdoc.RoleStore) *ArchiveReplay { return &ArchiveReplay{store: store} }

func (r *ArchiveReplay) Replay(ctx context.Context, tenantID, versionID uuid.UUID) error {
	_, err := r.store.RetryQuarantined(ctx, tenantID, versionID, true)
	if errors.Is(err, documents.ErrNotFound) {
		return nil
	}
	return err
}
