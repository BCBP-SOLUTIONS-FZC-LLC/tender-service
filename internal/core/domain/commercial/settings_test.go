package commercial

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apispec "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/api"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

func fields(bad []errcode.FieldError) []string {
	var out []string
	for _, b := range bad {
		out = append(out, b.Field)
	}
	return out
}

func TestBaseCurrencyIsThreeUpperCaseLetters(t *testing.T) {
	for _, tc := range []struct {
		value string
		bad   bool
	}{{"AED", false}, {"USD", false}, {"aed", true}, {"AE", true}, {"AEDX", true}, {"", true}, {"A1D", true}} {
		v := tc.value
		got := fields(SettingsPatch{BaseCurrency: &v}.Check())
		if tc.bad {
			assert.Equal(t, []string{SettingBaseCurrency}, got, "%q is refused (§5.2.6.7.2)", tc.value)
		} else {
			assert.Empty(t, got, "%q is a currency code", tc.value)
		}
	}
}

func TestBaseCurrencyChangeIsNamedAndHashed(t *testing.T) {
	aed, usd := "AED", "USD"
	cur := Settings{BaseCurrency: &aed}
	assert.Empty(t, SettingsPatch{BaseCurrency: &aed}.Changed(cur))
	assert.Equal(t, []string{SettingBaseCurrency}, SettingsPatch{BaseCurrency: &usd}.Changed(cur))
	assert.Equal(t, []string{SettingBaseCurrency}, SettingsPatch{BaseCurrency: &usd}.Changed(Settings{}), "a first value is a change")
	h, err := cur.ValueHash(SettingBaseCurrency)
	require.NoError(t, err)
	assert.Len(t, h, 64)
}

func TestApprovalLimitsAreChecked(t *testing.T) {
	dept := uuid.New()
	role := func(s string) *string { return &s }
	ok := ApprovalLimit{DecisionKind: "bid", MinValue: role("1000000.50"), ApproverRole: role("board-member_1")}
	tests := []struct {
		name   string
		limits []ApprovalLimit
		want   []string
	}{
		{"a role approver with a value", []ApprovalLimit{ok}, nil},
		{"a department approver with a score", []ApprovalLimit{{DecisionKind: "price", MinRiskScore: new(75.5), ApproverDepartmentID: &dept,
			ApproverRoleLevel: role("approver")}}, nil},
		{"both minimums", []ApprovalLimit{{DecisionKind: "contract_acceptance", MinValue: role("0"), MinRiskScore: new(0.0), ApproverRole: role("cfo")}}, nil},
		{"an empty list", nil, nil},
		{"an unknown kind", []ApprovalLimit{{DecisionKind: "reject", MinValue: role("1"), ApproverRole: role("cfo")}}, []string{"limits[0].decision_kind"}},
		{"no minimum", []ApprovalLimit{{DecisionKind: "bid", ApproverRole: role("cfo")}}, []string{"limits[0]"}},
		{"a negative value", []ApprovalLimit{{DecisionKind: "bid", MinValue: role("-5"), ApproverRole: role("cfo")}}, []string{"limits[0].min_value"}},
		{"a value that is no money", []ApprovalLimit{{DecisionKind: "bid", MinValue: role("12.345"), ApproverRole: role("cfo")}}, []string{"limits[0].min_value"}},
		{"a score over 100", []ApprovalLimit{{DecisionKind: "bid", MinRiskScore: new(100.1), ApproverRole: role("cfo")}}, []string{"limits[0].min_risk_score"}},
		{"a negative score", []ApprovalLimit{{DecisionKind: "bid", MinRiskScore: new(-1.0), ApproverRole: role("cfo")}}, []string{"limits[0].min_risk_score"}},
		{"no approver", []ApprovalLimit{{DecisionKind: "bid", MinValue: role("1")}}, []string{"limits[0]"}},
		{"two approvers", []ApprovalLimit{{DecisionKind: "bid", MinValue: role("1"), ApproverRole: role("cfo"), ApproverDepartmentID: &dept,
			ApproverRoleLevel: role("approver")}}, []string{"limits[0]"}},
		{"a department without a level", []ApprovalLimit{{DecisionKind: "bid", MinValue: role("1"), ApproverDepartmentID: &dept}}, []string{"limits[0]"}},
		{"a level without a department", []ApprovalLimit{{DecisionKind: "bid", MinValue: role("1"), ApproverRoleLevel: role("approver")}}, []string{"limits[0]"}},
		{"an unknown level", []ApprovalLimit{{DecisionKind: "bid", MinValue: role("1"), ApproverDepartmentID: &dept, ApproverRoleLevel: role("boss")}},
			[]string{"limits[0].approver_role_level"}},
		{"an empty role", []ApprovalLimit{{DecisionKind: "bid", MinValue: role("1"), ApproverRole: role("")}}, []string{"limits[0].approver_role"}},
		{"a role over 64", []ApprovalLimit{{DecisionKind: "bid", MinValue: role("1"), ApproverRole: role(strings.Repeat("a", 65))}},
			[]string{"limits[0].approver_role"}},
		{"a role of 64", []ApprovalLimit{{DecisionKind: "bid", MinValue: role("1"), ApproverRole: role(strings.Repeat("a", 64))}}, nil},
		{"a role with a capital", []ApprovalLimit{{DecisionKind: "bid", MinValue: role("1"), ApproverRole: role("Board")}}, []string{"limits[0].approver_role"}},
		{"a role with a space", []ApprovalLimit{{DecisionKind: "bid", MinValue: role("1"), ApproverRole: role("board member")}}, []string{"limits[0].approver_role"}},
		{"two faults in two limits", []ApprovalLimit{{DecisionKind: "x"}, {DecisionKind: "bid", MinValue: role("-1"), ApproverRole: role("cfo")}},
			[]string{"limits[0].decision_kind", "limits[0]", "limits[0]", "limits[1].min_value"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, fields(CheckLimits(tt.limits)))
		})
	}
	many := make([]ApprovalLimit, MaxApprovalLimits+1)
	for i := range many {
		many[i] = ok
	}
	assert.Empty(t, CheckLimits(many[:MaxApprovalLimits]), "a hundred limits fit")
	assert.Equal(t, []string{"limits"}, fields(CheckLimits(many)), "a hundred and one do not")
}

func TestContractPositionsAreChecked(t *testing.T) {
	pos := func(key, dir string, accepted float64, fallback *float64, unit *string) ContractPosition {
		return ContractPosition{FieldKey: key, Direction: dir, AcceptedBound: accepted, FallbackBound: fallback, Unit: unit}
	}
	tests := []struct {
		name string
		in   []ContractPosition
		want []string
	}{
		{"an at-most position with a looser fallback", []ContractPosition{pos("liability_cap", DirectionAtMost, 100, new(150.0), new("percent"))}, nil},
		{"an at-least position with a looser fallback", []ContractPosition{pos("warranty_months", DirectionAtLeast, 24, new(12.0), nil)}, nil},
		{"a fallback equal to the accepted bound", []ContractPosition{pos("a", DirectionAtMost, 5, new(5.0), nil)}, nil},
		{"no fallback", []ContractPosition{pos("a", DirectionAtLeast, 5, nil, nil)}, nil},
		{"an at-most fallback that is stricter", []ContractPosition{pos("a", DirectionAtMost, 100, new(50.0), nil)}, []string{"positions[0].fallback_bound"}},
		{"an at-least fallback that is stricter", []ContractPosition{pos("a", DirectionAtLeast, 12, new(24.0), nil)}, []string{"positions[0].fallback_bound"}},
		{"an unknown direction", []ContractPosition{pos("a", "around", 1, nil, nil)}, []string{"positions[0].direction"}},
		{"an empty field key", []ContractPosition{pos("", DirectionAtMost, 1, nil, nil)}, []string{"positions[0].field_key"}},
		{"a field key and a unit at their longest in characters of several bytes",
			[]ContractPosition{pos(strings.Repeat("ب", 200), DirectionAtMost, 1, nil, new(strings.Repeat("ب", 30)))}, nil},
		{"a field key over 200", []ContractPosition{pos(strings.Repeat("k", 201), DirectionAtMost, 1, nil, nil)}, []string{"positions[0].field_key"}},
		{"a unit over 30", []ContractPosition{pos("a", DirectionAtMost, 1, nil, new(strings.Repeat("u", 31)))}, []string{"positions[0].unit"}},
		{"a field named twice", []ContractPosition{pos("a", DirectionAtMost, 1, nil, nil), pos("a", DirectionAtLeast, 1, nil, nil)}, []string{"positions[1].field_key"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, fields(CheckPositions(tt.in)))
		})
	}
	many := make([]ContractPosition, MaxContractPositions+1)
	for i := range many {
		many[i] = pos(fmt.Sprintf("field_%d", i), DirectionAtMost, 1, nil, nil)
	}
	assert.Empty(t, CheckPositions(many[:MaxContractPositions]), "two hundred positions fit")
	assert.Equal(t, []string{"positions"}, fields(CheckPositions(many)), "two hundred and one do not")
}

func TestSettingsPatchRanges(t *testing.T) {
	tests := []struct {
		name  string
		patch SettingsPatch
		want  []string
	}{
		{"the lowest values", SettingsPatch{HandoverHoldDays: new(1), DeletedDocumentRetentionDays: new(1), RecordRetentionYears: new(1), WonReviewDays: new(1),
			DeadlineWarningDays: &[]int{1}}, nil},
		{"the highest values", SettingsPatch{HandoverHoldDays: new(365), DeletedDocumentRetentionDays: new(3650), RecordRetentionYears: new(50),
			WonReviewDays: new(3650), DeadlineWarningDays: &[]int{90, 80, 70, 60, 50}}, nil},
		{"no field", SettingsPatch{}, nil},
		{"hold days 0", SettingsPatch{HandoverHoldDays: new(0)}, []string{"handover_hold_days"}},
		{"hold days 366", SettingsPatch{HandoverHoldDays: new(366)}, []string{"handover_hold_days"}},
		{"retention days 0", SettingsPatch{DeletedDocumentRetentionDays: new(0)}, []string{"deleted_document_retention_days"}},
		{"retention years 0", SettingsPatch{RecordRetentionYears: new(0)}, []string{"record_retention_years"}},
		{"retention days 3651", SettingsPatch{DeletedDocumentRetentionDays: new(3651)}, []string{"deleted_document_retention_days"}},
		{"retention years 51", SettingsPatch{RecordRetentionYears: new(51)}, []string{"record_retention_years"}},
		{"won review days 0", SettingsPatch{WonReviewDays: new(0)}, []string{"won_review_days"}},
		{"no offsets", SettingsPatch{DeadlineWarningDays: &[]int{}}, []string{"deadline_warning_days"}},
		{"six offsets", SettingsPatch{DeadlineWarningDays: &[]int{1, 2, 3, 4, 5, 6}}, []string{"deadline_warning_days"}},
		{"an offset of 0", SettingsPatch{DeadlineWarningDays: &[]int{0, 3}}, []string{"deadline_warning_days"}},
		{"an offset of 91", SettingsPatch{DeadlineWarningDays: &[]int{91}}, []string{"deadline_warning_days"}},
		{"a repeated offset", SettingsPatch{DeadlineWarningDays: &[]int{7, 7}}, []string{"deadline_warning_days"}},
		{"two faults", SettingsPatch{HandoverHoldDays: new(0), WonReviewDays: new(5000)}, []string{"handover_hold_days", "won_review_days"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, fields(tt.patch.Check()))
		})
	}
}

func TestSettingsPatchChanges(t *testing.T) {
	cur := Settings{TwoPersonRule: true, HandoverHoldDays: 14, DeletedDocumentRetentionDays: 30, RecordRetentionYears: 7, WonReviewDays: 90,
		DeadlineWarningDays: []int{7, 3, 1}}
	p := SettingsPatch{TwoPersonRule: new(false), HandoverHoldDays: new(14), RecordRetentionYears: new(10), DeadlineWarningDays: &[]int{7, 3, 1}}
	assert.Equal(t, []string{SettingTwoPersonRule, SettingRecordRetentionYears}, p.Changed(cur), "a value equal to the stored one is no change")
	assert.Empty(t, SettingsPatch{}.Changed(cur))
	assert.Equal(t, []string{SettingDeadlineWarningDays}, SettingsPatch{DeadlineWarningDays: &[]int{7, 3}}.Changed(cur))
	assert.Equal(t, []string{SettingDeadlineWarningDays}, SettingsPatch{DeadlineWarningDays: &[]int{1, 3, 7}}.Changed(cur),
		"the offsets are a list, so another order is another value")

	for _, name := range []string{SettingTwoPersonRule, SettingHandoverHoldDays, SettingDeletedDocumentRetentionDays, SettingRecordRetentionYears,
		SettingWonReviewDays, SettingDeadlineWarningDays, SettingApprovalLimits, SettingContractPositions} {
		h, err := cur.ValueHash(name)
		require.NoError(t, err, name)
		assert.Len(t, h, 64, name)
	}
	_, err := cur.ValueHash("no_such_setting")
	assert.EqualError(t, err, `unknown setting "no_such_setting"`)
}

func TestSettingsPatchChanges_SingleSeniorApprover_IsChangedOnlyByAnotherValueAndHashesItsValue(t *testing.T) {
	off, on := Settings{}, Settings{SingleSeniorApprover: true}

	assert.Equal(t, []string{SettingSingleSeniorApprover}, SettingsPatch{SingleSeniorApprover: new(true)}.Changed(off), "off to on")
	assert.Equal(t, []string{SettingSingleSeniorApprover}, SettingsPatch{SingleSeniorApprover: new(false)}.Changed(on), "on to off")
	assert.Empty(t, SettingsPatch{SingleSeniorApprover: new(false)}.Changed(off), "the stored value again is no change")
	assert.Empty(t, SettingsPatch{SingleSeniorApprover: new(true)}.Changed(on))
	assert.Empty(t, SettingsPatch{}.Changed(on), "a patch that names nothing changes nothing")

	h, err := on.ValueHash(SettingSingleSeniorApprover)
	require.NoError(t, err)
	assert.Equal(t, evidence.HashText("true"), h)
	h, err = off.ValueHash(SettingSingleSeniorApprover)
	require.NoError(t, err)
	assert.Equal(t, evidence.HashText("false"), h)

	var p SettingsPatch
	require.NoError(t, json.Unmarshal([]byte(`{"single_senior_approver":true}`), &p))
	require.NotNil(t, p.SingleSeniorApprover, "the request body names the setting single_senior_approver")
	assert.True(t, *p.SingleSeniorApprover)
}

func TestSettingsPatchChanges_ReturnablesHardStop_IsChangedOnlyByAnotherValueAndHashesItsValue(t *testing.T) {
	off, on := Settings{}, Settings{ReturnablesHardStop: true}

	assert.Equal(t, []string{SettingReturnablesHardStop}, SettingsPatch{ReturnablesHardStop: new(true)}.Changed(off), "off to on")
	assert.Equal(t, []string{SettingReturnablesHardStop}, SettingsPatch{ReturnablesHardStop: new(false)}.Changed(on), "on to off")
	assert.Empty(t, SettingsPatch{ReturnablesHardStop: new(false)}.Changed(off), "the stored value again is no change")
	assert.Empty(t, SettingsPatch{ReturnablesHardStop: new(true)}.Changed(on))

	h, err := on.ValueHash(SettingReturnablesHardStop)
	require.NoError(t, err)
	assert.Equal(t, evidence.HashText("true"), h)
	h, err = off.ValueHash(SettingReturnablesHardStop)
	require.NoError(t, err)
	assert.Equal(t, evidence.HashText("false"), h)

	var p SettingsPatch
	require.NoError(t, json.Unmarshal([]byte(`{"returnables_hard_stop":true}`), &p))
	require.NotNil(t, p.ReturnablesHardStop, "the request body names the setting returnables_hard_stop")
	assert.True(t, *p.ReturnablesHardStop)
}

func TestExchangeRatesAreChecked(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	inr := ExchangeRate{Currency: "INR", Rate: "0.0441234567", AsOf: "2026-12-17", Source: "Finance, monthly table"}
	with := func(change func(*ExchangeRate)) []ExchangeRate {
		r := inr
		change(&r)
		return []ExchangeRate{r}
	}
	tests := []struct {
		name  string
		rates []ExchangeRate
		want  []string
	}{
		{"a rate", []ExchangeRate{inr}, nil},
		{"no rates", nil, nil},
		{"tomorrow's date, already reached east of the server", with(func(r *ExchangeRate) { r.AsOf = "2026-12-18" }), nil},
		{"a currency in small letters", with(func(r *ExchangeRate) { r.Currency = "inr" }), []string{"rates[0].currency"}},
		{"the base currency itself", with(func(r *ExchangeRate) { r.Currency = "AED" }), []string{"rates[0].currency"}},
		{"a currency twice", []ExchangeRate{inr, inr}, []string{"rates[1].currency"}},
		{"a rate of zero", with(func(r *ExchangeRate) { r.Rate = "0.00" }), []string{"rates[0].rate"}},
		{"a negative rate", with(func(r *ExchangeRate) { r.Rate = "-1" }), []string{"rates[0].rate"}},
		{"a rate with eleven decimals", with(func(r *ExchangeRate) { r.Rate = "0.12345678901" }), []string{"rates[0].rate"}},
		{"a rate written as a fraction", with(func(r *ExchangeRate) { r.Rate = "1/3" }), []string{"rates[0].rate"}},
		{"a date that does not exist", with(func(r *ExchangeRate) { r.AsOf = "2026-02-30" }), []string{"rates[0].as_of"}},
		{"a date that has not come", with(func(r *ExchangeRate) { r.AsOf = "2026-12-19" }), []string{"rates[0].as_of"}},
		{"a blank source", with(func(r *ExchangeRate) { r.Source = " " }), []string{"rates[0].source"}},
		{"a source over 200 characters", with(func(r *ExchangeRate) { r.Source = strings.Repeat("ب", 201) }), []string{"rates[0].source"}},
		{"a source with a line break", with(func(r *ExchangeRate) { r.Source = "a\nb" }), []string{"rates[0].source"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, fields(CheckRates(tc.rates, new("AED"), now)), "§7.6.14 step 19")
		})
	}
	assert.Equal(t, []string{"base_currency"}, fields(CheckRates([]ExchangeRate{inr}, nil, now)), "a rate means nothing before the base currency is set")
	assert.Empty(t, CheckRates(nil, nil, now))
	assert.Equal(t, []string{"rates"}, fields(CheckRates(make([]ExchangeRate, MaxExchangeRates+1), new("AED"), now)))
}

func TestABaseCurrencyChangeEmptiesTheRates(t *testing.T) {
	cur := Settings{BaseCurrency: new("AED"), ExchangeRates: []ExchangeRate{{Currency: "INR", Rate: "0.044"}}}
	assert.Equal(t, []string{SettingBaseCurrency, SettingExchangeRates}, SettingsPatch{BaseCurrency: new("USD")}.Changed(cur),
		"a rate into the old base currency is wrong for the new one")
	assert.Empty(t, SettingsPatch{BaseCurrency: new("AED")}.Changed(cur))
	assert.Equal(t, []string{SettingBaseCurrency}, SettingsPatch{BaseCurrency: new("USD")}.Changed(Settings{BaseCurrency: new("AED")}))
	h, err := Settings{}.ValueHash(SettingExchangeRates)
	require.NoError(t, err)
	assert.Equal(t, evidence.HashText("[]"), h)
}

func TestEmptyListsAnswerAsLists(t *testing.T) {
	assert.Equal(t, []int{}, OrEmpty[int](nil), "no list is an empty list, never null")
	assert.Equal(t, []int{1}, OrEmpty([]int{1}))
}

func TestFieldAtNamesAnEntryField(t *testing.T) {
	assert.Equal(t, "limits[2].decision_kind", FieldAt("limits", 2, "decision_kind"))
}

func TestValueHashIsTheHashOfTheCanonicalValue(t *testing.T) {
	a := Settings{ContractPositions: []ContractPosition{{FieldKey: "a", Direction: DirectionAtMost, AcceptedBound: 1.5}}, TwoPersonRule: true}
	b := a
	ha, err := a.ValueHash(SettingContractPositions)
	require.NoError(t, err)
	hb, _ := b.ValueHash(SettingContractPositions)
	assert.Equal(t, ha, hb)
	b.ContractPositions = []ContractPosition{{FieldKey: "a", Direction: DirectionAtMost, AcceptedBound: 2}}
	hb, _ = b.ValueHash(SettingContractPositions)
	assert.NotEqual(t, ha, hb)
	// The hash of the bare value true is the SHA-256 of its canonical form.
	h, err := a.ValueHash(SettingTwoPersonRule)
	require.NoError(t, err)
	assert.Equal(t, evidence.HashText("true"), h)
	empty, _ := Settings{}.ValueHash(SettingApprovalLimits)
	assert.Equal(t, evidence.HashText("[]"), empty, "no limits hash as an empty list, not null")
}

var standardKeys = []string{"staff_time", "consultants", "printing_courier", "bonds", "materials", "equipment", "other"}

func categoryEntry(key, label string, active bool) BidCostCategoryEntry {
	return BidCostCategoryEntry{Key: &key, Label: &label, Active: &active}
}

func categoryPatch(entries ...BidCostCategoryEntry) SettingsPatch {
	return SettingsPatch{BidCostCategories: &entries}
}

func TestBidCostCategoriesAreChecked(t *testing.T) {
	stored := Settings{BidCostCategories: []BidCostCategory{{Key: "legal", Label: "Legal", Active: true}}}
	twenty := make([]BidCostCategoryEntry, 20)
	for i := range twenty {
		twenty[i] = categoryEntry(fmt.Sprintf("k%02d", i), fmt.Sprintf("Label %d", i), true)
	}
	missing := BidCostCategoryEntry{Label: new("L"), Active: new(true)}
	cases := map[string]struct {
		patch SettingsPatch
		cur   Settings
		want  []string
	}{
		"an empty list on an empty list":     {categoryPatch(), Settings{}, nil},
		"a valid list":                       {categoryPatch(categoryEntry("legal", "Legal", true), categoryEntry("audit_fees", "Audit fees", false)), stored, nil},
		"a key of 64 characters":             {categoryPatch(categoryEntry("a"+strings.Repeat("b", 63), "L", true)), Settings{}, nil},
		"a key of 65 characters":             {categoryPatch(categoryEntry("a"+strings.Repeat("b", 64), "L", true)), Settings{}, []string{"bid_cost_categories[0].key"}},
		"a key with an upper-case letter":    {categoryPatch(categoryEntry("Legal", "L", true)), Settings{}, []string{"bid_cost_categories[0].key"}},
		"a key that starts with a digit":     {categoryPatch(categoryEntry("1legal", "L", true)), Settings{}, []string{"bid_cost_categories[0].key"}},
		"an empty key":                       {categoryPatch(categoryEntry("", "L", true)), Settings{}, []string{"bid_cost_categories[0].key"}},
		"a standard key":                     {categoryPatch(categoryEntry("bonds", "Bonds", true)), Settings{}, []string{"bid_cost_categories[0].key"}},
		"a repeated key":                     {categoryPatch(categoryEntry("a", "A", true), categoryEntry("a", "B", true)), Settings{}, []string{"bid_cost_categories[1].key"}},
		"an empty label":                     {categoryPatch(categoryEntry("a", "", true)), Settings{}, []string{"bid_cost_categories[0].label"}},
		"a label of spaces":                  {categoryPatch(categoryEntry("a", "   ", true)), Settings{}, []string{"bid_cost_categories[0].label"}},
		"a label of 100 characters":          {categoryPatch(categoryEntry("a", strings.Repeat("é", 100), true)), Settings{}, nil},
		"a label of 101 characters":          {categoryPatch(categoryEntry("a", strings.Repeat("é", 101), true)), Settings{}, []string{"bid_cost_categories[0].label"}},
		"a label with a control character":   {categoryPatch(categoryEntry("a", "A\x07B", true)), Settings{}, []string{"bid_cost_categories[0].label"}},
		"a label repeated in another case":   {categoryPatch(categoryEntry("a", "Legal", true), categoryEntry("b", " LEGAL ", true)), Settings{}, []string{"bid_cost_categories[1].label"}},
		"20 entries":                         {categoryPatch(twenty...), Settings{}, nil},
		"21 entries":                         {categoryPatch(append(twenty, categoryEntry("extra", "Extra", true))...), Settings{}, []string{"bid_cost_categories"}},
		"a stored key left out":              {categoryPatch(categoryEntry("audit_fees", "Audit fees", true)), stored, []string{"bid_cost_categories"}},
		"an empty list over a stored key":    {categoryPatch(), stored, []string{"bid_cost_categories"}},
		"a retired stored key kept retired":  {categoryPatch(categoryEntry("legal", "Legal", false)), stored, nil},
		"an entry with no key":               {categoryPatch(missing), Settings{}, []string{"bid_cost_categories[0].key"}},
		"an entry with no label or active":   {categoryPatch(BidCostCategoryEntry{Key: new("a")}), Settings{}, []string{"bid_cost_categories[0].label", "bid_cost_categories[0].active"}},
		"several breaches, each named":       {categoryPatch(categoryEntry("bonds", "", true), categoryEntry("a", "A", true), categoryEntry("a", "a", true)), Settings{}, []string{"bid_cost_categories[0].key", "bid_cost_categories[0].label", "bid_cost_categories[2].key", "bid_cost_categories[2].label"}},
		"a patch that omits the list":        {SettingsPatch{}, stored, nil},
		"a stored key left out and a breach": {categoryPatch(categoryEntry("Bad", "L", true)), stored, []string{"bid_cost_categories[0].key", "bid_cost_categories"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, fields(tc.patch.CheckBidCostCategories(tc.cur, standardKeys)))
		})
	}
}

func TestBidCostCategoriesChange(t *testing.T) {
	cur := Settings{BidCostCategories: []BidCostCategory{{Key: "legal", Label: "Legal", Active: true}, {Key: "audit", Label: "Audit", Active: true}}}
	same := categoryPatch(categoryEntry("legal", "Legal", true), categoryEntry("audit", "Audit", true))
	assert.Empty(t, same.Changed(cur), "an equal list changes nothing")
	assert.Empty(t, categoryPatch(categoryEntry("legal", " Legal ", true), categoryEntry("audit", "Audit", true)).Changed(cur), "trimming happens before the comparison")
	assert.Empty(t, SettingsPatch{}.Changed(cur), "an omitted list keeps the stored one")
	assert.Equal(t, []string{SettingBidCostCategories}, categoryPatch(categoryEntry("legal", "Law", true), categoryEntry("audit", "Audit", true)).Changed(cur), "a label rename")
	assert.Equal(t, []string{SettingBidCostCategories}, categoryPatch(categoryEntry("legal", "Legal", false), categoryEntry("audit", "Audit", true)).Changed(cur), "a retirement")
	assert.Equal(t, []string{SettingBidCostCategories}, categoryPatch(categoryEntry("audit", "Audit", true), categoryEntry("legal", "Legal", true)).Changed(cur), "the same entries in another order")
	assert.Equal(t, []string{SettingBidCostCategories}, categoryPatch(append(*same.BidCostCategories, categoryEntry("tax", "Tax", true))...).Changed(cur), "an added entry")

	assert.Equal(t, []BidCostCategory{{Key: "legal", Label: "Legal", Active: true}}, categoryPatch(categoryEntry("legal", "  Legal ", true)).NewBidCostCategories())
	assert.Equal(t, []BidCostCategory{}, categoryPatch().NewBidCostCategories(), "an empty list is a list")
	assert.Nil(t, SettingsPatch{}.NewBidCostCategories())
}

func TestBidCostCategoriesValueHash(t *testing.T) {
	h, err := Settings{}.ValueHash(SettingBidCostCategories)
	require.NoError(t, err)
	assert.Equal(t, evidence.HashText("[]"), h, "no categories hash as an empty list, not null")
	h, err = Settings{BidCostCategories: []BidCostCategory{{Key: "legal", Label: "Legal", Active: true}}}.ValueHash(SettingBidCostCategories)
	require.NoError(t, err)
	assert.Equal(t, evidence.HashText(`[{"active":true,"key":"legal","label":"Legal"}]`), h, "the canonical form sorts the keys")
}

func waiverReason(s string) *string { return &s }

func waiverBool(b bool) *bool { return &b }

func TestSettingsPatchCheckReason(t *testing.T) {
	cases := []struct {
		name   string
		ruleOn bool
		patch  SettingsPatch
		want   []string
	}{
		{name: "a switch-off without a reason", ruleOn: true, patch: SettingsPatch{TwoPersonRule: waiverBool(false)},
			want: []string{FieldTwoPersonRuleOffReason}},
		{name: "a switch-off with an empty reason", ruleOn: true,
			patch: SettingsPatch{TwoPersonRule: waiverBool(false), TwoPersonRuleOffReason: waiverReason("")},
			want:  []string{FieldTwoPersonRuleOffReason}},
		{name: "a switch-off with a reason of 2001 characters", ruleOn: true,
			patch: SettingsPatch{TwoPersonRule: waiverBool(false), TwoPersonRuleOffReason: waiverReason(strings.Repeat("a", 2001))},
			want:  []string{FieldTwoPersonRuleOffReason}},
		{name: "a switch-off with a reason of one character", ruleOn: true,
			patch: SettingsPatch{TwoPersonRule: waiverBool(false), TwoPersonRuleOffReason: waiverReason("x")}},
		{name: "a switch-off with a reason of 2000 characters", ruleOn: true,
			patch: SettingsPatch{TwoPersonRule: waiverBool(false), TwoPersonRuleOffReason: waiverReason(strings.Repeat("a", 2000))}},
		{name: "a reason of 2000 characters that take more than 2000 bytes counts characters", ruleOn: true,
			patch: SettingsPatch{TwoPersonRule: waiverBool(false), TwoPersonRuleOffReason: waiverReason(strings.Repeat("é", 2000))}},
		{name: "a patch that finds the rule already off and carries a reason is no switch-off", ruleOn: false,
			patch: SettingsPatch{TwoPersonRule: waiverBool(false), TwoPersonRuleOffReason: waiverReason("again")},
			want:  []string{FieldTwoPersonRuleOffReason}},
		{name: "a patch that finds the rule already off and carries no reason", ruleOn: false,
			patch: SettingsPatch{TwoPersonRule: waiverBool(false)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.True(t, tc.patch.SetsRuleOff())
			assert.Equal(t, tc.want, fields(tc.patch.CheckReason(Settings{TwoPersonRule: tc.ruleOn})))
		})
	}
}

func TestSettingsPatchCheckRefusesAReasonOutsideASwitchOff(t *testing.T) {
	cases := []struct {
		name  string
		patch SettingsPatch
		want  []string
	}{
		{name: "a reason with the rule set on", patch: SettingsPatch{TwoPersonRule: waiverBool(true), TwoPersonRuleOffReason: waiverReason("why")},
			want: []string{FieldTwoPersonRuleOffReason}},
		{name: "a reason with no rule setting", patch: SettingsPatch{TwoPersonRuleOffReason: waiverReason("why")},
			want: []string{FieldTwoPersonRuleOffReason}},
		{name: "a reason beside another failing setting names both", patch: SettingsPatch{HandoverHoldDays: waiverInt(0), TwoPersonRuleOffReason: waiverReason("why")},
			want: []string{SettingHandoverHoldDays, FieldTwoPersonRuleOffReason}},
		{name: "no reason", patch: SettingsPatch{TwoPersonRule: waiverBool(true)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, fields(tc.patch.Check()))
		})
	}
}

func waiverInt(n int) *int { return &n }

func TestExchangeRatesChangedEventCarriesTheRatesWithoutTheirSource(t *testing.T) {
	base := "AED"
	at := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	rates := []ExchangeRate{{Currency: "USD", Rate: "3.6725", AsOf: "2026-12-19", Source: "Finance, daily table"}}
	got := ExchangeRatesChangedEvent(&base, rates, 7, at)
	raw, err := json.Marshal(got)
	require.NoError(t, err)
	assert.JSONEq(t, `{"base_currency":"AED","rates":[{"currency":"USD","rate":"3.6725","as_of":"2026-12-19"}],
		"settings_version":7,"changed_at":"2026-12-20T09:00:00Z"}`, string(raw), "the source text is never carried (§6.2.1.37)")

	none, err := json.Marshal(ExchangeRatesChangedEvent(nil, nil, 2, at))
	require.NoError(t, err)
	assert.JSONEq(t, `{"base_currency":null,"rates":[],"settings_version":2,"changed_at":"2026-12-20T09:00:00Z"}`, string(none),
		"no base currency is null and no rates an empty list")
}

func TestExchangeRatesChangedIsAnAsyncAPIMessage(t *testing.T) {
	messages, err := apispec.Messages()
	require.NoError(t, err)
	assert.True(t, messages[EventExchangeRatesChanged], "%s is not a message of api/asyncapi.yaml", EventExchangeRatesChanged)
}

func TestSettingChangedFactsFitTheirShape(t *testing.T) {
	d := evidence.Draft{ID: uuid.New(), TenantID: uuid.New(), ChainKey: uuid.New(), OccurredAt: time.Now(), EntryType: EntrySettingChanged,
		Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: uuid.New()}, Payload: ChangedFacts(SettingWonReviewDays, 4, strings.Repeat("a", 64))}
	require.NoError(t, evidence.Validate(d))
	assert.Equal(t, int64(4), d.Payload["record_version"])
	assert.Equal(t, SettingWonReviewDays, d.Payload["setting"])
}
