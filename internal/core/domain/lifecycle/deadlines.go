package lifecycle

import (
	"math"
	"strconv"
	"time"

	"github.com/google/uuid"
)

// EventDeadlineApproaching is the warning and proposal of the deadline jobs (§6.2.1.16).
const EventDeadlineApproaching = "TenderDeadlineApproaching"

// Kinds of a proposal, as TenderDeadlineApproaching names them (§7.1.32).
const (
	DeadlineLapseProposal = "lapse_proposal"
	DeadlineWonReview     = "won_review"
)

// Windows and repeat period of the deadline jobs (§7.1.32 rule 1, §7.1.33 rule 3, §4.1.7).
const (
	WarningWindow  = 10 * time.Minute
	ProposalWindow = 49 * time.Hour
	LapsePeriod    = 7 * 24 * time.Hour
)

// envelopeSpace seeds every envelope id the deadline jobs derive.
var envelopeSpace = uuid.NewSHA1(uuid.NameSpaceOID, []byte("tender-service/deadline"))

// WarningEnvelopeID derives a warning's envelope id from the Tender, the kind, the offset and the date, so a moved
// date gets its own warnings (§7.1.33 rules 7 and 10).
func WarningEnvelopeID(tenderID uuid.UUID, kind string, warnDays int, due time.Time) uuid.UUID {
	return uuid.NewSHA1(envelopeSpace, []byte(
		"warning/"+tenderID.String()+"/"+kind+"/"+strconv.Itoa(warnDays)+"/"+due.UTC().Format(time.RFC3339Nano)))
}

// ProposalEnvelopeID derives a Won review's envelope id from the kind, the Tender and the repeat number (§7.1.32 rule 5).
func ProposalEnvelopeID(tenderID uuid.UUID, kind string, repeat int) uuid.UUID {
	return uuid.NewSHA1(envelopeSpace, []byte("proposal/"+kind+"/"+tenderID.String()+"/"+strconv.Itoa(repeat)))
}

// LapseEnvelopeID derives a lapse proposal's envelope id from the Tender, the repeat number and the base instant the
// repeats are counted from, so a state move that restarts the count gets its own proposals (§7.1.32 rule 5).
func LapseEnvelopeID(tenderID uuid.UUID, repeat int, base time.Time) uuid.UUID {
	return uuid.NewSHA1(envelopeSpace, []byte("proposal/"+DeadlineLapseProposal+"/"+tenderID.String()+"/"+strconv.Itoa(repeat)+
		"/"+base.UTC().Format(time.RFC3339Nano)))
}

// RepeatInWindow returns the repeat boundary of the period that falls in (since, until], counted from base, the
// way the claim functions count (§4.1.7). Boundary 0 is the base itself.
func RepeatInWindow(base, since, until time.Time, period time.Duration) (int, bool) {
	hi := math.Floor(until.Sub(base).Seconds() / period.Seconds())
	lo := math.Floor(since.Sub(base).Seconds() / period.Seconds())
	if hi <= lo || hi < 0 {
		return 0, false
	}
	return int(hi), true
}

// LapseBasis is the date a lapse proposal rests on: the offer validity end of a Submitted Tender, the submission
// deadline of an Assessing or Active one (§7.1.32 rule 2).
func (t Tender) LapseBasis() (at time.Time, basis string, ok bool) {
	switch {
	case t.State == StateSubmitted && t.OfferValidUntil != nil:
		return *t.OfferValidUntil, DeadlineOfferValidity, true
	case (t.State == StateAssessing || t.State == StateActive) && t.SubmissionDeadline != nil:
		return *t.SubmissionDeadline, DeadlineSubmission, true
	}
	return time.Time{}, "", false
}

// WarnsFor reports whether the locked Tender still holds the date a claimed warning names (§7.1.33 rules 2, 6 and 10).
func (t Tender) WarnsFor(kind string, due time.Time) bool {
	state := t.State
	if state == StateOnHold && t.HeldFromState != nil {
		state = *t.HeldFromState
	}
	var date *time.Time
	switch {
	case kind == DeadlineSubmission && (state == StateAssessing || state == StateActive):
		date = t.SubmissionDeadline
	case kind == DeadlineClarification && (state == StateAssessing || state == StateActive):
		date = t.ClarificationDeadline
	case kind == DeadlineOfferValidity && state == StateSubmitted:
		date = t.OfferValidUntil
	}
	return date != nil && date.Equal(due)
}

// WarningEvent is the TenderDeadlineApproaching payload of a date warning (§7.1.33 rule 8). The warnings of phase 1 name
// no recipients, so the list is empty.
func WarningEvent(tenderID uuid.UUID, kind string, due time.Time, warnDays int, occurred time.Time) map[string]any {
	return map[string]any{
		"tender_id": tenderID, "deadline_kind": kind, "due_at": due.UTC(), "warn_days": warnDays, "recipients": []map[string]any{}, "occurred_at": occurred.UTC(),
	}
}

// ProposalEvent is the TenderDeadlineApproaching payload of a lapse proposal or a Won review (§7.1.32 rule 6). A
// Won review names no proposal basis.
func ProposalEvent(tenderID uuid.UUID, kind string, due time.Time, repeat int, basis string, occurred time.Time) map[string]any {
	p := map[string]any{
		"tender_id": tenderID, "deadline_kind": kind, "due_at": due.UTC(), "repeat_number": repeat, "recipients": []map[string]any{}, "occurred_at": occurred.UTC(),
	}
	if basis != "" {
		p["proposal_basis"] = basis
	}
	return p
}
