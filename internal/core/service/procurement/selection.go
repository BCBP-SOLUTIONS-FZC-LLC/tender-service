package procurement

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
)

// CheckSelection checks the Package and invitation a vendor_selection decision names (§7.4.2 step 11).
func (s *Packages) CheckSelection(ctx context.Context, tenantID, tenderID, packageID, invitationID uuid.UUID) error {
	p, err := s.d.Store.Get(ctx, tenantID, tenderID, packageID)
	if errors.Is(err, procurement.ErrNotFound) || (err == nil && p.State != procurement.PackageUnderEvaluation) {
		return errcode.New(errcode.DecisionReferenceInvalid, "no Package of the Tender is under evaluation")
	}
	if err != nil {
		return err
	}
	return s.d.Invitations.CheckSelectable(ctx, tenantID, tenderID, packageID, p.Round, invitationID)
}

// ApplySelection selects the invitation and moves the Package to selected in the sealing transaction (§7.4.5). A Package
// that left under_evaluation while the decision waited for approval refuses the seal.
func (s *Packages) ApplySelection(ctx context.Context, id identity.Identity, tenderID, packageID, invitationID uuid.UUID, at time.Time) error {
	row, err := s.d.Store.GetForUpdate(ctx, id.TenantID, tenderID, packageID)
	if err != nil {
		return missing(err)
	}
	if row.State != procurement.PackageUnderEvaluation {
		return errcode.New(errcode.PackageStateInvalid, "").With("state", string(row.State))
	}
	if err := s.d.Invitations.Select(ctx, id.TenantID, packageID, row.Round, invitationID, at); err != nil {
		return err
	}
	if err := s.d.Store.MoveToSelected(ctx, id.TenantID, packageID); err != nil {
		return err
	}
	return s.append(ctx, id, tenderID, procurement.EntryPackageMoved,
		procurement.MovedFacts(row, procurement.PackageUnderEvaluation, procurement.PackageSelected))
}
