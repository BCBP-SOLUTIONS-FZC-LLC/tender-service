package procurement

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
)

// CheckIssue makes the Package checks of an issue before its record is sealed (§7.5.2 steps 1 to 6) and answers the
// vendors of the named invitations, in order.
func (s *Packages) CheckIssue(ctx context.Context, id identity.Identity, tenderID, packageID uuid.UUID, version int64, invitationIDs []uuid.UUID,
	about *uuid.UUID,
) ([]uuid.UUID, error) {
	if err := s.issuer(ctx, id); err != nil {
		return nil, err
	}
	p, err := s.read(ctx, id.TenantID, tenderID, packageID)
	if err != nil {
		return nil, err
	}
	if p.RecordVersion != version {
		return nil, staleVersion(p.RecordVersion)
	}
	if err := issuable(p, about); err != nil {
		return nil, err
	}
	if len(invitationIDs) == 0 {
		return nil, errcode.New(errcode.PackageHasNoBidders, "")
	}
	vendors, err := s.d.Invitations.IssueVendors(ctx, id.TenantID, tenderID, packageID, p.Round, invitationIDs)
	if err != nil {
		return vendors, err
	}
	if err := s.unsent(ctx, id.TenantID, packageID, about, uuid.Nil); err != nil {
		return nil, err
	}
	return vendors, nil
}

// unsent refuses a document that already went to the Package's vendors. except is the record being written, which its own
// transaction already reads (§7.5.2).
func (s *Packages) unsent(ctx context.Context, tenantID, packageID uuid.UUID, about *uuid.UUID, except uuid.UUID) error {
	if about == nil {
		return nil
	}
	issues, err := s.d.Issues.VendorIssues(ctx, tenantID, packageID)
	if err != nil {
		return err
	}
	for _, is := range issues {
		if is.SubmissionID != except && is.AboutDocumentVersionID != nil && *is.AboutDocumentVersionID == *about {
			return errcode.New(errcode.IssueNotProposed, "the document already went to the Package's vendors")
		}
	}
	return nil
}

// CorrectionVendors answers the vendors of the invitations a corrected issue names, in order (§7.4.16 step 4).
func (s *Packages) CorrectionVendors(ctx context.Context, tenantID, tenderID, packageID uuid.UUID, invitationIDs []uuid.UUID) ([]uuid.UUID, error) {
	return s.d.Invitations.RecordVendors(ctx, tenantID, tenderID, packageID, invitationIDs)
}

// IssueRoles reads the document roles of client addenda and clarifications from the latest profile (§7.5.6 step 1).
func (s *Packages) IssueRoles(ctx context.Context, tenantID uuid.UUID) ([]string, error) {
	prof, err := s.d.Profiles.Latest(ctx, tenantID)
	if err != nil {
		return nil, errcode.Wrap(errcode.ProfileUnresolvable, "", err)
	}
	return prof.VendorIssueRoles(), nil
}

// ApplyIssue writes the Package side of an issue in the record's transaction, after the Tender lock: the issuing record
// on the invitations it reaches first and, for the first issue, the move to issued (§7.5.2 step 8).
func (s *Packages) ApplyIssue(ctx context.Context, id identity.Identity, tenderID, packageID uuid.UUID, version int64, invitationIDs []uuid.UUID,
	about *uuid.UUID, submissionID uuid.UUID,
) error {
	row, err := s.d.Store.GetForUpdate(ctx, id.TenantID, tenderID, packageID)
	if err != nil {
		return missing(err)
	}
	if row.RecordVersion != version {
		return staleVersion(row.RecordVersion)
	}
	if err := issuable(row, about); err != nil {
		return err
	}
	// An addendum issue keeps the record version, so another one can have committed since the check (§7.5.2).
	if err := s.unsent(ctx, id.TenantID, packageID, about, submissionID); err != nil {
		return err
	}
	// Removal and status moves lock this Package row too, so the check before the seal is repeated here (§7.4.15 step 10).
	if _, err := s.d.Invitations.IssueVendors(ctx, id.TenantID, tenderID, packageID, row.Round, invitationIDs); err != nil {
		return err
	}
	if err := s.d.Invitations.MarkIssued(ctx, id.TenantID, packageID, row.Round, invitationIDs, submissionID); err != nil {
		return err
	}
	if row.State != procurement.PackageDrafting {
		return nil
	}
	if err := s.d.Store.MoveToIssued(ctx, id.TenantID, packageID); err != nil {
		return err
	}
	return s.append(ctx, id, tenderID, procurement.EntryPackageMoved, procurement.MovedFacts(row, procurement.PackageDrafting, procurement.PackageIssued))
}

// issuer admits a Procurement user, a Tender/BD user or a Tender Admin (§7.5.2 step 1).
func (s *Packages) issuer(ctx context.Context, id identity.Identity) error {
	if id.HasRole(identity.RoleTenderAdmin) {
		return nil
	}
	sys, err := s.d.SysDepts.Resolve(ctx, id.TenantID)
	if err != nil {
		return err
	}
	if !sys.IsProcurement(id) && !sys.IsTenderBD(id) {
		return errcode.New(errcode.RoleInsufficient, "")
	}
	return nil
}

// issuable refuses a Package that is not open, an addendum to a Package not yet issued, and a Package with no offer due
// date (§7.5.2 steps 3 and 4).
func issuable(p procurement.Package, about *uuid.UUID) error {
	if !p.State.Open() || (about != nil && p.State == procurement.PackageDrafting) {
		return errcode.New(errcode.PackageStateInvalid, "").With("state", string(p.State))
	}
	if p.OfferDueAt == nil {
		return errcode.New(errcode.OfferDueDateRequired, "")
	}
	return nil
}
