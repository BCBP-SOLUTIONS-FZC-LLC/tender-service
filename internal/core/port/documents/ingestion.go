package documents

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
)

// IngestMove is an ingestion event's move of a version's ingestion state (§7.2.12).
type IngestMove struct {
	From, To documents.IngestState
	Stage    *string
	Failures *int
	Reason   *string
}

// IngestStore holds the writes of the ingestion events. A missing or stale row is ErrNotFound.
type IngestStore interface {
	Get(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error)
	IngestMoveAllowed(ctx context.Context, from, to documents.IngestState) (bool, error)
	MoveIngest(ctx context.Context, tenantID, versionID uuid.UUID, m IngestMove) (documents.Version, error)
	RaiseRoleReindexed(ctx context.Context, tenantID, versionID uuid.UUID, roleVersion int) error
	// SetRoleByProposal applies an ingestion proposal unless a person set the role.
	SetRoleByProposal(ctx context.Context, tenantID, versionID uuid.UUID, role string, confidence float64) (documents.Version, error)
}
