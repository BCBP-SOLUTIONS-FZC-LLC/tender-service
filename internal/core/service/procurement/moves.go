package procurement

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// abandonedStages are the states an abandon ends the Package's live Stages in (§7.5.5 step 5).
var abandonedStages = map[string]string{
	lifecycle.StageSubcontractorProcurement: "abandoned",
	lifecycle.StageVendorBidEvaluation:      lifecycle.StageCancelled,
}

// Abandon stops pursuing a Package (§7.5.5). A repeated key answers the Package before any check.
func (s *Packages) Abandon(ctx context.Context, id identity.Identity, key *write.Key, tenderID, packageID uuid.UUID, version int64) (
	procurement.Package, bool, error,
) {
	if res, done, err := s.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return procurement.Package{}, false, err
		}
		got, err := s.Get(ctx, id, tenderID, res.ID)
		return got, true, err
	}
	if !id.HasRole(identity.RoleTenderAdmin) {
		return procurement.Package{}, false, errcode.New(errcode.RoleInsufficient, "")
	}
	t, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelApprove, true)
	if err != nil {
		return procurement.Package{}, false, err
	}
	if t.State.Closed() {
		return procurement.Package{}, false, errcode.New(errcode.TenderClosed, "")
	}
	cur, err := s.read(ctx, id.TenantID, tenderID, packageID)
	if err != nil {
		return procurement.Package{}, false, err
	}
	if err := abandonable(cur, version); err != nil {
		return procurement.Package{}, false, err
	}
	_, replayed, err := s.d.Writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		row, err := s.lockOpen(ctx, id.TenantID, tenderID, packageID)
		if err != nil {
			return idempotency.Result{}, err
		}
		if err := abandonable(row, version); err != nil {
			return idempotency.Result{}, err
		}
		if err := s.d.Store.Abandon(ctx, id.TenantID, packageID); err != nil {
			return idempotency.Result{}, err
		}
		if err := s.append(ctx, id, tenderID, procurement.EntryPackageAbandoned,
			procurement.AbandonedFacts(row, row.State, procurement.AbandonByUser)); err != nil {
			return idempotency.Result{}, err
		}
		if err := s.d.Invitations.WithdrawOpen(ctx, person(id), id.RequestID, id.TenantID, tenderID, []uuid.UUID{packageID}); err != nil {
			return idempotency.Result{}, err
		}
		if err := s.d.Stages.EndPackageStages(ctx, id, tenderID, packageID, abandonedStages, procurement.CausePackageAbandoned); err != nil {
			return idempotency.Result{}, err
		}
		return idempotency.Result{Status: 200, Type: resultPackage, ID: packageID}, nil
	})
	if err != nil {
		return procurement.Package{}, false, err
	}
	got, err := s.read(ctx, id.TenantID, tenderID, packageID)
	return got, replayed, err
}

// abandonable refuses a Package no longer pursued and a stale version, the state first (§7.5.5 step 2).
func abandonable(p procurement.Package, version int64) error {
	if !p.State.Open() {
		return errcode.New(errcode.PackageStateInvalid, "").With("state", string(p.State))
	}
	if p.RecordVersion != version {
		return staleVersion(p.RecordVersion)
	}
	return nil
}

// lockOpen locks the Tender row, refuses a closed Tender, then locks the Package (§10.2).
func (s *Packages) lockOpen(ctx context.Context, tenantID, tenderID, packageID uuid.UUID) (procurement.Package, error) {
	locked, err := s.d.Tenders.Lock(ctx, tenantID, tenderID)
	if err != nil {
		return procurement.Package{}, err
	}
	if locked.State.Closed() {
		return procurement.Package{}, errcode.New(errcode.TenderClosed, "")
	}
	row, err := s.d.Store.GetForUpdate(ctx, tenantID, tenderID, packageID)
	return row, missing(err)
}

// OnTenderClosed abandons the closed Tender's open Packages and withdraws their open invitations in the closing
// transaction. The Tender's own move ends their Stages (§7.5.10).
func (s *Packages) OnTenderClosed(ctx context.Context, t lifecycle.Tender) error {
	abandoned, err := s.d.Store.AbandonOpenOnClose(ctx, t.TenantID, t.ID)
	if err != nil || len(abandoned) == 0 {
		return err
	}
	actor := evidence.JobActor("tender_closed")
	ids := make([]uuid.UUID, len(abandoned))
	for i, p := range abandoned {
		ids[i] = p.ID
		_, err := s.d.Evidence.Append(ctx, evidence.Draft{
			ID: s.newID(), TenantID: t.TenantID, ChainKey: t.ID, OccurredAt: s.now(), EntryType: procurement.EntryPackageAbandoned,
			Actor: actor, Payload: procurement.AbandonedFacts(p, p.State, procurement.AbandonTenderClosed),
		})
		if err != nil {
			return err
		}
	}
	return s.d.Invitations.WithdrawOpen(ctx, actor, "", t.TenantID, t.ID, ids)
}

func person(id identity.Identity) evidence.Actor {
	return evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}
}
