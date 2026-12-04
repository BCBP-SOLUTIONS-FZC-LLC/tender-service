package commercial

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
)

// SettingsStore holds the tenant's settings row (§3.8). A write that matches no row because the record version is stale
// answers commercial.ErrNotFound.
type SettingsStore interface {
	// Ensure inserts the tenant's row with the defaults when it has none.
	Ensure(ctx context.Context, tenantID uuid.UUID) error
	Settings(ctx context.Context, tenantID uuid.UUID) (commercial.Settings, error)
	// SettingsForUpdate locks the row and reads it.
	SettingsForUpdate(ctx context.Context, tenantID uuid.UUID) (commercial.Settings, error)
	// UpdateScalars writes the fields of the patch and returns the row.
	UpdateScalars(ctx context.Context, tenantID uuid.UUID, recordVersion int64, p commercial.SettingsPatch) (commercial.Settings, error)
	ReplaceLimits(ctx context.Context, tenantID uuid.UUID, recordVersion int64, limits []commercial.ApprovalLimit) (commercial.Settings, error)
	ReplacePositions(ctx context.Context, tenantID uuid.UUID, recordVersion int64, positions []commercial.ContractPosition) (commercial.Settings, error)
}
