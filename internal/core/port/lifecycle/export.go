package lifecycle

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// ExportTender is one Tender of the reporting export with the last sequence of its chain (§5.2.1.12.6).
type ExportTender struct {
	ID                     uuid.UUID
	State                  string
	HeldFromState          *string
	ClientID               *uuid.UUID
	Sector                 *string
	Region                 *string
	Restricted             bool
	EstimatedValue         *string
	EstimatedValueCurrency *string
	ReceivedAt             time.Time
	SubmissionDeadline     *time.Time
	StateChangedAt         time.Time
	TerminalAt             *time.Time
	BDOwnerUserID          *uuid.UUID
	SharedDepartmentIDs    []uuid.UUID
	DepartmentsVersion     int64
	ChainSeq               int64
}

// ExportStore reads the Tenders of the reporting export.
type ExportStore interface {
	// SnapshotTime is the database's start time of the current transaction.
	SnapshotTime(ctx context.Context) (time.Time, error)
	// ExportTenders is one page of the tenant's Tenders ordered by id, after the Tender id when given.
	ExportTenders(ctx context.Context, tenantID uuid.UUID, after *uuid.UUID, limit int) ([]ExportTender, error)
}
