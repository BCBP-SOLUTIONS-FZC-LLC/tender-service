package documents

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

func codeOf(err error) string {
	if e, ok := errcode.As(err); ok {
		return e.Code.Name()
	}
	return ""
}

func field(verification, outcome string) KeyField {
	f := KeyField{Key: "bid_bond", Group: "terms", Outcome: outcome, Verification: verification, Provenance: ProvenanceDocument,
		Extracts: []Extract{{ID: "e1", Text: "five per cent"}, {ID: "e2", Text: "5%"}}, Revision: 3}
	if outcome == OutcomeFound {
		f.Interpretation = map[string]any{"value": "5%"}
	}
	return f
}

func TestFieldApply(t *testing.T) {
	value := map[string]any{"value": "10%"}
	tests := []struct {
		name    string
		from    string
		outcome string
		change  FieldChange
		want    string
		code    string
	}{
		{"confirm an unverified field", Unverified, OutcomeFound, FieldChange{Kind: ChangeConfirm}, Verified, ""},
		{"confirm a disputed field", Disputed, OutcomeFound, FieldChange{Kind: ChangeConfirm}, Verified, ""},
		{"confirm a verified field", Verified, OutcomeFound, FieldChange{Kind: ChangeConfirm}, "", "KEY_FIELD_MOVE_INVALID"},
		{"confirm a field with nothing to confirm", Unverified, OutcomeNoSupport, FieldChange{Kind: ChangeConfirm}, "", "KEY_FIELD_MOVE_INVALID"},
		{"dispute an unverified field", Unverified, OutcomeFound, FieldChange{Kind: ChangeDispute}, Disputed, ""},
		{"dispute a verified field", Verified, OutcomeFound, FieldChange{Kind: ChangeDispute}, Disputed, ""},
		{"dispute a disputed field", Disputed, OutcomeFound, FieldChange{Kind: ChangeDispute}, "", "KEY_FIELD_MOVE_INVALID"},
		{"choose another extract of a verified field", Verified, OutcomeFound, FieldChange{Kind: ChangeChooseExtract, ExtractID: "e2"}, Unverified, ""},
		{"choose another extract of a disputed field", Disputed, OutcomeFound, FieldChange{Kind: ChangeChooseExtract, ExtractID: "e2"}, Disputed, ""},
		{"choose an unknown extract", Unverified, OutcomeFound, FieldChange{Kind: ChangeChooseExtract, ExtractID: "x"}, "", "KEY_EXTRACT_NOT_FOUND"},
		{"correct an unverified field", Unverified, OutcomeFound, FieldChange{Kind: ChangeCorrect, Interpretation: value}, Unverified, ""},
		{"correct a verified field", Verified, OutcomeFound, FieldChange{Kind: ChangeCorrect, Interpretation: value}, "", "KEY_FIELD_MOVE_INVALID"},
		{"correct with no value", Disputed, OutcomeFound, FieldChange{Kind: ChangeCorrect}, "", "KEY_VALUE_INVALID"},
		{"supply a value for a field with no support", Unverified, OutcomeNoSupport, FieldChange{Kind: ChangeSupply, Interpretation: value}, Unverified, ""},
		{"supply a value for a found field", Unverified, OutcomeFound, FieldChange{Kind: ChangeSupply, Interpretation: value}, "", "KEY_FIELD_MOVE_INVALID"},
		{"an unknown change", Unverified, OutcomeFound, FieldChange{Kind: "erase"}, "", "KEY_FIELD_MOVE_INVALID"},
	}
	by, at := uuid.New(), time.Now()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := field(tt.from, tt.outcome)
			err := f.Apply(tt.change, by, at)
			if tt.code != "" {
				assert.Equal(t, tt.code, codeOf(err))
				assert.Equal(t, 3, f.Revision, "a refused change keeps the revision")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, f.Verification)
			assert.Equal(t, 4, f.Revision)
			assert.Equal(t, by, *f.ChangedBy)
		})
	}

	f := field(Unverified, OutcomeNoSupport)
	require.NoError(t, f.Apply(FieldChange{Kind: ChangeSupply, Interpretation: value}, by, at))
	assert.Equal(t, OutcomeFound, f.Outcome)
	assert.Equal(t, ProvenancePerson, f.Provenance)
	assert.Equal(t, by, *f.SuppliedBy)
}

func TestReturnableMark(t *testing.T) {
	by, at := uuid.New(), time.Now()
	ret := func() KeyField {
		f := field(Unverified, OutcomeFound)
		f.Group = ReturnablesGroup
		return f
	}
	f := ret()
	assert.Equal(t, ReturnableOutstanding, f.ReturnableStatus())
	assert.Equal(t, "KEY_FIELD_MOVE_INVALID", codeOf(f.Mark(ReturnableOutstanding, by, at)), "outstanding to outstanding")
	require.NoError(t, f.Mark(ReturnableSupplied, by, at))
	assert.Equal(t, ReturnableSupplied, f.ReturnableStatus())
	require.NoError(t, f.Mark(ReturnableNotApplicable, by, at))
	require.NoError(t, f.Mark(ReturnableOutstanding, by, at), "a mark is withdrawn")
	assert.Nil(t, f.ReturnableMark)
	assert.Equal(t, 6, f.Revision)
	assert.Equal(t, "KEY_FIELD_MOVE_INVALID", codeOf(f.Mark("lost", by, at)))

	notRet := field(Unverified, OutcomeFound)
	assert.Equal(t, "RETURNABLE_NOT_FOUND", codeOf(notRet.Mark(ReturnableSupplied, by, at)), "a field outside the returnables group")
	na := ret()
	na.Outcome = OutcomeNotApplicable
	assert.Equal(t, ReturnableNotApplicable, na.ReturnableStatus(), "a not applicable returnable needs no mark")
	assert.Equal(t, "RETURNABLE_NOT_FOUND", codeOf(na.Mark(ReturnableSupplied, by, at)))
	mark := ReturnableSupplied
	na.ReturnableMark = &mark
	assert.Equal(t, ReturnableNotApplicable, na.ReturnableStatus(), "the outcome outranks a stored mark")
}

func TestChangedKeys(t *testing.T) {
	prev := KeyInformation{Fields: []KeyField{field(Verified, OutcomeFound), {Key: "deadline", Extracts: []Extract{{ID: "d", Text: "1 May"}}}}}
	cur := KeyInformation{Fields: []KeyField{field(Unverified, OutcomeFound), {Key: "deadline", Extracts: []Extract{{ID: "d", Text: "8 May"}}}, {Key: "new"}}}
	assert.Equal(t, []string{"deadline", "new"}, ChangedKeys(prev, cur), "a verification change alone is no change")
}

func TestKeyDate(t *testing.T) {
	sub := time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC)
	got, err := KeyDate(DateSubmission, map[string]any{"value": "2027-01-15T12:00:00+02:00"}, nil)
	require.NoError(t, err)
	assert.Equal(t, time.Date(2027, 1, 15, 10, 0, 0, 0, time.UTC), got)
	got, err = KeyDate(DateClarification, map[string]any{"value": "2027-02-01"}, nil)
	require.NoError(t, err)
	assert.Equal(t, time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC), got)
	got, err = KeyDate(DateOfferValidity, map[string]any{"duration_days": float64(90)}, &sub)
	require.NoError(t, err)
	assert.Equal(t, sub.AddDate(0, 0, 90), got, "a validity given as a duration counts from the submission deadline")
	for _, bad := range []map[string]any{{"value": "soon"}, {"duration_days": float64(90)}, {"duration_days": 1.5}, {}} {
		_, err = KeyDate(DateOfferValidity, bad, nil)
		assert.Equal(t, "KEY_VALUE_INVALID", codeOf(err), bad)
	}
}

func TestKeyDate_OfferValidityAsAWholeNumberValue_CountsDaysFromTheSubmissionDeadline(t *testing.T) {
	sub := time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC)
	got, err := KeyDate(DateOfferValidity, map[string]any{"value": float64(90)}, &sub)
	require.NoError(t, err)
	assert.Equal(t, sub.AddDate(0, 0, 90), got)
	for _, bad := range []map[string]any{{"value": 1.5}, {"value": float64(0)}} {
		_, err = KeyDate(DateOfferValidity, bad, &sub)
		assert.Equal(t, "KEY_VALUE_INVALID", codeOf(err), bad)
	}
	_, err = KeyDate(DateSubmission, map[string]any{"value": float64(90)}, &sub)
	assert.Equal(t, "KEY_VALUE_INVALID", codeOf(err), "a number of days names no other deadline")
}

func TestKeyDate_DurationOnADateOtherThanTheOfferValidity_IsInvalid(t *testing.T) {
	sub := time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC)
	for _, kind := range []string{DateSubmission, DateClarification} {
		_, err := KeyDate(kind, map[string]any{"duration_days": float64(7)}, &sub)
		assert.Equal(t, "KEY_VALUE_INVALID", codeOf(err), kind, "a duration is counted from the submission deadline, so it names no other deadline")
	}
}

func TestKeyFactsFitTheirShapes(t *testing.T) {
	draft := func(entry string, p map[string]any) error {
		return evidence.Validate(evidence.Draft{ID: uuid.New(), TenantID: uuid.New(), ChainKey: uuid.New(), OccurredAt: time.Now(), EntryType: entry,
			Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: uuid.New()}, Payload: p})
	}
	require.NoError(t, draft(EntryKeyVerified, VerifiedFacts("bid_bond", 2, ChangeConfirm)))
	require.NoError(t, draft(EntryReturnableMark, MarkedFacts("bid_bond", 2, ReturnableSupplied)))
}

func TestCarryForward(t *testing.T) {
	by, at := uuid.New(), time.Now()
	mark := ReturnableSupplied
	prev := KeyInformation{Fields: []KeyField{
		{Key: "bond", Group: ReturnablesGroup, Outcome: OutcomeFound, Extracts: []Extract{{ID: "e1", Text: "2%"}},
			Interpretation: map[string]any{"value": "2.5%"}, Verification: Verified, VerifiedBy: &by, VerifiedAt: &at,
			ChangedBy: &by, ChangedAt: &at, ReturnableMark: &mark, ReturnableMarkedBy: &by, Revision: 4},
		{Key: "deadline", Outcome: OutcomeFound, Extracts: []Extract{{ID: "d", Text: "1 May"}}, Verification: Verified, VerifiedBy: &by},
		{Key: "insurance", Outcome: OutcomeFound, Provenance: ProvenancePerson, SuppliedBy: &by, Interpretation: map[string]any{"value": "PI"},
			ChangedBy: &by, Verification: Unverified, Extracts: []Extract{}},
	}}
	next := KeyInformation{Fields: []KeyField{
		{Key: "bond", Outcome: OutcomeFound, Extracts: []Extract{{ID: "e1", Text: "2%"}}, Interpretation: map[string]any{"value": "2%"}},
		{Key: "deadline", Outcome: OutcomeFound, Extracts: []Extract{{ID: "d", Text: "8 May"}}},
		{Key: "insurance", Outcome: OutcomeNoSupport, Extracts: []Extract{}},
		{Key: "new", Outcome: OutcomeNotApplicable},
	}}
	got := CarryForward(prev, next)
	bond, _ := got.Field("bond")
	assert.Equal(t, Verified, bond.Verification, "an unchanged extract keeps its verification")
	assert.Equal(t, map[string]any{"value": "2.5%"}, bond.Interpretation, "and the person's correction")
	assert.Equal(t, ReturnableSupplied, *bond.ReturnableMark)
	assert.Zero(t, bond.Revision, "a new version starts its revisions again")
	deadline, _ := got.Field("deadline")
	assert.Equal(t, Unverified, deadline.Verification, "a changed extract starts unverified")
	assert.Nil(t, deadline.VerifiedBy)
	ins, _ := got.Field("insurance")
	assert.Equal(t, OutcomeFound, ins.Outcome, "a supplied value survives a re-extraction with no support")
	assert.Equal(t, ProvenancePerson, ins.Provenance)
	assert.Equal(t, map[string]int{OutcomeFound: 3, OutcomeNotApplicable: 1, OutcomeNoSupport: 0}, got.OutcomeCounts())
}
