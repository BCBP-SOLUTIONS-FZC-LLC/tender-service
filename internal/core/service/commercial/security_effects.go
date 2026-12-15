package commercial

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
)

var _ portcomm.SecurityEffects = (*Securities)(nil)

// RequestBidBondExtensions asks Finance to extend the bid bonds an accepted validity extension leaves uncovered. A bond's
// own validity end stays until the issuer's amendment is filed (LLD §7.6.5 steps 2 and 4).
func (s *Securities) RequestBidBondExtensions(ctx context.Context, actor evidence.Actor, traceID string, tenantID, tenderID uuid.UUID,
	offerValidUntil time.Time,
) error {
	moved, err := s.d.Store.RequestBidBondExtensions(ctx, tenantID, tenderID, offerValidUntil.UTC().Format(time.DateOnly))
	if err != nil {
		return err
	}
	for _, m := range moved {
		bond := commercial.Security{ID: m.ID, Kind: commercial.SecurityBidBond}
		facts := commercial.SecurityMovedFacts(bond, m.From, commercial.SecurityExtensionRequested)
		if err := s.appendAs(ctx, actor, traceID, tenantID, tenderID, commercial.EntrySecurityRecordMoved, facts); err != nil {
			return err
		}
	}
	return nil
}

// AwardSecurities makes the post-award records of a letter of award and marks the bid bonds for release (LLD §7.6.6
// steps 2 to 4). The caller makes it once per Tender.
func (s *Securities) AwardSecurities(ctx context.Context, actor evidence.Actor, traceID string, tenantID, tenderID uuid.UUID, awardedOn string,
	requirements []documents.PostAwardRequirement,
) error {
	records := make([]commercial.Security, len(requirements))
	for i, r := range requirements {
		rec, err := s.postAward(tenantID, tenderID, awardedOn, r)
		if err != nil {
			return err
		}
		records[i] = rec
	}
	for _, rec := range records {
		if err := s.d.Store.InsertSecurity(ctx, rec); err != nil {
			return err
		}
		facts := commercial.SecurityMovedFacts(rec, "", commercial.SecurityRequested)
		if err := s.appendAs(ctx, actor, traceID, tenantID, tenderID, commercial.EntrySecurityRecordMoved, facts); err != nil {
			return err
		}
	}
	return s.d.Store.MarkBidBondsReleaseDue(ctx, tenantID, tenderID)
}

// OnTenderClosed cancels the requested records of a Tender that was rejected, declined, lost, lapsed or withdrawn, and
// marks the bid bonds of a lost, lapsed or withdrawn Tender for release (§7.6.15 rules 1 to 4). A Contracted Tender
// keeps its requested records, because the post-award instruments are still due.
func (s *Securities) OnTenderClosed(ctx context.Context, t lifecycle.Tender) error {
	if !slices.Contains([]lifecycle.State{lifecycle.StateRejected, lifecycle.StateDeclined, lifecycle.StateLost, lifecycle.StateLapsed, lifecycle.StateWithdrawn}, t.State) {
		return nil
	}
	cancelled, err := s.d.Store.CancelRequestedOnClose(ctx, t.TenantID, t.ID)
	if err != nil {
		return err
	}
	slices.SortFunc(cancelled, func(a, b commercial.Security) int { return bytes.Compare(a.ID[:], b.ID[:]) })
	actor := evidence.JobActor("tender_closed")
	for _, rec := range cancelled {
		if err := s.appendAs(ctx, actor, "", t.TenantID, t.ID, commercial.EntrySecurityCancelled, commercial.SecurityCancelledFacts(rec)); err != nil {
			return err
		}
	}
	if t.State == lifecycle.StateRejected || t.State == lifecycle.StateDeclined {
		return nil
	}
	return s.d.Store.MarkBidBondsReleaseDue(ctx, t.TenantID, t.ID)
}

// postAward is the requested record of one requirement, due the stated days after the award date.
func (s *Securities) postAward(tenantID, tenderID uuid.UUID, awardedOn string, r documents.PostAwardRequirement) (commercial.Security, error) {
	kind := commercial.SecurityKind(r.Kind)
	if !kind.Valid() || kind == commercial.SecurityBidBond {
		return commercial.Security{}, fmt.Errorf("commercial: %q is no post-award security kind", r.Kind)
	}
	rec := commercial.Security{
		ID: s.newID(), TenantID: tenantID, TenderID: tenderID, Kind: kind, Status: commercial.SecurityRequested,
		Amount: r.Amount, Currency: r.Currency, RequiredUntil: r.RequiredUntil,
	}
	if bad := rec.CheckAmount(); len(bad) > 0 {
		return commercial.Security{}, fmt.Errorf("commercial: post-award requirement %s: %s %s", r.Kind, bad[0].Field, bad[0].Message)
	}
	awarded, err := time.Parse(time.DateOnly, awardedOn)
	if err != nil {
		return commercial.Security{}, fmt.Errorf("commercial: award date: %w", err)
	}
	if r.DueDays != nil {
		due := awarded.AddDate(0, 0, *r.DueDays).Format(time.DateOnly)
		rec.DueOn = &due
	}
	return rec, nil
}
