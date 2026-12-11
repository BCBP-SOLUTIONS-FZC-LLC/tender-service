package sealing

import (
	"context"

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
}
