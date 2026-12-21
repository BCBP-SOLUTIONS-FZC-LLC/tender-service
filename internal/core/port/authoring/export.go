package authoring

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// ExportDeliverable is one Deliverable of the reporting export with the last sequence of its Tender's chain.
type ExportDeliverable struct {
	ID                        uuid.UUID
	TenderID                  uuid.UUID
	StageID                   uuid.UUID
	PackageID                 *uuid.UUID
	Key                       string
	OwningDepartmentID        uuid.UUID
	ContributingDepartmentIDs []uuid.UUID
	State                     string
	PrepareNodeKey            *string
	ReviewNodeKey             *string
	ApproveNodeKey            *string
	OwnerUserID               *uuid.UUID
	DueAt                     *time.Time
	RecordVersion             int64
	OccurredAt                time.Time
	ChainSeq                  int64
}

// ExportSection is one Section of the reporting export with the last sequence of its Tender's chain.
type ExportSection struct {
	ID            uuid.UUID
	TenderID      uuid.UUID
	DeliverableID uuid.UUID
	State         string
	OccurredAt    time.Time
	ChainSeq      int64
}

// ExportStore reads the Deliverables and Sections of the reporting export, each page ordered by id after the id when given.
type ExportStore interface {
	ExportDeliverables(ctx context.Context, tenantID uuid.UUID, after *uuid.UUID, limit int) ([]ExportDeliverable, error)
	ExportSections(ctx context.Context, tenantID uuid.UUID, after *uuid.UUID, limit int) ([]ExportSection, error)
}
