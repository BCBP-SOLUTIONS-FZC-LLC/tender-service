package lifecycle

import (
	"time"

	"github.com/google/uuid"
)

const (
	ResolutionReplayed  = "replayed"
	ResolutionDismissed = "dismissed"
)

// InputSealedComments names the input of an unapplied step's record that holds the review comments in the sealed form
// the transaction writes. It is a replay payload and never part of an answer (LLD §7.3.26 item 8).
const InputSealedComments = "sealed_comments"

type Failure struct {
	ID                  uuid.UUID
	TenantID            uuid.UUID
	TenderID            *uuid.UUID
	Operation           string
	SubjectID           *uuid.UUID
	Inputs              []byte
	Attempts            int
	ErrorCode           string
	Protected           *string
	LastAttemptAt       time.Time
	ResolvedAt          *time.Time
	Resolution          *string
	ResolvedBySubjectID *uuid.UUID
	CreatedAt           time.Time
	RecordVersion       int64
}

type FailureFilter struct {
	IncludeResolved bool
	TenderID        *uuid.UUID
	Operation       *string
	After           *Cursor
	Limit           int
}

// StageOperation reports whether a failure is a Stage call that replay re-arms (§7.1.30 step 4).
// OpKTIExtraction is the operation of a failed or unanswered Key Tender Information extraction (§7.2.18).
const OpKTIExtraction = "kti_extraction"

// OpDecisionStep is the operation of a sealed decision whose workflow step could not be completed (§7.4.9 step 6).
const OpDecisionStep = "decision_step_completion"

// OpResponseReceive is the operation of a counterparty response whose outside answer to the workflow failed (§7.4.18 step 14).
const OpResponseReceive = "response_receive_completion"

// OpDocumentEncryption is the operation of a document version the encryption job gave up on (§7.2.19 step 9).
const OpDocumentEncryption = "document_encryption"

// OpArchiveExpansion is the operation of an archive the expansion job gave up on (§7.2.3 step 8).
const OpArchiveExpansion = "archive_expansion"

func StageOperation(op string) bool {
	switch op {
	case "stage_start", "stage_pause", "stage_resume", "stage_cancel", "stage_base_date":
		return true
	}
	return false
}
