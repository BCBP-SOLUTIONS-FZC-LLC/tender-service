package lifecycle

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func TestWarningEnvelopeIDCarriesTheDate(t *testing.T) {
	tender := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	due := time.Date(2030, 3, 1, 9, 0, 0, 0, time.UTC)
	id := WarningEnvelopeID(tender, DeadlineSubmission, 3, due)
	assert.Equal(t, id, WarningEnvelopeID(tender, DeadlineSubmission, 3, due.In(time.FixedZone("x", 3600))), "the same instant in another zone")
	assert.NotEqual(t, id, WarningEnvelopeID(tender, DeadlineSubmission, 3, due.Add(time.Hour)), "a moved date gets a new id")
	assert.NotEqual(t, id, WarningEnvelopeID(tender, DeadlineSubmission, 1, due))
	assert.NotEqual(t, id, WarningEnvelopeID(tender, DeadlineClarification, 3, due))
	assert.NotEqual(t, id, WarningEnvelopeID(uuid.New(), DeadlineSubmission, 3, due))
}

func TestProposalEnvelopeIDIsPerRepeat(t *testing.T) {
	tender := uuid.New()
	first := ProposalEnvelopeID(tender, DeadlineLapseProposal, 2)
	again := ProposalEnvelopeID(tender, DeadlineLapseProposal, 2)
	assert.Equal(t, first, again, "the same repeat derives the same id")
	assert.NotEqual(t, ProposalEnvelopeID(tender, DeadlineLapseProposal, 2), ProposalEnvelopeID(tender, DeadlineLapseProposal, 3))
	assert.NotEqual(t, ProposalEnvelopeID(tender, DeadlineLapseProposal, 2), ProposalEnvelopeID(tender, DeadlineWonReview, 2))
}

func TestLapseEnvelopeIDNamesTheBaseInstant(t *testing.T) {
	tender := uuid.New()
	base := time.Date(2030, 1, 1, 9, 0, 0, 0, time.UTC)
	id := LapseEnvelopeID(tender, 0, base)
	assert.Equal(t, id, LapseEnvelopeID(tender, 0, base.In(time.FixedZone("x", 3600))), "the same instant in another zone")
	assert.NotEqual(t, id, LapseEnvelopeID(tender, 0, base.Add(time.Hour)), "a restarted count gets a new id")
	assert.NotEqual(t, id, LapseEnvelopeID(tender, 1, base))
	assert.NotEqual(t, id, LapseEnvelopeID(uuid.New(), 0, base))
	assert.NotEqual(t, id, ProposalEnvelopeID(tender, DeadlineLapseProposal, 0))
}

func TestRepeatInWindow(t *testing.T) {
	base := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	period := 7 * 24 * time.Hour
	tests := []struct {
		name  string
		until time.Time
		n     int
		ok    bool
	}{
		{"boundary zero when the base falls in the window", base.Add(time.Hour), 0, true},
		{"nothing before the base", base.Add(-time.Hour), 0, false},
		{"first repeat", base.Add(period + time.Hour), 1, true},
		{"second repeat", base.Add(2*period + 48*time.Hour), 2, true},
		{"between boundaries", base.Add(period + ProposalWindow + time.Hour), 0, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			n, ok := RepeatInWindow(base, tc.until.Add(-ProposalWindow), tc.until, period)
			assert.Equal(t, tc.ok, ok)
			if ok {
				assert.Equal(t, tc.n, n)
			}
		})
	}
}

func TestLapseBasis(t *testing.T) {
	deadline := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	valid := deadline.Add(48 * time.Hour)
	for _, s := range []State{StateAssessing, StateActive} {
		tn := Tender{State: s, SubmissionDeadline: &deadline, OfferValidUntil: &valid}
		at, basis, ok := tn.LapseBasis()
		assert.True(t, ok)
		assert.Equal(t, deadline, at)
		assert.Equal(t, DeadlineSubmission, basis)
	}
	at, basis, ok := Tender{State: StateSubmitted, SubmissionDeadline: &deadline, OfferValidUntil: &valid}.LapseBasis()
	assert.True(t, ok)
	assert.Equal(t, valid, at)
	assert.Equal(t, DeadlineOfferValidity, basis)
	_, _, ok = Tender{State: StateActive}.LapseBasis()
	assert.False(t, ok, "no date")
	_, _, ok = Tender{State: StateOnHold, SubmissionDeadline: &deadline}.LapseBasis()
	assert.False(t, ok, "a held Tender is not proposed")
}

func TestWarnsFor(t *testing.T) {
	d := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	assert.True(t, Tender{State: StateActive, SubmissionDeadline: &d}.WarnsFor(DeadlineSubmission, d))
	assert.True(t, Tender{State: StateAssessing, ClarificationDeadline: &d}.WarnsFor(DeadlineClarification, d))
	assert.True(t, Tender{State: StateSubmitted, OfferValidUntil: &d}.WarnsFor(DeadlineOfferValidity, d))
	assert.False(t, Tender{State: StateSubmitted, SubmissionDeadline: &d}.WarnsFor(DeadlineSubmission, d), "a submitted Tender warns of validity only")
	assert.False(t, Tender{State: StateActive, OfferValidUntil: &d}.WarnsFor(DeadlineOfferValidity, d))
	assert.False(t, Tender{State: StateActive, SubmissionDeadline: &d}.WarnsFor(DeadlineSubmission, d.Add(time.Hour)), "the date moved")
	assert.False(t, Tender{State: StateOnHold, SubmissionDeadline: &d}.WarnsFor(DeadlineSubmission, d), "a hold that names no state it left warns of nothing")
	assert.False(t, Tender{State: StateActive}.WarnsFor("unknown", d))
}

func TestWarnsForHeldTenderUsesTheDatesOfTheStateItLeft(t *testing.T) {
	d := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	from := func(s State) *State { return &s }
	cases := []struct {
		name string
		t    Tender
		kind string
		want bool
	}{
		{"submission deadline of a held Active Tender", Tender{State: StateOnHold, HeldFromState: from(StateActive), SubmissionDeadline: &d}, DeadlineSubmission, true},
		{"clarification deadline of a held Assessing Tender", Tender{State: StateOnHold, HeldFromState: from(StateAssessing), ClarificationDeadline: &d}, DeadlineClarification, true},
		{"offer validity of a held Submitted Tender", Tender{State: StateOnHold, HeldFromState: from(StateSubmitted), OfferValidUntil: &d}, DeadlineOfferValidity, true},
		{"no submission deadline for a held Submitted Tender", Tender{State: StateOnHold, HeldFromState: from(StateSubmitted), SubmissionDeadline: &d}, DeadlineSubmission, false},
		{"no offer validity for a held Active Tender", Tender{State: StateOnHold, HeldFromState: from(StateActive), OfferValidUntil: &d}, DeadlineOfferValidity, false},
		{"no deadline for a held Won Tender", Tender{State: StateOnHold, HeldFromState: from(StateWon), SubmissionDeadline: &d}, DeadlineSubmission, false},
		{"no warning for a terminal Tender", Tender{State: StateWithdrawn, SubmissionDeadline: &d}, DeadlineSubmission, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, c.t.WarnsFor(c.kind, d))
		})
	}
}

func TestEventPayloads(t *testing.T) {
	tender := uuid.New()
	due := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	w := WarningEvent(tender, DeadlineSubmission, due, 3, due)
	assert.Equal(t, 3, w["warn_days"])
	assert.NotContains(t, w, "repeat_number")
	p := ProposalEvent(tender, DeadlineLapseProposal, due, 1, DeadlineSubmission, due)
	assert.Equal(t, 1, p["repeat_number"])
	assert.Equal(t, DeadlineSubmission, p["proposal_basis"])
	assert.NotContains(t, ProposalEvent(tender, DeadlineWonReview, due, 1, "", due), "proposal_basis")
}

func TestApproachingEventsNameNoRecipients(t *testing.T) {
	tender := uuid.New()
	due := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	for name, p := range map[string]map[string]any{
		"a date warning":   WarningEvent(tender, DeadlineSubmission, due, 3, due),
		"a lapse proposal": ProposalEvent(tender, DeadlineLapseProposal, due, 1, DeadlineSubmission, due),
		"a Won review":     ProposalEvent(tender, DeadlineWonReview, due, 1, "", due),
	} {
		assert.Equal(t, []map[string]any{}, p["recipients"], name+": an empty list, never null")
	}
}
