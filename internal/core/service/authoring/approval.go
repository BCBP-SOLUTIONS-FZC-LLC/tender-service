package authoring

import (
	"context"
	"slices"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
)

var _ portauth.ApprovalHandoff = (*Authoring)(nil)

// Deliverable reads a Deliverable of the Tender for the sealing module.
func (a *Authoring) Deliverable(ctx context.Context, tenantID, tenderID, deliverableID uuid.UUID) (authoring.Deliverable, error) {
	return a.d.Reads.Deliverable(ctx, tenantID, tenderID, deliverableID)
}

func (a *Authoring) LockDeliverable(ctx context.Context, tenantID, tenderID, deliverableID uuid.UUID) (authoring.Deliverable, error) {
	return a.d.Store.LockDeliverable(ctx, tenantID, tenderID, deliverableID)
}

func (a *Authoring) RenderSource(ctx context.Context, tenantID uuid.UUID, d authoring.Deliverable) (portauth.RenderSource, error) {
	return a.renderSource(ctx, tenantID, d)
}

func (a *Authoring) SourceVersions(ctx context.Context, tenantID uuid.UUID, d authoring.Deliverable) ([]uuid.UUID, error) {
	rows, err := a.renderRows(ctx, tenantID, d)
	if err != nil {
		return nil, err
	}
	var ids []uuid.UUID
	for _, r := range renderedSections(d, rows) {
		ids = append(ids, r.version.ID)
	}
	return ids, nil
}

func (a *Authoring) ContentVersions(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]authoring.ContentVersion, error) {
	return a.d.Reads.ContentVersionsByID(ctx, tenantID, ids)
}

// tierThreeSections are the Deliverable's Sections that declare tier 3 and are not abandoned.
func (a *Authoring) tierThreeSections(ctx context.Context, tenantID uuid.UUID, d authoring.Deliverable) ([]authoring.Section, error) {
	all, err := allSections(ctx, a.d.Reads, tenantID, d.ID)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(s authoring.Section) bool {
		return s.State == authoring.SectionAbandoned || !s.Declares(authoring.TierApprove)
	}), nil
}

func (a *Authoring) TwoPersonViolation(ctx context.Context, tenantID uuid.UUID, d authoring.Deliverable, approver uuid.UUID) (bool, error) {
	rule, err := a.d.Reads.TwoPersonRule(ctx, tenantID)
	if err != nil || !rule {
		return false, err
	}
	sections, err := a.tierThreeSections(ctx, tenantID, d)
	if err != nil {
		return false, err
	}
	for _, s := range sections {
		earlier, err := a.d.Reads.EarlierActors(ctx, tenantID, s.ID, authoring.TierApprove)
		if err != nil {
			return false, err
		}
		if slices.Contains(earlier, approver) {
			return true, nil
		}
	}
	return false, nil
}

func (a *Authoring) Approved(ctx context.Context, id identity.Identity, d authoring.Deliverable) ([]uuid.UUID, error) {
	locked, err := a.d.Store.LockDeliverable(ctx, id.TenantID, d.TenderID, d.ID)
	if err != nil {
		return nil, err
	}
	if locked.State != authoring.DeliverableAwaitingApproval {
		return nil, errcode.New(errcode.DeliverableNotAwaitingApproval, "")
	}
	locks, err := a.d.Store.LockSections(ctx, id.TenantID, d.ID)
	if err != nil {
		return nil, err
	}
	if err := a.requireCleanFiles(ctx, id.TenantID, locked, locks...); err != nil {
		return nil, err
	}
	var moved []uuid.UUID
	for _, s := range locks {
		if s.State == authoring.SectionAbandoned || s.Waived() || !s.Declares(authoring.TierApprove) {
			continue
		}
		if err := reviewable(s, authoring.TierApprove); err != nil || s.CurrentContentVersionID == nil {
			return nil, errcode.New(errcode.SectionStateConflict, "")
		}
		o, err := a.insertOutcome(ctx, id, s, *s.CurrentContentVersionID, authoring.TierApprove, true, nil)
		if err != nil {
			return nil, err
		}
		if s, err = a.d.Store.MoveSection(ctx, s, authoring.SectionApproved, authoring.TierApprove); err != nil {
			return nil, err
		}
		if _, err := a.append(ctx, id, d.TenderID, authoring.EntryReviewRecorded, authoring.ReviewedFacts(o, nil, s)); err != nil {
			return nil, err
		}
		moved = append(moved, s.ID)
	}
	_, err = a.moveDeliverable(ctx, id, locked, authoring.DeliverableApproved, authoring.CauseApproved, moved)
	return moved, err
}
