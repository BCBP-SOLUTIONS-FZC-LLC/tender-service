package authoring

import (
	"context"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

const membershipConsumer = "consumer:membership"

// Assign sets or clears a Deliverable's owner and due date (§7.3.32). The owner is checked before the transaction, and
// only when the edit names a new one.
func (a *Authoring) Assign(ctx context.Context, id identity.Identity, tenderID, deliverableID uuid.UUID, edit authoring.Assignment) (authoring.Deliverable, error) {
	t, err := a.d.Tenders.Load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return authoring.Deliverable{}, err
	}
	d, err := a.deliverable(ctx, id.TenantID, tenderID, deliverableID)
	if err != nil {
		return authoring.Deliverable{}, err
	}
	if !id.HasRole(identity.RoleTenderAdmin) && id.LevelIn(d.OwningDepartmentID) < identity.LevelReviewer {
		return authoring.Deliverable{}, errcode.New(errcode.RoleInsufficient, "")
	}
	if err := assignable(t, d, edit); err != nil {
		return authoring.Deliverable{}, err
	}
	if owner := edit.Apply(d).OwnerUserID; owner != nil && !sameID(owner, d.OwnerUserID) {
		if err := a.checkOwner(ctx, t, d, *owner); err != nil {
			return authoring.Deliverable{}, err
		}
	}
	var out authoring.Deliverable
	_, _, err = a.d.Writes.Local(ctx, id.TenantID, nil, func(ctx context.Context) (idempotency.Result, error) {
		t, err := a.d.Tenders.Lock(ctx, id.TenantID, tenderID)
		if err != nil {
			return idempotency.Result{}, err
		}
		locked, err := a.d.Store.LockDeliverable(ctx, id.TenantID, tenderID, deliverableID)
		if err != nil {
			return idempotency.Result{}, err
		}
		if err := assignable(t, locked, edit); err != nil {
			return idempotency.Result{}, err
		}
		next := edit.Apply(locked)
		if sameID(next.OwnerUserID, locked.OwnerUserID) && sameTime(next.DueAt, locked.DueAt) {
			out = locked
			return idempotency.Result{}, nil
		}
		if out, err = a.d.Store.Assign(ctx, next); err != nil {
			return idempotency.Result{}, err
		}
		return idempotency.Result{}, a.assigned(ctx, id, out, locked.OwnerUserID, authoring.CauseEdited)
	})
	return out, err
}

func assignable(t lifecycle.Tender, d authoring.Deliverable, edit authoring.Assignment) error {
	if err := open(t); err != nil {
		return err
	}
	if d.RecordVersion != edit.RecordVersion {
		return errcode.New(errcode.OptimisticLockConflict, "").With("current_record_version", d.RecordVersion)
	}
	if d.State == authoring.DeliverableAbandoned {
		return errcode.New(errcode.DeliverableAbandoned, "")
	}
	return nil
}

// checkOwner admits an active member of a working department of the Tender, who on a restricted Tender also holds a
// grant. The owning department is asked first, since most owners belong to it.
func (a *Authoring) checkOwner(ctx context.Context, t lifecycle.Tender, d authoring.Deliverable, owner uuid.UUID) error {
	working, err := a.d.Tenders.WorkingDepartments(ctx, t.TenantID, t.ID)
	if err != nil {
		return err
	}
	others := slices.DeleteFunc(slices.Clone(working), func(id uuid.UUID) bool { return id == d.OwningDepartmentID })
	member, err := a.d.Memberships.InAny(ctx, t.TenantID, owner, append([]uuid.UUID{d.OwningDepartmentID}, others...))
	if err != nil {
		return err
	}
	if !member {
		return errcode.New(errcode.DeliverableOwnerIneligible, "the person is no active member of a working department of the Tender")
	}
	if !t.Restricted {
		return nil
	}
	grant, err := a.d.Grants.Check(ctx, t.TenantID, t.ID, owner, true)
	if err != nil {
		return err
	}
	if !grant.Allows(access.LevelView, a.now()) {
		return errcode.New(errcode.DeliverableOwnerIneligible, "the person holds no grant on the restricted Tender")
	}
	return nil
}

// clearOwner takes a removed member off the Deliverables of every Tender that is not closed. A closed Tender keeps the
// person as its record.
func (a *Authoring) clearOwner(ctx context.Context, tenantID, userID uuid.UUID) error {
	tenders, err := a.d.Store.OpenTendersOwnedIn(ctx, tenantID, userID)
	if err != nil {
		return err
	}
	for _, tenderID := range tenders {
		t, err := a.d.Tenders.Lock(ctx, tenantID, tenderID)
		if err != nil {
			return err
		}
		if open(t) != nil {
			continue
		}
		cleared, err := a.d.Store.ClearOwner(ctx, tenantID, tenderID, userID)
		if err != nil {
			return err
		}
		for _, d := range cleared {
			if err := a.assigned(ctx, systemIdentity(tenantID, membershipConsumer), d, &userID, authoring.CauseMembershipRevoked); err != nil {
				return err
			}
		}
	}
	return nil
}

func (a *Authoring) assigned(ctx context.Context, id identity.Identity, after authoring.Deliverable, from *uuid.UUID, cause string) error {
	seq, err := a.append(ctx, id, after.TenderID, authoring.EntryAssigned, authoring.AssignedFacts(after, from, cause))
	if err != nil {
		return err
	}
	return a.enqueue(ctx, id.TenantID, after.TenderID, authoring.EventDeliverableChanged, authoring.ChangedEvent(after, seq, a.now()))
}

func sameID(a, b *uuid.UUID) bool {
	return a == b || (a != nil && b != nil && *a == *b)
}

func sameTime(a, b *time.Time) bool {
	return a == b || (a != nil && b != nil && a.Equal(*b))
}
