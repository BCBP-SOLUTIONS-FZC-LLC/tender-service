package sealing

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
)

// RestoreStore is what the post-restore reconciliation of sealed objects reads (LLD §20.6).
type RestoreStore interface {
	// SealedRowExists reports whether the tenant holds an artifact (table "artifact") or a Submission record (table
	// "submission_record") with the id, in any state.
	SealedRowExists(ctx context.Context, tenantID uuid.UUID, table string, id uuid.UUID) (bool, error)
	// MissingSubmissionReferences names what the record points at that the database no longer holds: "tender",
	// "proof_document_version", "about_document_version" or "corrected_submission".
	MissingSubmissionReferences(ctx context.Context, s sealing.Submission) ([]string, error)
}
