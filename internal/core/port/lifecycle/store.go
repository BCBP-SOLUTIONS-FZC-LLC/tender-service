// Package lifecycle holds the ports of the lifecycle module.
package lifecycle

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

type Client struct {
	ID       uuid.UUID
	Name     string
	Archived bool
}

type ListFilter struct {
	TenantID         uuid.UUID
	States           []lifecycle.State
	ClientID         *uuid.UUID
	BDOwnerUserID    *uuid.UUID
	TitleContains    *string
	BroadStanding    bool
	CallerDepartment []uuid.UUID
	AfterReceivedAt  *time.Time
	AfterID          *uuid.UUID
	Limit            int
}

type Store interface {
	Insert(ctx context.Context, id, tenantID uuid.UUID, in lifecycle.NewTender, receivedAt time.Time) (lifecycle.Tender, error)
	Get(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Tender, error)
	GetForUpdate(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Tender, error)
	List(ctx context.Context, f ListFilter) ([]lifecycle.Tender, error)
	UpdateMetadata(ctx context.Context, tenantID, id uuid.UUID, p lifecycle.Patch) (lifecycle.Tender, error)
	UpdateBidCost(ctx context.Context, tenantID, id uuid.UUID, b lifecycle.BidCost) (lifecycle.Tender, error)
	Move(ctx context.Context, tenantID, id uuid.UUID, from, to lifecycle.State) (lifecycle.Tender, error)
	Client(ctx context.Context, tenantID, clientID uuid.UUID) (Client, error)
	WorkingDepartments(ctx context.Context, tenantID, tenderID uuid.UUID) ([]uuid.UUID, error)
	LiveStages(ctx context.Context, tenantID uuid.UUID, tenderIDs []uuid.UUID) (map[uuid.UUID][]lifecycle.LiveStage, error)
}
