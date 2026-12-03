// Package documents holds the ports of the Documents module.
package documents

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
)

type ListFilter struct {
	View            documents.ListView
	IngestState     *documents.IngestState
	Role            *string
	AddendumPending bool
	NameContains    *string
	AfterAt         *time.Time
	AfterName       *string
	AfterID         *uuid.UUID
	Limit           int
}

type Store interface {
	Insert(ctx context.Context, v documents.Version) (documents.Version, bool, error)
	Get(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error)
	NextVersionNo(ctx context.Context, tenantID, tenderID, documentID uuid.UUID) (next int, exists bool, err error)
	LiveOriginal(ctx context.Context, tenantID, tenderID uuid.UUID, hash string) (documents.Version, error)
	List(ctx context.Context, tenantID, tenderID uuid.UUID, f ListFilter) ([]documents.Version, error)
	Versions(ctx context.Context, tenantID, tenderID, documentID uuid.UUID, afterVersionNo *int, limit int) ([]documents.Version, error)
}
