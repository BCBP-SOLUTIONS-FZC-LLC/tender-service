package sealing

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
)

func money(amount, currency string) *sealing.Money {
	if currency == "" {
		return &sealing.Money{Amount: amount}
	}
	return &sealing.Money{Amount: amount, Currency: &currency}
}

func estimated(amount, currency string) lifecycle.Tender {
	return lifecycle.Tender{EstimatedValue: &amount, EstimatedValueCurrency: &currency}
}

func TestDecisionValue_EachKindComparesItsOwnValue(t *testing.T) {
	aed := estimated("100000", "AED")
	tests := []struct {
		name  string
		t     lifecycle.Tender
		kind  sealing.DecisionKind
		terms *PriceTerms
		award *sealing.Money
		want  *sealing.Money
	}{
		{"a bid compares the estimate", aed, sealing.KindBid, nil, nil, money("100000", "AED")},
		{"a bid on a Tender with no estimate has no value", lifecycle.Tender{}, sealing.KindBid, nil, nil, nil},
		{"a price compares its final price in its currency", aed, sealing.KindPrice,
			&PriceTerms{FinalPrice: "250000", Currency: "USD"}, nil, money("250000", "USD")},
		{"a price with no currency takes the estimate's", aed, sealing.KindPrice,
			&PriceTerms{FinalPrice: "250000"}, nil, money("250000", "AED")},
		{"a price on a Tender with no estimate and no currency has no currency", lifecycle.Tender{}, sealing.KindPrice,
			&PriceTerms{FinalPrice: "250000"}, nil, money("250000", "")},
		{"a contract acceptance compares the award's value", aed, sealing.KindContractAcceptance, nil,
			money("90000", "AED"), money("90000", "AED")},
		{"a contract acceptance with no award value compares the estimate", aed, sealing.KindContractAcceptance, nil, nil,
			money("100000", "AED")},
		{"a contract acceptance with neither has no value", lifecycle.Tender{}, sealing.KindContractAcceptance, nil, nil, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, decisionValue(tc.t, tc.kind, tc.terms, tc.award), "§2.12.2")
		})
	}
}

func TestDecisionValue_AKindWithoutLimitsComparesNothing(t *testing.T) {
	aed := estimated("100000", "AED")
	for _, kind := range []sealing.DecisionKind{sealing.KindNoBid, sealing.KindReject, sealing.KindWithdraw} {
		t.Run(string(kind), func(t *testing.T) {
			assert.Equal(t, (*sealing.Money)(nil), decisionValue(aed, kind, nil, nil), "§7.4.2 step 14: only bid, price and contract_acceptance consult limits")
		})
	}
}

func TestUncomparable_AValueLimitIsNeverSkipped(t *testing.T) {
	aed := "AED"
	min := "1000"
	score := 50.0
	valueLimit := sealing.LimitSettings{BaseCurrency: &aed, Limits: []sealing.ApprovalLimit{{DecisionKind: sealing.KindBid, MinValue: &min}}}
	scoreOnly := sealing.LimitSettings{Limits: []sealing.ApprovalLimit{{DecisionKind: sealing.KindBid, MinRiskScore: &score}}}
	noBase := sealing.LimitSettings{Limits: valueLimit.Limits}
	tests := []struct {
		name string
		s    sealing.LimitSettings
		kind sealing.DecisionKind
		v    *sealing.Money
		want *errcode.Code
	}{
		{"a value in the base currency compares", valueLimit, sealing.KindBid, money("5", "AED"), nil},
		{"no value against a value limit", valueLimit, sealing.KindBid, nil, &errcode.EstimateRequired},
		{"a value in another currency", valueLimit, sealing.KindBid, money("5", "USD"), &errcode.CurrencyRateUnavailable},
		{"a value with no currency", valueLimit, sealing.KindBid, money("5", ""), &errcode.CurrencyRateUnavailable},
		{"no base currency set", noBase, sealing.KindBid, money("5", "AED"), &errcode.CurrencyRateUnavailable},
		{"a limit of another kind", valueLimit, sealing.KindPrice, money("5", "USD"), nil},
		{"a risk-score limit needs no value", scoreOnly, sealing.KindBid, nil, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := uncomparable(tc.s, tc.kind, tc.v)
			if tc.want == nil {
				assert.NoError(t, err)
				return
			}
			e, ok := errcode.As(err)
			if assert.True(t, ok, "a coded refusal") {
				assert.Equal(t, *tc.want, e.Code, "§2.12.2")
			}
		})
	}
}

func TestRiskProfileRequired_ARiskScoreLimitIsNeverSkipped(t *testing.T) {
	score, min := 50.0, "1000"
	riskLimit := func(kind sealing.DecisionKind) sealing.LimitSettings {
		return sealing.LimitSettings{Limits: []sealing.ApprovalLimit{{DecisionKind: kind, MinRiskScore: &score}}}
	}
	valueOnly := sealing.LimitSettings{Limits: []sealing.ApprovalLimit{{DecisionKind: sealing.KindBid, MinValue: &min}}}
	tests := []struct {
		name string
		s    sealing.LimitSettings
		kind sealing.DecisionKind
		risk *sealing.RiskRef
		want bool
	}{
		{"a bid with a score limit and no Risk Profile", riskLimit(sealing.KindBid), sealing.KindBid, nil, true},
		{"a price with a score limit and no Risk Profile", riskLimit(sealing.KindPrice), sealing.KindPrice, nil, true},
		{"a contract acceptance with a score limit and no Risk Profile", riskLimit(sealing.KindContractAcceptance),
			sealing.KindContractAcceptance, nil, true},
		{"a score limit with a Risk Profile version", riskLimit(sealing.KindBid), sealing.KindBid, &sealing.RiskRef{Score: "10"}, false},
		{"a value-only limit with no Risk Profile", valueOnly, sealing.KindBid, nil, false},
		{"a score limit of another kind", riskLimit(sealing.KindPrice), sealing.KindBid, nil, false},
		{"no limits", sealing.LimitSettings{}, sealing.KindBid, nil, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := riskProfileRequired(tc.s, tc.kind, tc.risk)
			if !tc.want {
				assert.NoError(t, err)
				return
			}
			e, ok := errcode.As(err)
			if assert.True(t, ok, "a coded refusal") {
				assert.Equal(t, errcode.RiskProfileRequired, e.Code, "§2.12.2")
			}
		})
	}
}

func TestPriceLimitApplies_ARiskScoreLimitWithNoRiskProfileApplies(t *testing.T) {
	score := 60.0
	limits := sealing.LimitSettings{Limits: []sealing.ApprovalLimit{{DecisionKind: sealing.KindPrice, MinRiskScore: &score}}}
	assert.True(t, priceLimitApplies(limits, estimated("500", "AED"), nil), "no Risk Profile version (§2.18.9)")
	assert.False(t, priceLimitApplies(limits, estimated("500", "AED"), &sealing.RiskRef{Score: "10"}), "a score below the minimum")
}

func TestPriceLimitApplies_AValueThatCannotBeComparedApplies(t *testing.T) {
	aed, min := "AED", "1000"
	limits := []sealing.ApprovalLimit{{DecisionKind: sealing.KindPrice, MinValue: &min}}
	withBase := sealing.LimitSettings{BaseCurrency: &aed, Limits: limits}
	assert.True(t, priceLimitApplies(withBase, estimated("5000", "AED"), nil), "an estimate above the limit")
	assert.False(t, priceLimitApplies(withBase, estimated("500", "AED"), nil), "an estimate below the limit")
	assert.True(t, priceLimitApplies(withBase, estimated("500", "USD"), nil), "an estimate in another currency (§2.12.4 step 4)")
	assert.True(t, priceLimitApplies(sealing.LimitSettings{Limits: limits}, estimated("500", "AED"), nil), "no base currency")
	assert.True(t, priceLimitApplies(withBase, lifecycle.Tender{}, nil), "no estimate")
	assert.False(t, priceLimitApplies(sealing.LimitSettings{BaseCurrency: &aed}, estimated("500", "USD"), nil), "no price limit")
}
