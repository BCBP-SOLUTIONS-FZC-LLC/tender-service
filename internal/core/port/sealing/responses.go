package sealing

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
)

// ResponseStore holds the counterparty responses (§3.6). A missing row answers sealing.ErrNotFound.
type ResponseStore interface {
	// InsertResponse inserts the response; a second response that supersedes the same one answers
	// sealing.ErrAlreadySuperseded.
	InsertResponse(ctx context.Context, r sealing.Response) error
	Response(ctx context.Context, tenantID, id uuid.UUID) (sealing.Response, error)
	// Responses reads a page of the Tender's responses, newest received first.
	Responses(ctx context.Context, tenantID, tenderID uuid.UUID, f sealing.ResponseFilter) ([]sealing.Response, error)
	// SetWorkflowCompletion records the outside answer once, and reports false when it was already recorded.
	SetWorkflowCompletion(ctx context.Context, tenantID, id uuid.UUID, completion string) (bool, error)
}

// References checks the records a response or a Submission record names.
type References interface {
	// LiveDocumentVersion reports whether the version is an undeleted document version of the Tender.
	LiveDocumentVersion(ctx context.Context, tenantID, tenderID, versionID uuid.UUID) (bool, error)
	// CurrentSubmission reports whether the id is a current Submission record of the Tender.
	CurrentSubmission(ctx context.Context, tenantID, tenderID, submissionID uuid.UUID) (bool, error)
}
