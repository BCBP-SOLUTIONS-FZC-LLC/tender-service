package sealing

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	sealingmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/sealing"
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
		{"a contract acceptance with no award value has none, whatever the estimate", aed, sealing.KindContractAcceptance, nil, nil, nil},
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

func TestComparedValue_AValueLimitIsNeverSkipped(t *testing.T) {
	aed := "AED"
	min := "1000"
	score := 50.0
	inr := sealing.ExchangeRate{Currency: "INR", Rate: "0.044", AsOf: "2026-12-01", Source: "Finance"}
	valueLimit := sealing.LimitSettings{BaseCurrency: &aed, Rates: []sealing.ExchangeRate{inr},
		Limits: []sealing.ApprovalLimit{{DecisionKind: sealing.KindBid, MinValue: &min}}}
	acceptance := sealing.LimitSettings{BaseCurrency: &aed, Limits: []sealing.ApprovalLimit{{DecisionKind: sealing.KindContractAcceptance, MinValue: &min}}}
	scoreOnly := sealing.LimitSettings{Limits: []sealing.ApprovalLimit{{DecisionKind: sealing.KindBid, MinRiskScore: &score}}}
	noBase := sealing.LimitSettings{Limits: valueLimit.Limits}
	tests := []struct {
		name string
		s    sealing.LimitSettings
		kind sealing.DecisionKind
		v    *sealing.Money
		got  *sealing.Converted
		want *errcode.Code
	}{
		{"a value in the base currency compares", valueLimit, sealing.KindBid, money("5", "AED"), &sealing.Converted{Amount: "5", Currency: "AED"}, nil},
		{"a value in another currency with a rate is converted", valueLimit, sealing.KindBid, money("50000000", "INR"),
			&sealing.Converted{Amount: "2200000.00", Currency: "AED", Rate: &inr}, nil},
		{"no value against a value limit", valueLimit, sealing.KindBid, nil, nil, &errcode.EstimateRequired},
		{"a contract acceptance with no contract value", acceptance, sealing.KindContractAcceptance, nil, nil, &errcode.ContractValueRequired},
		{"a value in another currency with no rate", valueLimit, sealing.KindBid, money("5", "USD"), nil, &errcode.CurrencyRateUnavailable},
		{"a value with no currency", valueLimit, sealing.KindBid, money("5", ""), nil, &errcode.CurrencyRateUnavailable},
		{"no base currency set", noBase, sealing.KindBid, money("5", "AED"), nil, &errcode.CurrencyRateUnavailable},
		{"a limit of another kind", valueLimit, sealing.KindPrice, money("5", "USD"), nil, nil},
		{"a risk-score limit needs no value", scoreOnly, sealing.KindBid, nil, nil, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := comparedValue(context.Background(), tenantRates{}, tc.s, tc.kind, tc.v)
			assert.Equal(t, tc.got, got)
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

func TestComparedValue_RateSource(t *testing.T) {
	aed, min, down := "AED", "1000", errors.New("rates down")
	s := sealing.LimitSettings{BaseCurrency: &aed, Limits: []sealing.ApprovalLimit{{DecisionKind: sealing.KindBid, MinValue: &min}}}
	t.Run("a failed lookup is answered and never read as no rate", func(t *testing.T) {
		rates := sealingmocks.NewMockRateSource(gomock.NewController(t))
		rates.EXPECT().Rate(gomock.Any(), s, "INR").Return(nil, down)
		got, err := comparedValue(context.Background(), rates, s, sealing.KindBid, money("5", "INR"))
		assert.Nil(t, got)
		assert.ErrorIs(t, err, down)
	})
	t.Run("a rate that is no number converts nothing", func(t *testing.T) {
		rates := sealingmocks.NewMockRateSource(gomock.NewController(t))
		rates.EXPECT().Rate(gomock.Any(), s, "INR").Return(&sealing.ExchangeRate{Currency: "INR", Rate: "par"}, nil)
		_, err := comparedValue(context.Background(), rates, s, sealing.KindBid, money("5", "INR"))
		assert.ErrorIs(t, err, errcode.New(errcode.CurrencyRateUnavailable, ""))
	})
	t.Run("a value in the base currency makes no lookup", func(t *testing.T) {
		rates := sealingmocks.NewMockRateSource(gomock.NewController(t))
		got, err := comparedValue(context.Background(), rates, s, sealing.KindBid, money("5", "AED"))
		assert.NoError(t, err)
		assert.Equal(t, &sealing.Converted{Amount: "5", Currency: "AED"}, got)
	})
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

func TestLimitApplies_OnlyAboveTheLimit(t *testing.T) {
	value := sealing.ApprovalLimit{MinValue: new("5000000")}
	score := sealing.ApprovalLimit{MinRiskScore: new(40.0)}
	both := sealing.ApprovalLimit{MinValue: new("5000000"), MinRiskScore: new(40.0)}
	worth := func(amount string) *sealing.Converted { return &sealing.Converted{Amount: amount, Currency: "AED"} }
	tests := []struct {
		name string
		l    sealing.ApprovalLimit
		v    *sealing.Converted
		risk *sealing.RiskRef
		want bool
	}{
		{"a value at the limit", value, worth("5000000.00"), nil, false},
		{"a value above the limit", value, worth("5000000.01"), nil, true},
		{"a score at the limit", score, nil, &sealing.RiskRef{Score: "40.00"}, false},
		{"a score above the limit", score, nil, &sealing.RiskRef{Score: "40.01"}, true},
		{"a score that is no number", score, nil, &sealing.RiskRef{Score: "high"}, false},
		{"either is enough", both, worth("1"), &sealing.RiskRef{Score: "41"}, true},
		{"neither is above", both, worth("5000000"), &sealing.RiskRef{Score: "40"}, false},
		{"a limit with neither bound", sealing.ApprovalLimit{}, worth("9"), &sealing.RiskRef{Score: "99"}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, limitApplies(tc.l, tc.v, tc.risk), "§2.18.9: a limit applies above its value or score")
		})
	}
}
