package commercial

import (
	"context"
	"time"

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
	// UpdateScalars writes the fields of the patch, with the waiver step it carries, and returns the row.
	UpdateScalars(ctx context.Context, tenantID uuid.UUID, recordVersion int64, p commercial.SettingsPatch) (commercial.Settings, error)
	ReplaceLimits(ctx context.Context, tenantID uuid.UUID, recordVersion int64, limits []commercial.ApprovalLimit) (commercial.Settings, error)
	ReplacePositions(ctx context.Context, tenantID uuid.UUID, recordVersion int64, positions []commercial.ContractPosition) (commercial.Settings, error)
	ReplaceRates(ctx context.Context, tenantID uuid.UUID, recordVersion int64, rates []commercial.ExchangeRate) (commercial.Settings, error)
	// OpenWaiver inserts a waiver in the caller's transaction.
	OpenWaiver(ctx context.Context, w commercial.Waiver) error
	// CloseWaiver sets switched_on_at on the tenant's open waiver and answers commercial.ErrNotFound when it is not open.
	CloseWaiver(ctx context.Context, tenantID, waiverID uuid.UUID, at time.Time) error
	// Waiver reads one waiver and answers commercial.ErrNotFound when the tenant has none of that id.
	Waiver(ctx context.Context, tenantID, waiverID uuid.UUID) (commercial.Waiver, error)
}
