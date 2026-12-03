package port

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
)

type GrantPair struct {
	TenderID uuid.UUID
	UserID   uuid.UUID
}

type Grants interface {
	Check(ctx context.Context, tenantID, tenderID, userID uuid.UUID, strong bool) (access.Grant, error)
	BatchCheck(ctx context.Context, tenantID uuid.UUID, pairs []GrantPair) ([]access.Grant, error)
}

type SystemDepartments interface {
	Resolve(ctx context.Context, tenantID uuid.UUID) (access.SystemDepartments, error)
}
