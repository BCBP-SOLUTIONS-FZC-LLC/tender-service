package sealing

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
)

// PackageIssuer is the Procurement module's side of a vendor_package record (§7.5.2).
type PackageIssuer interface {
	// CheckIssue makes the Package checks before the record is sealed and answers the vendors of the named invitations,
	// in order.
	CheckIssue(ctx context.Context, id identity.Identity, tenderID, packageID uuid.UUID, version int64, invitationIDs []uuid.UUID,
		about *uuid.UUID) ([]uuid.UUID, error)
	// ApplyIssue writes the Package side in the record's transaction, after the Tender lock.
	ApplyIssue(ctx context.Context, id identity.Identity, tenderID, packageID uuid.UUID, version int64, invitationIDs []uuid.UUID,
		about *uuid.UUID, submissionID uuid.UUID) error
	// CorrectionVendors answers the vendors of the invitations a correction of the Package's record names, in order (§7.4.16
	// step 4).
	CorrectionVendors(ctx context.Context, tenantID, tenderID, packageID uuid.UUID, invitationIDs []uuid.UUID) ([]uuid.UUID, error)
	// IssueRoles answers the document roles an issue may pass on to vendors (§7.5.6 step 1).
	IssueRoles(ctx context.Context, tenantID uuid.UUID) ([]string, error)
}

// PackageStageStarter is the Procurement module's side of the package list approval, which starts one package
// workflow per drafting Package (§7.4.13 steps 9 and 32). The plan is the module's own.
type PackageStageStarter interface {
	// PlanPackageStages runs the reads of a service Stage start before anything is sealed.
	PlanPackageStages(ctx context.Context, id identity.Identity, tenderID uuid.UUID) (any, error)
	// StartPackageStages inserts the Stages, or the configuration fault's record, in the approval's transaction
	// after the Tender lock.
	StartPackageStages(ctx context.Context, id identity.Identity, tenderID uuid.UUID, plan any) error
}

// VendorSelector is the Procurement module's side of a vendor_selection decision (§7.4.2 step 11, §7.4.5).
type VendorSelector interface {
	// CheckSelection checks the named Package and invitation before the decision is taken.
	CheckSelection(ctx context.Context, tenantID, tenderID, packageID, invitationID uuid.UUID) error
	// ApplySelection selects the invitation and moves the Package in the sealing transaction, after the Tender lock. A
	// Package or invitation that moved while the decision waited for approval refuses the seal.
	ApplySelection(ctx context.Context, id identity.Identity, tenderID, packageID, invitationID uuid.UUID, at time.Time) error
}
