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

// SealedInputs reads the open gaps and the unresolved Register items of the Tender, for the sealed record of a Submission
// (§7.4.15 step 13). Work of an abandoned Deliverable or Package is not part of it (§2.11.1, §2.11.2).
func (a *Authoring) SealedInputs(ctx context.Context, tenantID, tenderID uuid.UUID) (portauth.SubmissionInputs, error) {
	gaps, err := a.d.Store.SubmissionGaps(ctx, tenantID, tenderID)
	if err != nil {
		return portauth.SubmissionInputs{}, err
	}
	items, err := a.d.Store.SubmissionItems(ctx, tenantID, tenderID)
	return portauth.SubmissionInputs{Gaps: gaps, Items: items}, err
}

// RegisterItems reads the named Register items of the Tender; an item that is not the Tender's is left out.
func (a *Authoring) RegisterItems(ctx context.Context, id identity.Identity, tenderID uuid.UUID, ids []uuid.UUID) ([]portauth.RegisterItem, error) {
	out := make([]portauth.RegisterItem, 0, len(ids))
	var insider *bool
	for _, itemID := range ids {
		c, err := a.d.Store.Clarification(ctx, id.TenantID, tenderID, itemID)
		if errors.Is(err, authoring.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if c.Confidential {
			if insider == nil {
				in, err := a.insider(ctx, id, tenderID)
				if err != nil {
					return nil, err
				}
				insider = &in
			}
			if !*insider {
				continue
			}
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
