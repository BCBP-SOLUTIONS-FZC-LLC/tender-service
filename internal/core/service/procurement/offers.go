package procurement

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// PrepareOffer checks the Package and vendor a recorded offer names, and plans the evaluation Stage when the offer is the
// first of a Package that closed without one (§7.5.7). An issued Package is planned for as well, because its close can
// commit before the recording transaction locks it, and no peer call is made inside that transaction (open item B20).
// The step it returns runs in the recording transaction.
func (s *Packages) PrepareOffer(ctx context.Context, id identity.Identity, tenderID, packageID, vendorID uuid.UUID) (
	func(context.Context, time.Time) error, error,
) {
	p, err := s.d.Store.Get(ctx, id.TenantID, tenderID, packageID)
	if err != nil {
		return nil, missing(err)
	}
	if err := s.d.Invitations.CheckVendor(ctx, id.TenantID, vendorID); err != nil {
		return nil, err
	}
	plan, err := s.offerPlan(ctx, id, p)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, receivedAt time.Time) error {
		return s.applyOffer(ctx, id, tenderID, packageID, vendorID, plan, receivedAt)
	}, nil
}

func (s *Packages) offerPlan(ctx context.Context, id identity.Identity, p procurement.Package) (*portlc.ServicePlan, error) {
	if p.State != procurement.PackageOffersReceived && p.State != procurement.PackageIssued {
		return nil, nil
	}
	live, err := s.d.Store.HasLiveStage(ctx, id.TenantID, p.ID, lifecycle.StageVendorBidEvaluation)
	if err != nil || live {
		return nil, err
	}
	start := portlc.ServiceStart{StageType: lifecycle.StageVendorBidEvaluation, PackageID: &p.ID, Cause: procurement.CauseOfferArrived}
	t, err := s.d.Tenders.Load(ctx, id, p.TenderID, access.LevelEdit, false)
	var plan portlc.ServicePlan
	if err == nil {
		plan, err = s.d.Stages.PlanService(ctx, id, t, start)
	}
	if err != nil && p.State == procurement.PackageIssued {
		// The offer is recorded whatever the planning answers; if the close beat it, the fault record lets a Tender
		// Admin start the Stage by replay (§7.5.7).
		return &portlc.ServicePlan{Start: start, Fault: faultName(err)}, nil
	}
	if err != nil {
		return nil, err
	}
	return &plan, nil
}

func faultName(err error) string {
	if e, ok := errcode.As(err); ok {
		return e.Code.Name()
	}
	return errcode.InternalError.Name()
}

func (s *Packages) applyOffer(ctx context.Context, id identity.Identity, tenderID, packageID, vendorID uuid.UUID, plan *portlc.ServicePlan,
	receivedAt time.Time,
) error {
	row, err := s.d.Store.GetForUpdate(ctx, id.TenantID, tenderID, packageID)
	if errors.Is(err, procurement.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	switch row.State {
	case procurement.PackageIssued, procurement.PackageOffersReceived, procurement.PackageUnderEvaluation:
	case procurement.PackageDrafting, procurement.PackageSelected, procurement.PackageAbandoned:
		return nil
	}
	// The lock read decides: a close that committed since the checks left the Package offers_received with no Stage, and
	// this offer, now late, starts the evaluation the close did not (§7.5.7, open item B20).
	moved, err := s.d.Invitations.OfferArrived(ctx, person(id), id.RequestID, id.TenantID, tenderID, packageID, vendorID, receivedAt)
	if err != nil || !moved || row.State != procurement.PackageOffersReceived || plan == nil {
		return err
	}
	live, err := s.d.Store.HasLiveStage(ctx, id.TenantID, packageID, lifecycle.StageVendorBidEvaluation)
	if err != nil || live {
		return err
	}
	if err := s.d.Stages.InsertService(ctx, id, tenderID, s.newID(), *plan); err != nil {
		return err
	}
	if plan.Fault != "" {
		return nil
	}
	if err := s.d.Store.MoveToEvaluation(ctx, id.TenantID, packageID); err != nil {
		return err
	}
	return s.append(ctx, id, tenderID, procurement.EntryPackageMoved,
		procurement.MovedFacts(row, procurement.PackageOffersReceived, procurement.PackageUnderEvaluation))
}
