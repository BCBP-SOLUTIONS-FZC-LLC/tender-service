package lifecycle

import (
	"context"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

var _ portlc.SubmissionMoves = (*Tenders)(nil)

// Cause and event of the moves a Submission record makes (§6.2.1.23).
const (
	causeSubmission = "submission"
	eventSubmitted  = "TenderSubmitted"

	submissionMainOffer    = "main_offer"
	submissionRevisedOffer = "revised_offer"
	submissionEOI          = "expression_of_interest"
	submissionPrequal      = "prequalification"
)

// ApplySubmission makes the Tender and Stage moves of a Submission record (§7.4.15 steps 16 and 17). A main offer moves
// the Tender Active to Submitted and the bid_preparation Stage to submitted, when the record completes the submission;
// an expression of interest moves its Stage to responded and a prequalification its Stage to submitted. Any other kind
// moves nothing.
func (s *Tenders) ApplySubmission(ctx context.Context, id identity.Identity, cur lifecycle.Tender, m portlc.SubmissionMove) error {
	facts := map[string]any{"submission_id": m.SubmissionID, "submission_kind": m.Kind}
	switch m.Kind {
	case submissionMainOffer, submissionRevisedOffer:
		if !m.MoveTender {
			return nil
		}
		after, err := s.store.Move(ctx, id.TenantID, cur.ID, cur.State, lifecycle.StateSubmitted)
		if err != nil {
			return err
		}
		if err := s.decisionMoved(ctx, id, cur, after, causeSubmission, facts, eventSubmitted,
			map[string]any{"submission_id": m.SubmissionID, "submission_kind": m.Kind}); err != nil {
			return err
		}
		return s.moveLiveStageSubmission(ctx, id, cur, "bid_preparation", "submitted", facts)
	case submissionEOI:
		return s.moveLiveStageSubmission(ctx, id, cur, "expression_of_interest", "responded", facts)
	case submissionPrequal:
		return s.moveLiveStageSubmission(ctx, id, cur, "prequalification", "submitted", facts)
	}
	return nil
}

// moveLiveStageSubmission moves the live Stage of the type out of in_progress, with the cause of a Submission record.
func (s *Tenders) moveLiveStageSubmission(ctx context.Context, id identity.Identity, cur lifecycle.Tender, stageType, to string,
	facts map[string]any,
) error {
	return s.moveStageWithCause(ctx, id, cur, stageType, []string{"in_progress"}, to, causeSubmission, facts)
}
