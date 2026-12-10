package authoring

import (
	"time"

	"github.com/google/uuid"
)

// Draft is a Section's one working draft. Its text is a protected value and never enters the log (§2.9.4).
type Draft struct {
	TenantID      uuid.UUID
	SectionID     uuid.UUID
	SavedBy       uuid.UUID
	Protected     string
	RecordVersion int64
	UpdatedAt     time.Time
}

type GapSource string

const (
	GapRequiredDocument     GapSource = "required_document"
	GapKeyInformationField  GapSource = "key_information_field"
	GapRequiredFact         GapSource = "required_fact"
	GapUnsupportedStatement GapSource = "unsupported_statement"
	GapInsufficientEvidence GapSource = "insufficient_evidence"
)

type GapState string

const (
	GapOpen     GapState = "open"
	GapAwaiting GapState = "awaiting_external_input"
	GapClosed   GapState = "closed"
)

type GapResolution string

const (
	ResolutionReExtracted GapResolution = "re_extracted"
	ResolutionSupplied    GapResolution = "supplied"
	ResolutionNotInScope  GapResolution = "not_in_scope"
	ResolutionAccepted    GapResolution = "accepted"
)

// Gap names what is missing or inconsistent and how it was found (§2.11.2).
type Gap struct {
	ID                  uuid.UUID
	TenantID            uuid.UUID
	TenderID            uuid.UUID
	Source              GapSource
	SubjectKey          *string
	SectionID           *uuid.UUID
	State               GapState
	Resolution          *GapResolution
	ClarificationItemID *uuid.UUID
	ClosedBy            *uuid.UUID
	ClosedAt            *time.Time
	Protected           string
	RecordVersion       int64
	CreatedAt           time.Time
}

// NewGap is a gap to raise, with its id and its description already encrypted under that id.
type NewGap struct {
	ID         uuid.UUID
	Source     GapSource
	SubjectKey *string
	SectionID  *uuid.UUID
	Protected  string
}
