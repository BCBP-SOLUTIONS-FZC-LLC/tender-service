package sealing

import (
	"context"
	"math/big"
	"slices"
	"strconv"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	portseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/sealing"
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
	case kind == sealing.KindContractAcceptance:
		return award
	case kind != sealing.KindBid, t.EstimatedValue == nil:
		return nil
	}
	return &sealing.Money{Amount: *t.EstimatedValue, Currency: t.EstimatedValueCurrency}
}

// comparedValue answers the value in the base currency that the kind's value limits compare, nil when the kind has none,
// and refuses a value that is missing or cannot be converted, so no value limit is skipped (§2.12.2). It runs before the
// decision's transaction, because the source of the rate may be a peer.
func comparedValue(ctx context.Context, rates portseal.RateSource, s sealing.LimitSettings, kind sealing.DecisionKind, v *sealing.Money) (*sealing.Converted, error) {
	switch {
	case !s.HasValueLimit(kind):
		return nil, nil
	case v == nil && kind == sealing.KindContractAcceptance:
		return nil, errcode.New(errcode.ContractValueRequired, "")
	case v == nil:
		return nil, errcode.New(errcode.EstimateRequired, "")
	case s.BaseCurrency == nil || v.Currency == nil:
		return nil, errcode.New(errcode.CurrencyRateUnavailable, "")
	case *v.Currency == *s.BaseCurrency:
		return &sealing.Converted{Amount: v.Amount, Currency: *s.BaseCurrency}, nil
	}
	rate, err := rates.Rate(ctx, s, *v.Currency)
	if err != nil {
		return nil, err
	}
	if rate == nil {
		return nil, errcode.New(errcode.CurrencyRateUnavailable, "")
	}
	got, ok := rate.Convert(v.Amount, *s.BaseCurrency)
	if !ok {
		return nil, errcode.New(errcode.CurrencyRateUnavailable, "")
	}
	return &got, nil
}

// tenantRates answers the rates the company entered in its own settings (§2.18.9).
type tenantRates struct{}

func (tenantRates) Rate(_ context.Context, s sealing.LimitSettings, currency string) (*sealing.ExchangeRate, error) {
	i := slices.IndexFunc(s.Rates, func(r sealing.ExchangeRate) bool { return r.Currency == currency })
	if i < 0 {
		return nil, nil
	}
	used := s.Rates[i]
	return &used, nil
}

// limitApplies holds when the value is above the limit's value or the latest score is above its score (§2.18.9).
func limitApplies(l sealing.ApprovalLimit, value *sealing.Converted, risk *sealing.RiskRef) bool {
	if l.MinValue != nil && value != nil {
		v, okV := new(big.Rat).SetString(value.Amount)
		m, okM := new(big.Rat).SetString(*l.MinValue)
		if okV && okM && v.Cmp(m) > 0 {
			return true
		}
	}
	if l.MinRiskScore != nil && risk != nil {
		if score, err := strconv.ParseFloat(risk.Score, 64); err == nil && score > *l.MinRiskScore {
			return true
		}
	}
	return false
}

// limitNames holds when the limit's approver is the slot's: the same role, or the same department and level.
func limitNames(l sealing.ApprovalLimit, s sealing.Slot) bool {
	return equalPtr(l.ApproverRole, s.ApproverRole) && equalPtr(l.ApproverDepartmentID, s.DepartmentID) && equalPtr(l.ApproverRoleLevel, s.RoleLevel)
}

func equalPtr[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// riskProfileRequired answers the refusal of a decision taken with no Risk Profile version while a limit of its kind
// has a minimum risk score, so no risk-score limit is skipped (§2.12.2).
func riskProfileRequired(s sealing.LimitSettings, kind sealing.DecisionKind, risk *sealing.RiskRef) error {
	if risk == nil && s.HasRiskLimit(kind) {
		return errcode.New(errcode.RiskProfileRequired, "")
	}
	return nil
}
