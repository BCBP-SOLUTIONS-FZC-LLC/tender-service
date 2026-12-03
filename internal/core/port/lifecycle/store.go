// Package lifecycle holds the ports of the lifecycle module.
package lifecycle

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

// Client is the client copy a Tender names (§2.4).
type Client struct {
	ID       uuid.UUID
	Name     string
	Archived bool
}

// ListFilter is the Tender list query (§5.2.1.1.1). The caller's standing on
// ordinary Tenders is applied by the store; restricted Tenders come back for
// the grant check.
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

// Store reads and writes Tender rows. Every write joins the caller's
// transaction. A missing row is lifecycle.ErrNotFound, and a write that names
// a stale record_version is lifecycle.ErrVersionConflict.
type Store interface {
	Insert(ctx context.Context, id, tenantID uuid.UUID, in lifecycle.NewTender, receivedAt time.Time) (lifecycle.Tender, error)
	Get(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Tender, error)
	GetForUpdate(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Tender, error)
	List(ctx context.Context, f ListFilter) ([]lifecycle.Tender, error)
	UpdateMetadata(ctx context.Context, tenantID, id uuid.UUID, p lifecycle.Patch) (lifecycle.Tender, error)
	UpdateBidCost(ctx context.Context, tenantID, id uuid.UUID, b lifecycle.BidCost) (lifecycle.Tender, error)
	// Move changes the state when the row is still in from (lifecycle.ErrStateChanged otherwise).
	Move(ctx context.Context, tenantID, id uuid.UUID, from, to lifecycle.State) (lifecycle.Tender, error)
	Client(ctx context.Context, tenantID, clientID uuid.UUID) (Client, error)
	WorkingDepartments(ctx context.Context, tenantID, tenderID uuid.UUID) ([]uuid.UUID, error)
	LiveStages(ctx context.Context, tenantID uuid.UUID, tenderIDs []uuid.UUID) (map[uuid.UUID][]lifecycle.LiveStage, error)
}
