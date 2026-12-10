package authoring

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
)

func TestOutcomeJSONCarriesTheWaiverReasonOnlyWhenThereIsOne(t *testing.T) {
	waiver := uuid.New()
	cases := []struct {
		name    string
		outcome authoring.ReviewOutcome
		want    any
		present bool
	}{
		{name: "an outcome made while the rule was off", outcome: authoring.ReviewOutcome{TwoPersonRuleWaiverID: &waiver, TwoPersonRuleOffReason: new("on leave")},
			want: "on leave", present: true},
		{name: "an outcome made while the rule was on", outcome: authoring.ReviewOutcome{}},
		{name: "an outcome whose waiver reason was erased", outcome: authoring.ReviewOutcome{TwoPersonRuleWaiverID: &waiver}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, present := OutcomeJSON(tc.outcome)["two_person_rule_off_reason"]

			assert.Equal(t, tc.present, present)
			assert.Equal(t, tc.want, got)
		})
	}
}
