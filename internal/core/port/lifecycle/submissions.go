package lifecycle

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

// SubmissionMove names a Submission record whose Tender and Stage moves the lifecycle module applies (§7.4.15 steps 16
// and 17). MoveTender is true for the main offer that completes the submission: the second envelope of a pair.
type SubmissionMove struct {
	SubmissionID uuid.UUID
	Kind         string
	MoveTender   bool
}

// SubmissionMoves applies a Submission record's moves in the recording transaction, which already holds the Tender row
// lock.
type SubmissionMoves interface {
	ApplySubmission(ctx context.Context, id identity.Identity, cur lifecycle.Tender, m SubmissionMove) error
}
