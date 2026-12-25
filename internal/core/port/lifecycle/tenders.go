package lifecycle

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

// TenderAccess is how other modules read a Tender with the caller's standing
// and take its row lock (§7.1.0, §10.2).
type TenderAccess interface {
	Load(ctx context.Context, id identity.Identity, tenderID uuid.UUID, need access.Level, strong bool) (lifecycle.Tender, error)
	Lock(ctx context.Context, tenantID, tenderID uuid.UUID) (lifecycle.Tender, error)
	WorkingDepartments(ctx context.Context, tenantID, tenderID uuid.UUID) ([]uuid.UUID, error)
	// Holders lists the users who hold a grant on a restricted Tender other than the actor, read from the Tender ACL
	// Service's system grant list, for the recipients of an event (§6.2.3.1). It is a peer call and runs before the
	// transaction. An ordinary Tender, a failed read and a Tender with no grant holder give nil.
	Holders(ctx context.Context, t lifecycle.Tender, actor uuid.UUID) []uuid.UUID
	// DepartmentsChanged raises departments_version of a Tender the caller has locked and returns the
	// TenderDepartmentsChanged payload with the full list (§6.2.1.11).
	DepartmentsChanged(ctx context.Context, tenantID, tenderID uuid.UUID, chainSeq int64) (map[string]any, error)
	RequireTenderBDOrAdmin(ctx context.Context, id identity.Identity) error
	// ContractsLevel is the caller's level in the Contracts department, LevelNone for a caller outside it.
	ContractsLevel(ctx context.Context, id identity.Identity) (identity.Level, error)
	// RequireContractsApprover admits approver level in the Contracts department (§7.6.14 step 2).
	RequireContractsApprover(ctx context.Context, id identity.Identity) error
	// SetCollection stores ingestion's collection id on the Tender once (§7.2.12 step 2).
	SetCollection(ctx context.Context, tenantID, tenderID, collectionID uuid.UUID) error
	// Stage reads a Stage of the Tender; another Tender's Stage answers STAGE_NOT_FOUND.
	Stage(ctx context.Context, tenantID, tenderID, stageID uuid.UUID) (lifecycle.Stage, error)
	// VisibleRestricted reports which of the restricted Tenders the caller holds a live grant on, in one Tender ACL batch
	// check per 50 Tenders.
	VisibleRestricted(ctx context.Context, id identity.Identity, tenderIDs []uuid.UUID) (map[uuid.UUID]bool, error)
}

// KeyDates copies a corrected Key Tender Information date onto a Tender the caller has locked (§7.2.16 step 8).
type KeyDates interface {
	// holders are the users TenderDeadlineMoved names on a restricted Tender, read before the transaction (§6.2.3.1).
	Correct(ctx context.Context, t lifecycle.Tender, kind string, at time.Time, chainSeq int64, holders []uuid.UUID) error
	// Extracted copies an extraction's dates without announcing a deadline move. It returns the version to flag
	// for a moved submission deadline, or nil (§7.2.14 step 8).
	Extracted(ctx context.Context, t lifecycle.Tender, dates map[string]time.Time, chainSeq int64) (*uuid.UUID, error)
	// Confirmed announces the submission deadline an extraction copied, once a confirmed addendum makes it the
	// Tender's, and moves the base date of every live Stage to it (§7.2.13 steps 9 and 11).
	Confirmed(ctx context.Context, t lifecycle.Tender, chainSeq int64, holders []uuid.UUID) error
}

// GenericPlan is a generic Stage start resolved before its transaction; Plan is the lifecycle module's own.
type GenericPlan struct {
	Plan any
}

// GenericStages starts the generic Stage of a confirmed addendum, a person's start (§7.2.13 steps 6 to 9).
type GenericStages interface {
	// PlanGeneric checks the tenant state, chooses the generic workflow and resolves its Deliverable set.
	PlanGeneric(ctx context.Context, id identity.Identity, t lifecycle.Tender, workflowID *uuid.UUID) (GenericPlan, error)
	// InsertGeneric inserts the Stage, its Deliverables and StageStarted in the caller's transaction.
	InsertGeneric(ctx context.Context, id identity.Identity, tenderID, stageID uuid.UUID, p GenericPlan) error
	// Start sends the start after the commit.
	Start(ctx context.Context, tenantID, tenderID, stageID uuid.UUID)
}

// ServiceStart names a Stage the service starts and the act that causes it (§7.1.22 step 1).
type ServiceStart struct {
	StageType string
	PackageID *uuid.UUID
	Cause     string
	// PerPackage reads the per-package binding for a start that names no Package: the package list approval's plan,
	// made before the Packages are read, and its configuration fault when there are none.
	PerPackage bool
	// Reopen names the Approved Deliverables a revised offer's Stage takes as a new round in place of its Deliverable
	// set (§7.1.22 step 7).
	Reopen []Reopen
}

// Reopen is a Deliverable a revised offer reopens, with its key in the profile.
type Reopen struct {
	DeliverableID uuid.UUID `json:"deliverable_id"`
	Key           string    `json:"key"`
}

// ServicePlan is a service Stage start resolved before the causing transaction. Fault holds the code of a
// configuration fault: the act still commits, with a terminal-failure record in place of the Stage (§7.1.22 step 5).
// Plan is the lifecycle module's own.
type ServicePlan struct {
	Start ServiceStart
	Fault string
	Plan  any
}

// ServiceStages starts a Stage under the tenant's automation principal on behalf of another module's act (§7.1.22).
type ServiceStages interface {
	// PlanService runs the reads before the causing transaction. A principal or peer failure is returned for the
	// causing route to answer.
	PlanService(ctx context.Context, id identity.Identity, t lifecycle.Tender, start ServiceStart) (ServicePlan, error)
	// InsertService writes the Stage, or the configuration fault's record, in the causing transaction after its Tender
	// row lock. The Stage retry job sends the start.
	InsertService(ctx context.Context, id identity.Identity, tenderID, stageID uuid.UUID, p ServicePlan) error
	// EndPackageStages moves each live Stage of the Package whose type the map names to the state it gives, appends
	// StageMoved with the cause, abandons the Stage's open Deliverables and wants its instance cancelled, in the caller's
	// transaction after its Tender row lock (§7.5.4 step 8, §7.5.5 step 5).
	EndPackageStages(ctx context.Context, id identity.Identity, tenderID, packageID uuid.UUID, to map[string]string, cause string) error
}

// Citations refuses a document version that is not clean: CheckCitable before anything is sealed, LockCitable in the
// citing transaction (§7.2.22 step 18).
type Citations interface {
	CheckCitable(ctx context.Context, tenantID uuid.UUID, versionIDs []uuid.UUID) error
	LockCitable(ctx context.Context, tenantID uuid.UUID, versionIDs []uuid.UUID) error
}

// AddendumFlagger flags the latest live version that arrived since the Tender left Received, and appends
// AddendumFlagged, inside the caller's transaction (§7.1.7 step 6).
type AddendumFlagger interface {
	FlagLatest(ctx context.Context, id identity.Identity, t lifecycle.Tender, reason string) error
}
