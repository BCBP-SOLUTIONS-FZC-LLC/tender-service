package commercial

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	portproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/procurement"
)

var _ portproc.InvitationEffects = (*Invitations)(nil)

// WithdrawOpen withdraws the open invitations of abandoned Packages (§7.5.5 step 4, §7.5.10 step 2).
func (s *Invitations) WithdrawOpen(ctx context.Context, actor evidence.Actor, traceID string, tenantID, tenderID uuid.UUID,
	packageIDs []uuid.UUID,
) error {
	if len(packageIDs) == 0 {
		return nil
	}
	withdrawn, err := s.d.Store.WithdrawOpenInvitations(ctx, tenantID, packageIDs)
	if err != nil {
		return err
	}
	for _, inv := range withdrawn {
		if err := s.appendAs(ctx, actor, traceID, tenantID, tenderID, commercial.WithdrawnFacts(inv, commercial.WithdrawnPackageAbandoned)); err != nil {
			return err
		}
	}
	return nil
}

// WithdrawSelected withdraws the selection that falls away on a re-tender (§7.5.4 step 6). A round with no live
// selection withdraws nothing.
func (s *Invitations) WithdrawSelected(ctx context.Context, actor evidence.Actor, traceID string, tenantID, tenderID, packageID uuid.UUID,
	round int, reason string,
) error {
	inv, err := s.d.Store.WithdrawSelectedInvitation(ctx, tenantID, packageID, round, reason)
	if errors.Is(err, commercial.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.appendAs(ctx, actor, traceID, tenantID, tenderID, commercial.WithdrawnFacts(inv, reason))
}

// IssueVendors checks the invitations an issue names and answers their vendors, in order (§7.4.15 step 10).
func (s *Invitations) IssueVendors(ctx context.Context, tenantID, tenderID, packageID uuid.UUID, round int, ids []uuid.UUID) ([]uuid.UUID, error) {
	return s.vendorsOf(ctx, tenantID, tenderID, packageID, ids, "names an invitation that is not invited or acknowledged in the current round",
		func(inv commercial.Invitation) bool {
			return inv.Round == round && (inv.Status == commercial.InvitationInvited || inv.Status == commercial.InvitationAcknowledged)
		})
}

// RecordVendors answers the vendors of the invitations a corrected vendor_package record names (§7.4.16 step 4).
func (s *Invitations) RecordVendors(ctx context.Context, tenantID, tenderID, packageID uuid.UUID, ids []uuid.UUID) ([]uuid.UUID, error) {
	return s.vendorsOf(ctx, tenantID, tenderID, packageID, ids, "names an invitation that is not of the record's Package",
		func(commercial.Invitation) bool { return true })
}

func (s *Invitations) vendorsOf(ctx context.Context, tenantID, tenderID, packageID uuid.UUID, ids []uuid.UUID, refusal string,
	admits func(commercial.Invitation) bool,
) ([]uuid.UUID, error) {
	vendors := make([]uuid.UUID, len(ids))
	for i, id := range ids {
		inv, err := s.d.Store.GetInvitation(ctx, tenantID, tenderID, packageID, id)
		if errors.Is(err, commercial.ErrNotFound) || (err == nil && !admits(inv)) {
			return nil, errcode.New(errcode.SubmissionReferenceInvalid, "").WithFields(errcode.FieldError{Field: "invitation_ids", Message: refusal})
		}
		if err != nil {
			return nil, err
		}
		vendors[i] = inv.VendorID
	}
	return vendors, nil
}

// MarkIssued sets the issuing record on the invitations a first issue reaches (§7.4.15 step 19).
func (s *Invitations) MarkIssued(ctx context.Context, tenantID, packageID uuid.UUID, round int, ids []uuid.UUID, submissionID uuid.UUID) error {
	return s.d.Store.SetInvitationsIssued(ctx, tenantID, packageID, round, ids, submissionID)
}

func (s *Invitations) CloseRound(ctx context.Context, actor evidence.Actor, tenantID, tenderID, packageID uuid.UUID, round int) error {
	closed, err := s.d.Store.SetRoundNoResponse(ctx, tenantID, packageID, round)
	if err != nil {
		return err
	}
	for _, inv := range closed {
		_, err := s.d.Evidence.Append(ctx, evidence.Draft{
			ID: s.newID(), TenantID: tenantID, ChainKey: tenderID, OccurredAt: s.now(), EntryType: commercial.EntryInvitationMoved,
			Actor: actor, Payload: commercial.MovedFacts(inv, inv.Status, commercial.InvitationNoResponse),
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Invitations) RoundOffers(ctx context.Context, tenantID, packageID uuid.UUID, round int) (int, error) {
	return s.d.Store.CountRoundOffers(ctx, tenantID, packageID, round)
}

func (s *Invitations) CheckVendor(ctx context.Context, tenantID, vendorID uuid.UUID) error {
	_, err := s.d.Store.Vendor(ctx, tenantID, vendorID)
	if errors.Is(err, commercial.ErrNotFound) {
		return errcode.New(errcode.VendorNotFound, "")
	}
	return err
}

// OfferArrived moves the invitation a recorded vendor offer answers (§7.5.7 step 2).
func (s *Invitations) OfferArrived(ctx context.Context, actor evidence.Actor, traceID string, tenantID, tenderID, packageID, vendorID uuid.UUID,
	at time.Time,
) (bool, error) {
	inv, from, err := s.d.Store.MarkOfferArrived(ctx, tenantID, packageID, vendorID, at)
	if errors.Is(err, commercial.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_, err = s.d.Evidence.Append(ctx, evidence.Draft{
		ID: s.newID(), TenantID: tenantID, ChainKey: tenderID, OccurredAt: s.now(), EntryType: commercial.EntryInvitationMoved,
		Actor: actor, Payload: commercial.MovedFacts(inv, from, inv.Status), TraceID: traceID,
	})
	return err == nil, err
}

// CheckSelectable checks the invitation a vendor_selection decision names (§7.4.2 step 11).
func (s *Invitations) CheckSelectable(ctx context.Context, tenantID, tenderID, packageID uuid.UUID, round int, invitationID uuid.UUID) error {
	inv, err := s.d.Store.GetInvitation(ctx, tenantID, tenderID, packageID, invitationID)
	if errors.Is(err, commercial.ErrNotFound) || (err == nil && (inv.Round != round ||
		(inv.Status != commercial.InvitationOfferReceived && inv.Status != commercial.InvitationLate))) {
		return errcode.New(errcode.DecisionReferenceInvalid, "the invitation holds no offer of the Package's current round")
	}
	if err != nil {
		return err
	}
	if inv.OfferAmount == nil {
		return errcode.New(errcode.SelectedOfferMissing, "")
	}
	return nil
}

// Select sets the selection time of the invitation a sealed vendor_selection decision names (§7.4.5).
func (s *Invitations) Select(ctx context.Context, tenantID, packageID uuid.UUID, round int, invitationID uuid.UUID, at time.Time) error {
	err := s.d.Store.SelectInvitation(ctx, tenantID, packageID, round, invitationID, at)
	if errors.Is(err, commercial.ErrNotFound) {
		return errcode.New(errcode.SelectedOfferMissing, "the invitation can no longer be selected")
	}
	return err
}

func (s *Invitations) appendAs(ctx context.Context, actor evidence.Actor, traceID string, tenantID, tenderID uuid.UUID, facts map[string]any) error {
	_, err := s.d.Evidence.Append(ctx, evidence.Draft{
		ID: s.newID(), TenantID: tenantID, ChainKey: tenderID, OccurredAt: s.now(), EntryType: commercial.EntryInvitationWithdrawn,
		Actor: actor, Payload: facts, TraceID: traceID,
	})
	return err
}
