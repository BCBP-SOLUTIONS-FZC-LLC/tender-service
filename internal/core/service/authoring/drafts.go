package authoring

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
)

// DraftView is a draft with its text and the states of its Section and Deliverable.
type DraftView struct {
	authoring.Draft
	Text             string
	SectionState     authoring.SectionState
	DeliverableState authoring.DeliverableState
}

// Draft reads the unsubmitted working text of a Section; only the holder of the prepare step and a Tender Admin may
// read it (§5.2.3.2.5).
func (a *Authoring) Draft(ctx context.Context, id identity.Identity, tenderID, sectionID uuid.UUID) (DraftView, error) {
	tg, err := a.target(ctx, id, tenderID, sectionID, access.LevelEdit)
	if err != nil {
		return DraftView{}, err
	}
	if !id.HasRole(identity.RoleTenderAdmin) {
		if err := a.holder(ctx, id, tg.deliverable, true); err != nil {
			return DraftView{}, err
		}
	}
	d, err := a.d.Store.Draft(ctx, id.TenantID, sectionID)
	if errors.Is(err, authoring.ErrNotFound) {
		return DraftView{}, errcode.New(errcode.DraftNotFound, "")
	}
	if err != nil {
		return DraftView{}, err
	}
	text, err := a.decrypt(ctx, id.TenantID, tableDraft, sectionID, d.Protected)
	return DraftView{Draft: d, Text: text, SectionState: tg.section.State, DeliverableState: tg.deliverable.State}, err
}

// SaveDraft writes the draft row and nothing else: no state moves and no entry is appended (§7.3.3).
func (a *Authoring) SaveDraft(ctx context.Context, id identity.Identity, tenderID, sectionID uuid.UUID, text string, recordVersion int64) (DraftView, error) {
	tg, err := a.target(ctx, id, tenderID, sectionID, access.LevelEdit)
	if err != nil {
		return DraftView{}, err
	}
	if err := open(tg.tender); err != nil {
		return DraftView{}, err
	}
	if id.LevelIn(tg.deliverable.OwningDepartmentID) < identity.LevelPreparator {
		return DraftView{}, errcode.New(errcode.RoleInsufficient, "")
	}
	if err := a.holder(ctx, id, tg.deliverable, true); err != nil {
		return DraftView{}, err
	}
	if err := writable(tg); err != nil {
		return DraftView{}, err
	}
	protected, err := a.d.Crypto.Encrypt(ctx, id.TenantID, tableDraft, sectionID, []byte(text))
	if err != nil {
		return DraftView{}, err
	}
	row := authoring.Draft{TenantID: id.TenantID, SectionID: sectionID, SavedBy: id.UserID, Protected: protected, RecordVersion: recordVersion}
	var saved authoring.Draft
	err = a.d.Tx.RunInTx(ctx, func(ctx context.Context) error {
		if recordVersion == 0 {
			var inserted bool
			saved, inserted, err = a.d.Store.InsertDraft(ctx, row)
			if err == nil && !inserted {
				return a.staleDraft(ctx, id.TenantID, sectionID, "a draft exists")
			}
			return err
		}
		saved, err = a.d.Store.UpdateDraft(ctx, row)
		if errors.Is(err, authoring.ErrNotFound) {
			return a.staleDraft(ctx, id.TenantID, sectionID, "")
		}
		return err
	})
	return DraftView{Draft: saved, Text: text, SectionState: tg.section.State, DeliverableState: tg.deliverable.State}, err
}

// writable refuses a Deliverable past preparation and a Section that is Abandoned or takes a file only
// (§7.3.3 step 4, §7.3.6 steps 3 and 4).
func writable(tg target) error {
	if tg.deliverable.State != authoring.DeliverableNotStarted && tg.deliverable.State != authoring.DeliverableInPreparation {
		return errcode.New(errcode.DeliverableStateConflict, "")
	}
	if tg.section.State == authoring.SectionAbandoned || len(tg.section.Tiers) == 0 {
		return errcode.New(errcode.SectionStateConflict, "")
	}
	return nil
}

// DiscardDraft deletes the draft where its record version matches. It writes no entry (§7.3.4).
func (a *Authoring) DiscardDraft(ctx context.Context, id identity.Identity, tenderID, sectionID uuid.UUID, recordVersion int64) error {
	tg, err := a.target(ctx, id, tenderID, sectionID, access.LevelEdit)
	if err != nil {
		return err
	}
	if err := open(tg.tender); err != nil {
		return err
	}
	if !id.HasRole(identity.RoleTenderAdmin) {
		if id.LevelIn(tg.deliverable.OwningDepartmentID) < identity.LevelPreparator {
			return errcode.New(errcode.RoleInsufficient, "")
		}
		if err := a.holder(ctx, id, tg.deliverable, false); err != nil {
			return err
		}
	}
	if tg.section.State == authoring.SectionAbandoned {
		return errcode.New(errcode.SectionStateConflict, "")
	}
	return a.d.Tx.RunInTx(ctx, func(ctx context.Context) error {
		if _, err := a.d.Store.Draft(ctx, id.TenantID, sectionID); errors.Is(err, authoring.ErrNotFound) {
			return errcode.New(errcode.DraftNotFound, "")
		} else if err != nil {
			return err
		}
		deleted, err := a.d.Store.DeleteDraft(ctx, id.TenantID, sectionID, &recordVersion)
		if err == nil && !deleted {
			return a.staleDraft(ctx, id.TenantID, sectionID, "")
		}
		return err
	})
}

// staleDraft is the conflict of a draft write that matched no row. It names the stored version, 0 where the Section
// holds no draft (§10.3).
func (a *Authoring) staleDraft(ctx context.Context, tenantID, sectionID uuid.UUID, detail string) error {
	now, err := a.d.Store.Draft(ctx, tenantID, sectionID)
	if err != nil && !errors.Is(err, authoring.ErrNotFound) {
		return err
	}
	return errcode.New(errcode.OptimisticLockConflict, detail).With("current_record_version", now.RecordVersion)
}
