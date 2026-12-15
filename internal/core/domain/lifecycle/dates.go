package lifecycle

import (
	"time"

	"github.com/google/uuid"
)

// Kinds of the key dates copied from Key Tender Information (§2.8), as TenderDeadlineMoved names them.
const (
	DeadlineSubmission    = "submission_deadline"
	DeadlineClarification = "clarification_deadline"
	DeadlineOfferValidity = "offer_validity"
	// DeadlineSecurityValidity is the validity end of a security record, which is no key date of the Tender (§6.2.2.12).
	DeadlineSecurityValidity = "security_validity"
)

const (
	SourcePersonCorrection     = "person_correction"
	SourceAddendumConfirmation = "addendum_confirmation"
	SourceSecurityAmendment    = "security_amendment"
)

func (t *Tender) keyDate(kind string) **time.Time {
	switch kind {
	case DeadlineSubmission:
		return &t.SubmissionDeadline
	case DeadlineClarification:
		return &t.ClarificationDeadline
	case DeadlineOfferValidity:
		return &t.OfferValidUntil
	}
	return nil
}

// SetKeyDate sets one key date and returns its previous value; changed is false when the date is
// unknown or already equal.
func (t *Tender) SetKeyDate(kind string, at time.Time) (prev *time.Time, changed bool) {
	p := t.keyDate(kind)
	if p == nil || (*p != nil && (*p).Equal(at)) {
		return nil, false
	}
	prev = *p
	*p = &at
	return prev, true
}

// DeadlineMovedEvent is the TenderDeadlineMoved payload (§6.2.1).
func DeadlineMovedEvent(tenderID uuid.UUID, kind, source string, prev *time.Time, at, occurred time.Time) map[string]any {
	p := map[string]any{
		"tender_id": tenderID, "deadline_kind": kind, "source": source, "new_at": at.UTC(), "occurred_at": occurred.UTC(),
	}
	if prev != nil {
		p["previous_at"] = prev.UTC()
	}
	return p
}
