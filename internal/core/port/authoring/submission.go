package authoring

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
)

// OpenGap names an open gap of a Tender for the sealed record of a Submission.
type OpenGap struct {
	ID         uuid.UUID
	Source     authoring.GapSource
	SubjectKey *string
}

// RegisterItem names a Clarification Register item for the sealed record and the checks of a Submission.
type RegisterItem struct {
	ID    uuid.UUID
	State authoring.ClarificationState
	Round int
}

// SubmissionInputs are what the sealed record reads of the Authoring module: the open gaps and the unresolved
// Register items (§7.4.15 step 13).
type SubmissionInputs struct {
	Gaps  []OpenGap
	Items []RegisterItem
}

// SubmissionHooks is the Authoring side of a Submission record: what its sealed record reads, the Register items it
// names, and the issue of a round (§7.3.21 steps 8 and 9, §7.4.15 steps 12, 13 and 18).
type SubmissionHooks interface {
	SealedInputs(ctx context.Context, tenantID, tenderID uuid.UUID) (SubmissionInputs, error)
	// RegisterItems reads the named Register items of the Tender as the caller sees them; one that is not the Tender's, or
	// a confidential one the caller may not read, is left out (§7.3.21 steps 7 and 9).
	RegisterItems(ctx context.Context, id identity.Identity, tenderID uuid.UUID, ids []uuid.UUID) ([]RegisterItem, error)
	// IssueItems issues the named Drafted company questions in the caller's transaction, naming the record. An item sent
	// after the Tender's clarification deadline, when it has one, is marked late. The holders are the grant holders of a
	// restricted Tender, read before the transaction, that the issue events name (§6.2.3.1).
	IssueItems(ctx context.Context, id identity.Identity, tenderID uuid.UUID, clarificationDeadline *time.Time, restricted bool,
		holders []uuid.UUID, ids []uuid.UUID, r authoring.SubmissionRecord) error
}
