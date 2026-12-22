package sealing

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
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
	// SettleFailedCompletion changes a failed outside answer to completed or none after a replay, and reports false when
	// the answer is not failed (§7.4.18 step 14).
	SettleFailedCompletion(ctx context.Context, tenantID, id uuid.UUID, completion string) (bool, error)
	// LetterOfAwardRecorded reports whether the Tender holds a favourable letter of award other than the named response,
	// superseded or not.
	LetterOfAwardRecorded(ctx context.Context, tenantID, tenderID, exceptID uuid.UUID) (bool, error)
	// InLastAward reports whether the award response belongs to the Tender's last award: the one recorded last, where a
	// correction keeps the place of the response it corrects.
	InLastAward(ctx context.Context, tenantID, tenderID, responseID uuid.UUID) (bool, error)
}

// ConditionRecorder is the post-bid register's side of a favourable conditional award, which opens a post-bid item
// recording the condition (§2.13.6 item 10).
type ConditionRecorder interface {
	// Seal encrypts the item's text before the recording transaction and answers the new item's id, its ciphertext
	// and the text's hash.
	Seal(ctx context.Context, tenantID uuid.UUID, text string) (itemID uuid.UUID, protected, hash string, err error)
	// RecordInTx inserts the item and appends its evidence entry in the recording transaction, after the Tender lock.
	RecordInTx(ctx context.Context, actor evidence.Actor, traceID string, tenantID, tenderID, itemID uuid.UUID, kind string,
		parentItemID, submissionID *uuid.UUID, occurredOn *string, protected, hash string) error
}

// References checks the records a response or a Submission record names.
type References interface {
	// LiveDocumentVersion reports whether the version is an undeleted document version of the Tender.
	LiveDocumentVersion(ctx context.Context, tenantID, tenderID, versionID uuid.UUID) (bool, error)
	// CurrentSubmission reports whether the id is a current Submission record of the Tender.
	CurrentSubmission(ctx context.Context, tenantID, tenderID, submissionID uuid.UUID) (bool, error)
}
