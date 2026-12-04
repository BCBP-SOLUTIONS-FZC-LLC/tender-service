package authoring

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
)

// raiseGap inserts an open gap unless one is open for the same source, subject and Section, appends GapOpened and
// enqueues TenderGapRaised, inside the caller's transaction (§7.3.20 steps 1 to 3).
func (a *Authoring) raiseGap(ctx context.Context, id identity.Identity, tenderID uuid.UUID, deliverableID *uuid.UUID, g authoring.NewGap) error {
	_, err := a.d.Store.OpenGap(ctx, id.TenantID, tenderID, g.Source, g.SubjectKey, g.SectionID)
	if err == nil || !errors.Is(err, authoring.ErrNotFound) {
		return err
	}
	row, err := a.d.Store.InsertGap(ctx, authoring.Gap{
		ID: a.newID(), TenantID: id.TenantID, TenderID: tenderID, Source: g.Source, SubjectKey: g.SubjectKey, SectionID: g.SectionID,
		Protected: g.Protected,
	})
	if err != nil {
		return err
	}
	if _, err := a.append(ctx, id, tenderID, authoring.EntryGapOpened, map[string]any{
		"gap_id": row.ID, "source": string(row.Source), "subject_key": authoring.OptString(row.SubjectKey), "section_id": optID(row.SectionID),
	}); err != nil {
		return err
	}
	return a.enqueue(ctx, id.TenantID, tenderID, authoring.EventGapRaised, map[string]any{
		"tender_id": tenderID, "gap_id": row.ID, "source": string(row.Source), "subject_key": row.SubjectKey,
		"section_id": optID(row.SectionID), "deliverable_id": optID(deliverableID), "occurred_at": a.at(),
	})
}

// closeReExtracted closes a gap whose term is now present, with no closing person (§7.3.20 step 11).
func (a *Authoring) closeReExtracted(ctx context.Context, id identity.Identity, g authoring.Gap) error {
	closed, err := a.d.Store.CloseGap(ctx, g, authoring.ResolutionReExtracted, nil, nil)
	if err != nil {
		return err
	}
	if _, err := a.append(ctx, id, g.TenderID, authoring.EntryGapClosed, map[string]any{
		"gap_id": closed.ID, "resolution": string(authoring.ResolutionReExtracted), "closed_by": nil,
	}); err != nil {
		return err
	}
	return a.enqueue(ctx, id.TenantID, g.TenderID, authoring.EventGapResolved, map[string]any{
		"tender_id": g.TenderID, "gap_id": closed.ID, "source": string(closed.Source), "subject_key": closed.SubjectKey,
		"section_id": optID(closed.SectionID), "resolution": string(authoring.ResolutionReExtracted), "closed_by": nil,
		"occurred_at": a.at(),
	})
}

func optID(id *uuid.UUID) any {
	if id == nil {
		return nil
	}
	return id.String()
}
