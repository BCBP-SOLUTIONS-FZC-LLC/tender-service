package sealing

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

func TestHasRiskLimit_OnlyALimitOfTheKindWithAMinimumScoreCounts(t *testing.T) {
	score, min := 50.0, "1000"
	s := LimitSettings{Limits: []ApprovalLimit{
		{DecisionKind: KindBid, MinValue: &min},
		{DecisionKind: KindPrice, MinRiskScore: &score},
	}}
	assert.True(t, s.HasRiskLimit(KindPrice), "a score limit of the kind")
	assert.False(t, s.HasRiskLimit(KindBid), "a value-only limit")
	assert.False(t, s.HasRiskLimit(KindContractAcceptance), "no limit of the kind")
}

func TestHasLimit_AnyLimitOfTheKindCounts(t *testing.T) {
	s := LimitSettings{Limits: []ApprovalLimit{
		{DecisionKind: KindPrice, MinValue: new("1000")},
		{DecisionKind: KindContractAcceptance, MinRiskScore: new(50.0)},
	}}
	assert.True(t, s.HasLimit(KindPrice), "a value limit")
	assert.True(t, s.HasLimit(KindContractAcceptance), "a score limit")
	assert.False(t, s.HasLimit(KindBid), "no limit of the kind")
}

func TestToBase_AnAmountIsConvertedAtTheCompanysRate(t *testing.T) {
	inr := ExchangeRate{Currency: "INR", Rate: "0.044", AsOf: "2026-12-01", Source: "Finance"}
	third := ExchangeRate{Currency: "JPY", Rate: "0.02345678", AsOf: "2026-12-01", Source: "Finance"}
	broken := ExchangeRate{Currency: "USD", Rate: "0", AsOf: "2026-12-01", Source: "Finance"}
	s := LimitSettings{BaseCurrency: new("AED"), Rates: []ExchangeRate{inr, third, broken}}
	tests := []struct {
		name string
		s    LimitSettings
		v    Money
		want *Converted
	}{
		{"the base currency needs no rate", s, Money{"5000000.00", new("AED")}, &Converted{Amount: "5000000.00", Currency: "AED"}},
		{"another currency at its rate", s, Money{"50000000", new("INR")}, &Converted{Amount: "2200000.00", Currency: "AED", Rate: &inr}},
		{"the amount is rounded to two decimals", s, Money{"100", new("JPY")}, &Converted{Amount: "2.35", Currency: "AED", Rate: &third}},
		{"a currency with no rate", s, Money{"5", new("EUR")}, nil},
		{"a rate that is not above zero", s, Money{"5", new("USD")}, nil},
		{"an amount that is no number", s, Money{"a lot", new("INR")}, nil},
		{"an amount with no currency", s, Money{Amount: "5"}, nil},
		{"no base currency", LimitSettings{Rates: s.Rates}, Money{"5", new("INR")}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := tc.s.ToBase(tc.v)
			if tc.want == nil {
				assert.False(t, ok, "§2.12.2: a value that cannot be compared is never passed as one that can")
				return
			}
			assert.True(t, ok)
			assert.Equal(t, *tc.want, got)
		})
	}
}

func TestLegalOutcomesAreTheSixteenPairs(t *testing.T) {
	legal := map[DecisionKind][]string{
		KindReject: {"reject"}, KindBid: {"bid"}, KindNoBid: {"no_bid"}, KindWithdraw: {"withdraw"},
		KindEOIResponse: {"respond", "decline"}, KindPrequalificationPursue: {"pursue", "decline"}, KindStrategyApproval: {"approved"},
		KindVendorSelection: {"selected"}, KindPrice: {"approved"}, KindValidityExtension: {"accept", "refuse"},
		KindRevisedOffer: {"make", "decline"}, KindContractAcceptance: {"accept"},
	}
	n := 0
	for kind, outcomes := range legal {
		for _, o := range outcomes {
			assert.True(t, LegalOutcome(kind, o), "%s %s", kind, o)
			n++
		}
	}
	assert.Equal(t, 16, n)
	assert.False(t, LegalOutcome(KindBid, "no_bid"))
	assert.False(t, LegalOutcome(KindPrice, "accept"))
	assert.False(t, LegalOutcome("other", "bid"))
}

func TestKindStates(t *testing.T) {
	cases := []struct {
		kind    DecisionKind
		allowed []lifecycle.State
	}{
		{KindReject, []lifecycle.State{lifecycle.StateReceived}},
		{KindBid, []lifecycle.State{lifecycle.StateAssessing}},
		{KindNoBid, []lifecycle.State{lifecycle.StateAssessing}},
		{KindEOIResponse, []lifecycle.State{lifecycle.StateAssessing}},
		{KindPrequalificationPursue, []lifecycle.State{lifecycle.StateAssessing}},
		{KindWithdraw, []lifecycle.State{lifecycle.StateReceived, lifecycle.StateAssessing, lifecycle.StateActive, lifecycle.StateSubmitted,
			lifecycle.StateWon, lifecycle.StateOnHold}},
		{KindStrategyApproval, []lifecycle.State{lifecycle.StateActive}},
		{KindVendorSelection, []lifecycle.State{lifecycle.StateActive}},
		{KindPrice, []lifecycle.State{lifecycle.StateActive}},
		{KindValidityExtension, []lifecycle.State{lifecycle.StateSubmitted}},
		{KindRevisedOffer, []lifecycle.State{lifecycle.StateSubmitted}},
		{KindContractAcceptance, []lifecycle.State{lifecycle.StateWon}},
	}
	all := []lifecycle.State{lifecycle.StateReceived, lifecycle.StateAssessing, lifecycle.StateRejected, lifecycle.StateDeclined,
		lifecycle.StateActive, lifecycle.StateSubmitted, lifecycle.StateWon, lifecycle.StateContracted, lifecycle.StateLost,
		lifecycle.StateLapsed, lifecycle.StateWithdrawn, lifecycle.StateOnHold}
	for _, c := range cases {
		for _, s := range all {
			want := false
			for _, a := range c.allowed {
				want = want || a == s
			}
			assert.Equal(t, want, AllowedIn(c.kind, s), "%s in %s (§7.4.2 step 9)", c.kind, s)
		}
	}
}

func TestSlotMatching(t *testing.T) {
	dept := uuid.New()
	role, reviewer := "board", "reviewer"
	bySlot := Slot{ApproverRole: &role}
	byDept := Slot{DepartmentID: &dept, RoleLevel: &reviewer}
	assert.True(t, bySlot.Matches([]string{"tender_admin", "board"}, nil), "a role slot matches the role")
	assert.False(t, bySlot.Matches([]string{"tender_admin"}, map[uuid.UUID]int{dept: 3}))
	assert.True(t, byDept.Matches(nil, map[uuid.UUID]int{dept: 2}), "the named level")
	assert.True(t, byDept.Matches(nil, map[uuid.UUID]int{dept: 3}), "a higher level (§7.4.6 step 6)")
	assert.False(t, byDept.Matches(nil, map[uuid.UUID]int{dept: 1}), "a lower level")
	assert.False(t, byDept.Matches([]string{"board"}, map[uuid.UUID]int{uuid.New(): 3}), "another department")
	assert.False(t, Slot{}.Matches([]string{"board"}, nil), "a slot with neither")
}

func TestSlotMatching_UnknownLevel_MatchesNobody(t *testing.T) {
	dept := uuid.New()
	level := "director"
	slot := Slot{DepartmentID: &dept, RoleLevel: &level}
	assert.False(t, slot.Matches(nil, map[uuid.UUID]int{dept: 3}), "a level outside preparator, reviewer and approver matches nobody")
	assert.False(t, slot.Matches(nil, map[uuid.UUID]int{}), "a caller with no level in the department does not match an unknown level")
}

func TestStepResultKeys(t *testing.T) {
	for kind, key := range map[DecisionKind]string{KindBid: "bid_decision", KindNoBid: "bid_decision", KindEOIResponse: "eoi_decision",
		KindPrequalificationPursue: "prequalification_decision", KindStrategyApproval: "strategy_decision",
		KindVendorSelection: "vendor_selection_decision", KindPrice: "price_decision", KindValidityExtension: "validity_extension_decision",
		KindRevisedOffer: "revised_offer_decision", KindContractAcceptance: "contract_decision"} {
		got, ok := StepResultKey(kind)
		assert.True(t, ok, kind)
		assert.Equal(t, key, got, kind)
	}
	for _, kind := range []DecisionKind{KindReject, KindWithdraw} {
		_, ok := StepResultKey(kind)
		assert.False(t, ok, "%s has no workflow step", kind)
	}
}
