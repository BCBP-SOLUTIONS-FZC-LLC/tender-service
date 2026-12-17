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
	Sector   *string
	Region   *string
	Archived bool
}

// StartRefusal is the engine's refusal of a person's start: its code and, for ASSIGNEE_INELIGIBLE, the nodes it named.
type StartRefusal struct {
	Code     string
	NodeKeys []string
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
	// SetClassification sets each axis given, leaving a nil one as it is.
	SetClassification(ctx context.Context, tenantID, id uuid.UUID, regime, structure *string) (lifecycle.Tender, error)
	List(ctx context.Context, f ListFilter) ([]lifecycle.Tender, error)
	UpdateMetadata(ctx context.Context, tenantID, id uuid.UUID, p lifecycle.Patch) (lifecycle.Tender, error)
	// UpdateBidCost sets the hours and currency and sets the amount to the sum of the Tender's category rows.
	UpdateBidCost(ctx context.Context, tenantID, id uuid.UUID, b lifecycle.BidCost) (lifecycle.Tender, error)
	// BidCostItems lists the Tender's set categories by key.
	BidCostItems(ctx context.Context, tenantID, tenderID uuid.UUID) ([]lifecycle.BidCostItem, error)
	// SetBidCostItems sets or replaces each category with a value and clears each category with nil.
	SetBidCostItems(ctx context.Context, tenantID, tenderID uuid.UUID, changes map[lifecycle.BidCostCategory]*string) error
	// TenantBidCostCategories reads the tenant's own bid cost categories in display order, none for a tenant without settings.
	TenantBidCostCategories(ctx context.Context, tenantID uuid.UUID) ([]lifecycle.TenantBidCostCategory, error)
	// ShareTenantBidCostCategories is the same read under a share lock on the tenant's settings row, held to the end of the
	// transaction, so a settings write waits for the bid cost write that read the list (§7.1.2 step 6).
	ShareTenantBidCostCategories(ctx context.Context, tenantID uuid.UUID) ([]lifecycle.TenantBidCostCategory, error)
	Move(ctx context.Context, tenantID, id uuid.UUID, from, to lifecycle.State) (lifecycle.Tender, error)
	Client(ctx context.Context, tenantID, clientID uuid.UUID) (Client, error)
	WorkingDepartments(ctx context.Context, tenantID, tenderID uuid.UUID) ([]uuid.UUID, error)
	RaiseDepartmentsVersion(ctx context.Context, tenantID, tenderID uuid.UUID) (lifecycle.Tender, error)
	LiveStages(ctx context.Context, tenantID uuid.UUID, tenderIDs []uuid.UUID) (map[uuid.UUID][]lifecycle.LiveStage, error)

	SetStagesWanted(ctx context.Context, tenantID, tenderID uuid.UUID, posture lifecycle.Posture) error
	LockLiveStages(ctx context.Context, tenantID, tenderID uuid.UUID) ([]lifecycle.LiveStage, error)
	MoveStage(ctx context.Context, tenantID, stageID uuid.UUID, from, to string) error
	CancelInstancesOfEndedStages(ctx context.Context, tenantID, tenderID uuid.UUID) error
	// CancelStageInstance wants the instance of one ended Stage cancelled.
	CancelStageInstance(ctx context.Context, tenantID, stageID uuid.UUID) error
	PendingEngineCalls(ctx context.Context, tenantID, tenderID uuid.UUID) (int, error)
	// CountTowardLimit counts the tenant's Tenders whose counts_toward_limit is true (§4.1.4).
	CountTowardLimit(ctx context.Context, tenantID uuid.UUID) (int, error)
	IsLiveDocumentVersion(ctx context.Context, tenantID, tenderID, versionID uuid.UUID) (bool, error)
	MoveToContracted(ctx context.Context, tenantID, id uuid.UUID, from lifecycle.State, executedOn string) (lifecycle.Tender, error)
	Stages(ctx context.Context, tenantID, tenderID uuid.UUID, liveOnly bool, after *lifecycle.Cursor, limit int) ([]lifecycle.Stage, error)
	Stage(ctx context.Context, tenantID, tenderID, stageID uuid.UUID) (lifecycle.Stage, error)
	LockStage(ctx context.Context, tenantID, tenderID, stageID uuid.UUID) (lifecycle.Stage, error)
	InsertStage(ctx context.Context, n lifecycle.NewStage) (lifecycle.Stage, error)
	LiveStageLevelRows(ctx context.Context, tenantID, tenderID uuid.UUID, stageType string) (int, error)
	StartRefusal(ctx context.Context, tenantID, stageID uuid.UUID) (StartRefusal, error)
	StageMoveAllowed(ctx context.Context, stageType, from, to string) (bool, error)
	ShareDepartment(ctx context.Context, tenantID, tenderID, departmentID uuid.UUID) (lifecycle.Tender, bool, error)
	UnshareDepartment(ctx context.Context, tenantID, tenderID, departmentID uuid.UUID) (lifecycle.Tender, bool, error)
	StagesOfInstances(ctx context.Context, tenantID uuid.UUID, instanceIDs []uuid.UUID) (map[uuid.UUID]lifecycle.LiveStage, error)
	Restrict(ctx context.Context, tenantID, tenderID uuid.UUID) (lifecycle.Tender, bool, error)
	Exists(ctx context.Context, tenantID, tenderID uuid.UUID) (exists, live bool, err error)
	RestrictedForRepublish(ctx context.Context, tenantID, afterID uuid.UUID, limit int) (map[uuid.UUID]int64, error)
	SetKeyDates(ctx context.Context, t lifecycle.Tender) (lifecycle.Tender, error)
	SetCollection(ctx context.Context, tenantID, tenderID, collectionID uuid.UUID) error
	SetUnsetLiveStageBaseDates(ctx context.Context, tenantID, tenderID uuid.UUID, base time.Time) error
	ExtractionSource(ctx context.Context, tenantID, tenderID uuid.UUID) (*uuid.UUID, error)
	SetLiveStageBaseDates(ctx context.Context, tenantID, tenderID uuid.UUID, base time.Time) error
	TendersByIDs(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]lifecycle.Tender, error)
	WithDepartmentStanding(ctx context.Context, tenantID uuid.UUID, ids, departments []uuid.UUID) ([]uuid.UUID, error)
}
