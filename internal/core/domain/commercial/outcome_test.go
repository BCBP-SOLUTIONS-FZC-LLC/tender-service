package commercial

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func TestOutcomeValues(t *testing.T) {
	aed, usd := new("AED"), new("USD")
	tests := []struct {
		name                        string
		estimate, estimateCurrency  *string
		awarded, awardedCurrency    *string
		wantEst, wantAward, wantCur *string
	}{
		{name: "no award keeps the estimate and its currency", estimate: new("100.00"), estimateCurrency: aed,
			wantEst: new("100.00"), wantCur: aed},
		{name: "no award and no estimate leaves all empty"},
		{name: "an award in the estimate's currency keeps both", estimate: new("100.00"), estimateCurrency: aed, awarded: new("90.00"), awardedCurrency: aed,
			wantEst: new("100.00"), wantAward: new("90.00"), wantCur: aed},
		{name: "an award in another currency empties the estimate (rule 7)", estimate: new("100.00"), estimateCurrency: aed, awarded: new("90.00"),
			awardedCurrency: usd, wantAward: new("90.00"), wantCur: usd},
		{name: "an award with no estimate keeps its own currency", awarded: new("90.00"), awardedCurrency: usd, wantAward: new("90.00"), wantCur: usd},
		{name: "an award with no currency takes the estimate's", estimate: new("100.00"), estimateCurrency: aed, awarded: new("90.00"),
			wantEst: new("100.00"), wantAward: new("90.00"), wantCur: aed},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			est, award, cur := Values(tc.estimate, tc.estimateCurrency, tc.awarded, tc.awardedCurrency)
			assert.Equal(t, tc.wantEst, est)
			assert.Equal(t, tc.wantAward, award)
			assert.Equal(t, tc.wantCur, cur)
		})
	}
}

func TestOutcomeWrittenFacts(t *testing.T) {
	id := uuid.New()
	assert.Equal(t, map[string]any{"tender_id": id, "final_state": "won"}, OutcomeWrittenFacts(id, "won"))
}
