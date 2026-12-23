package procurement

import (
	"context"
	"errors"
	"slices"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	portproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/procurement"
)

// packagesPerTender is the per-Tender Package limit, so one page reads every drafting Package.
const packagesPerTender = 250

// PlanPackageStages runs the reads of a service Stage start for the package list approval, before anything is
// sealed (§7.4.13 step 9, §7.1.22 steps 2 to 5). The Packages are read in the approval's transaction, so the plan
// names none and reads the per-package binding. The approval has checked the caller's standing, and the approval
// reconciler has no caller, so the Tender is read in a tenant transaction of its own.
func (s *Packages) PlanPackageStages(ctx context.Context, id identity.Identity, tenderID uuid.UUID) (any, error) {
	var t lifecycle.Tender
	err := s.d.Tx.RunInTenantTx(ctx, id.TenantID, func(ctx context.Context) error {
		var err error
		t, err = s.d.Tenders.Lock(ctx, id.TenantID, tenderID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.d.Stages.PlanService(ctx, id, t, portlc.ServiceStart{
		StageType: lifecycle.StageSubcontractorProcurement, Cause: procurement.CausePackageListApproved, PerPackage: true,
	})
}

// StartPackageStages inserts one subcontractor_procurement Stage for every drafting Package in the approval's
// transaction, after the Tender lock (§7.4.13 step 32). With no drafting Package a configuration fault still records
// one failure, naming no Package.
func (s *Packages) StartPackageStages(ctx context.Context, id identity.Identity, tenderID uuid.UUID, plan any) error {
	p, ok := plan.(portlc.ServicePlan)
	if !ok {
		return errcode.New(errcode.InternalError, "a package list plan of another kind")
	}
	drafting := procurement.PackageDrafting
	pkgs, err := s.d.Store.List(ctx, id.TenantID, tenderID, portproc.PackageFilter{State: &drafting, Limit: packagesPerTender})
	if err != nil {
		return err
	}
	if len(pkgs) == 0 && p.Fault != "" {
		return s.d.Stages.InsertService(ctx, id, tenderID, s.newID(), p)
	}
	for _, pkg := range pkgs {
		// A reopened list is approved again, and a Package keeps the Stage it already has (§7.5.4 step 8).
		live, err := s.d.Store.HasLiveStage(ctx, id.TenantID, pkg.ID, p.Start.StageType)
		if err != nil {
			return err
		}
		if live {
			continue
		}
		one := p
		one.Start.PackageID = &pkg.ID
		if err := s.d.Stages.InsertService(ctx, id, tenderID, s.newID(), one); err != nil {
			return err
		}
	}
	return nil
}

// TakeStage admits the Package of a replayed service Stage start: an evaluation needs a Package in offers_received and
// a package workflow a drafting one, each with no live Stage of the type. A Stage of another type needs a Package
// neither selected nor abandoned (§7.1.30 step 4, §7.5.7 step 6).
func (s *Packages) TakeStage(ctx context.Context, id identity.Identity, tenderID, packageID uuid.UUID, stageType string, starts bool) error {
	row, err := s.d.Store.GetForUpdate(ctx, id.TenantID, tenderID, packageID)
	if errors.Is(err, procurement.ErrNotFound) {
		return errcode.New(errcode.PackageStateInvalid, "")
	}
	if err != nil {
		return err
	}
	takes, alone := row.State != procurement.PackageAbandoned && row.State != procurement.PackageSelected, false
	switch stageType {
	case lifecycle.StageVendorBidEvaluation:
		takes, alone = row.State == procurement.PackageOffersReceived, true
	case lifecycle.StageSubcontractorProcurement:
		takes, alone = row.State == procurement.PackageDrafting, true
	}
	if takes && alone {
		live, err := s.d.Store.HasLiveStage(ctx, id.TenantID, packageID, stageType)
		if err != nil {
			return err
		}
		takes = !live
	}
	if !takes {
		return errcode.New(errcode.PackageStateInvalid, "")
	}
	if starts && stageType == lifecycle.StageVendorBidEvaluation {
		return s.toEvaluation(ctx, person(id), id.RequestID, row)
	}
	return nil
}

// toEvaluation moves a Package in offers_received to under_evaluation, with its entry, in the transaction that inserts
// its evaluation Stage (§7.5.3 step 8, §7.5.7 step 6).
func (s *Packages) toEvaluation(ctx context.Context, actor evidence.Actor, traceID string, p procurement.Package) error {
	if err := s.d.Store.MoveToEvaluation(ctx, p.TenantID, p.ID); err != nil {
		return err
	}
	_, err := s.d.Evidence.Append(ctx, evidence.Draft{
		ID: s.newID(), TenantID: p.TenantID, ChainKey: p.TenderID, OccurredAt: s.now(), EntryType: procurement.EntryPackageMoved,
		Actor: actor, Payload: procurement.MovedFacts(p, procurement.PackageOffersReceived, procurement.PackageUnderEvaluation),
		TraceID: traceID,
	})
	return err
}

// AnyPackageOpen reports whether a Package of the Tender is neither selected nor abandoned (§7.1.25 item 5).
func (s *Packages) AnyPackageOpen(ctx context.Context, tenantID, tenderID uuid.UUID) (bool, error) {
	pkgs, err := s.d.Store.List(ctx, tenantID, tenderID, portproc.PackageFilter{Limit: packagesPerTender})
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(pkgs, func(p procurement.Package) bool { return p.State.Open() }), nil
}
