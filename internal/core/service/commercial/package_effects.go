package commercial

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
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

func (s *Invitations) appendAs(ctx context.Context, actor evidence.Actor, traceID string, tenantID, tenderID uuid.UUID, facts map[string]any) error {
	_, err := s.d.Evidence.Append(ctx, evidence.Draft{
		ID: s.newID(), TenantID: tenantID, ChainKey: tenderID, OccurredAt: s.now(), EntryType: commercial.EntryInvitationWithdrawn,
		Actor: actor, Payload: facts, TraceID: traceID,
	})
	return err
}
