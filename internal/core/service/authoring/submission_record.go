package authoring

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
)

var _ portauth.SubmissionHooks = (*Authoring)(nil)

// submissionPage is the page size of the reads that gather every open gap and item of a Tender.
const submissionPage = 200

// SealedInputs reads the open gaps and the unresolved Register items of the Tender, for the sealed record of a Submission
// (§7.4.15 step 13).
func (a *Authoring) SealedInputs(ctx context.Context, tenantID, tenderID uuid.UUID) (portauth.SubmissionInputs, error) {
	var out portauth.SubmissionInputs
	for after := uuid.Nil; ; {
		page, err := a.d.Store.Gaps(ctx, tenantID, tenderID, portauth.GapFilter{OpenOnly: true, After: after, Limit: submissionPage})
		if err != nil {
			return out, err
		}
		for _, g := range page {
			out.Gaps = append(out.Gaps, portauth.OpenGap{ID: g.ID, Source: g.Source, SubjectKey: g.SubjectKey})
		}
		if len(page) < submissionPage {
			break
		}
		after = page[len(page)-1].ID
	}
	for after := uuid.Nil; ; {
		page, err := a.d.Store.Clarifications(ctx, tenantID, tenderID, portauth.ClarificationFilter{OpenOnly: true, After: after, Limit: submissionPage})
		if err != nil {
			return out, err
		}
		for _, c := range page {
			out.Items = append(out.Items, portauth.RegisterItem{ID: c.ID, State: c.State, Round: c.Round})
		}
		if len(page) < submissionPage {
			return out, nil
		}
		after = page[len(page)-1].ID
	}
}

// RegisterItems reads the named Register items of the Tender; an item that is not the Tender's is left out.
func (a *Authoring) RegisterItems(ctx context.Context, tenantID, tenderID uuid.UUID, ids []uuid.UUID) ([]portauth.RegisterItem, error) {
	out := make([]portauth.RegisterItem, 0, len(ids))
	for _, id := range ids {
		c, err := a.d.Store.Clarification(ctx, tenantID, tenderID, id)
		if errors.Is(err, authoring.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, portauth.RegisterItem{ID: c.ID, State: c.State, Round: c.Round})
	}
	return out, nil
}

// IssueItems issues the named Drafted company questions in the caller's transaction, naming the Submission record that
// issues them (§7.4.15 step 18).
func (a *Authoring) IssueItems(ctx context.Context, id identity.Identity, tenderID uuid.UUID, clarificationDeadline *time.Time, restricted bool,
	holders []uuid.UUID, ids []uuid.UUID, r authoring.SubmissionRecord,
) error {
	t := lifecycle.Tender{ID: tenderID, TenantID: id.TenantID, ClarificationDeadline: clarificationDeadline, Restricted: restricted}
	for _, itemID := range ids {
		c, err := a.d.Store.Clarification(ctx, id.TenantID, t.ID, itemID)
		if err != nil {
			return err
		}
		if _, err := a.IssueItem(ctx, id, t, holders, c, r); err != nil {
			return err
		}
	}
	return nil
}
