package sealing

import (
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
)

// decisionValue answers the value a decision of the kind compares with the value limits (§2.12.2), or nil when it has
// none.
func decisionValue(t lifecycle.Tender, kind sealing.DecisionKind, terms *PriceTerms, award *sealing.Money) *sealing.Money {
	switch {
	case kind == sealing.KindPrice && terms != nil:
		cur := t.EstimatedValueCurrency
		if terms.Currency != "" {
			c := terms.Currency
			cur = &c
		}
		return &sealing.Money{Amount: terms.FinalPrice, Currency: cur}
	case kind == sealing.KindContractAcceptance && award != nil:
		return award
	case kind != sealing.KindBid && kind != sealing.KindContractAcceptance, t.EstimatedValue == nil:
		return nil
	}
	return &sealing.Money{Amount: *t.EstimatedValue, Currency: t.EstimatedValueCurrency}
}

// uncomparable answers the refusal of a value that the kind's value limits cannot be compared with (§2.12.2). Until
// the business names an exchange-rate source, only a value in the base currency compares.
func uncomparable(s sealing.LimitSettings, kind sealing.DecisionKind, v *sealing.Money) error {
	switch {
	case !s.HasValueLimit(kind):
		return nil
	case v == nil:
		return errcode.New(errcode.EstimateRequired, "")
	case s.BaseCurrency == nil || v.Currency == nil || *v.Currency != *s.BaseCurrency:
		return errcode.New(errcode.CurrencyRateUnavailable, "")
	}
	return nil
}

// priceLimitApplies reports whether a price limit applies to the Tender at the approval of its compiled offer. A
// value limit that cannot be compared with the estimate applies (§2.12.4 step 4).
func priceLimitApplies(s sealing.LimitSettings, t lifecycle.Tender, risk *sealing.RiskRef) bool {
	estimate := decisionValue(t, sealing.KindBid, nil, nil)
	comparable := uncomparable(s, sealing.KindPrice, estimate) == nil
	for _, l := range s.Limits {
		if l.DecisionKind != sealing.KindPrice {
			continue
		}
		if l.MinValue != nil && !comparable {
			return true
		}
		var amount *string
		if estimate != nil {
			amount = &estimate.Amount
		}
		if limitApplies(l, amount, risk) {
			return true
		}
	}
	return false
}
