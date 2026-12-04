// Package sealing holds the ports of the Sealing and Decisions module.
package sealing

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
)

// ArtifactStore holds the artifact rows (§3.6). A missing row answers sealing.ErrNotFound.
type ArtifactStore interface {
	Rendered(ctx context.Context, tenantID, deliverableID uuid.UUID) (sealing.Artifact, error)
	InsertRendered(ctx context.Context, a sealing.Artifact) (sealing.Artifact, error)
	// VoidRendered voids the Deliverable's rendered artifact and returns it; with none it answers sealing.ErrNotFound.
	VoidRendered(ctx context.Context, tenantID, deliverableID uuid.UUID) (sealing.Artifact, error)
}
