package sealing

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
)

func riskRules(factors ...profile.RiskFactor) profile.RiskRules {
	return profile.RiskRules{RuleVersion: "r1", BidThreshold: 40, Factors: factors}
}

func TestScoreRiskBands(t *testing.T) {
	positions := []ContractPosition{
		{FieldKey: "payment_days", Direction: DirectionAtMost, AcceptedBound: 60, FallbackBound: ptr(90.0)},
		{FieldKey: "warranty_months", Direction: DirectionAtLeast, AcceptedBound: 24, FallbackBound: ptr(12.0)},
		{FieldKey: "ld_percent", Direction: DirectionAtMost, AcceptedBound: 5},
	}
	tests := []struct {
		name  string
		field string
		value any
		want  float64
	}{
		{"within the accepted bound", "payment_days", 45.0, 0},
		{"on the accepted bound", "payment_days", 60.0, 0},
		{"beyond accepted, within fallback", "payment_days", "75", 50},
		{"on the fallback bound", "payment_days", 90.0, 50},
		{"beyond both bounds", "payment_days", 120.0, 100},
		{"at_least within the accepted bound", "warranty_months", 36.0, 0},
		{"at_least within the fallback", "warranty_months", 18.0, 50},
		{"at_least beyond both", "warranty_months", 6.0, 100},
		{"no fallback: beyond accepted is beyond both", "ld_percent", 7.0, 100},
		{"a field with no position", "other", 1000.0, 0},
		{"a json number", "payment_days", json.Number("200"), 100},
	}
	for _, tt := range tests {
		got := ScoreRisk(RiskInputs{Rules: riskRules(profile.RiskFactor{Key: "f", FieldKeys: []string{tt.field}, Weight: 1}),
			Values: map[string]any{tt.field: tt.value}, Positions: positions})
		assert.InDelta(t, tt.want, got.Score, 0, tt.name)
		assert.InDelta(t, tt.want, got.Factors[0].Score, 0, tt.name)
	}
}

func TestScoreRiskWorstFieldWeightedMeanAndNotes(t *testing.T) {
	dev := uuid.New()
	rules := riskRules(
		profile.RiskFactor{Key: "payment", FieldKeys: []string{"payment_days", "retention_days"}, Weight: 3},
		profile.RiskFactor{Key: "warranty", FieldKeys: []string{"warranty_months"}, Weight: 1},
		profile.RiskFactor{Key: "unread", FieldKeys: []string{"ld_percent"}, Weight: 2},
	)
	got := ScoreRisk(RiskInputs{
		Rules:  rules,
		Values: map[string]any{"payment_days": 75.0, "retention_days": 200.0, "warranty_months": 30.0, "ld_percent": "ten percent"},
		Positions: []ContractPosition{
			{FieldKey: "payment_days", Direction: DirectionAtMost, AcceptedBound: 60, FallbackBound: ptr(90.0)},
			{FieldKey: "retention_days", Direction: DirectionAtMost, AcceptedBound: 30, FallbackBound: ptr(60.0)},
			{FieldKey: "warranty_months", Direction: DirectionAtLeast, AcceptedBound: 24},
			{FieldKey: "ld_percent", Direction: DirectionAtMost, AcceptedBound: 5},
		},
		Deviations: []Deviation{{ID: dev, FieldKey: "payment_days"}, {ID: uuid.New()}},
	})
	require.Len(t, got.Factors, 3)
	assert.InDelta(t, 100, got.Factors[0].Score, 0, "a factor scores as its worst field")
	assert.Equal(t, []uuid.UUID{dev}, got.Factors[0].DeviationIDs, "a deviation names the factor that reads its field")
	assert.InDelta(t, 0, got.Factors[1].Score, 0)
	assert.InDelta(t, 0, got.Factors[2].Score, 0, "an unreadable value scores 0")
	assert.Equal(t, []string{"the value of ld_percent is not a number"}, got.Factors[2].Notes)
	assert.InDelta(t, 50, got.Score, 0, "(3*100 + 1*0 + 2*0) / 6, to two decimals")
	assert.Equal(t, "50.00", FormatScore(got.Score))
	assert.True(t, RecommendBid(40, 40), "at the threshold bids")
	assert.False(t, RecommendBid(40.01, 40))
}

func TestScoreRiskScoresAFieldNotFoundAsUnknownRisk(t *testing.T) {
	rules := riskRules(
		profile.RiskFactor{Key: "payment", FieldKeys: []string{"payment_days", "retention_days"}, Weight: 1},
		profile.RiskFactor{Key: "liability", FieldKeys: []string{"ld_percent"}, Weight: 1},
	)
	positions := []ContractPosition{
		{FieldKey: "payment_days", Direction: DirectionAtMost, AcceptedBound: 60, FallbackBound: ptr(90.0)},
		{FieldKey: "retention_days", Direction: DirectionAtMost, AcceptedBound: 30},
		{FieldKey: "ld_percent", Direction: DirectionAtMost, AcceptedBound: 5},
	}
	got := ScoreRisk(RiskInputs{Rules: rules, Values: map[string]any{"payment_days": 45.0, "ld_percent": 120.0}, Positions: positions})
	require.Len(t, got.Factors, 2)
	assert.InDelta(t, 50, got.Factors[0].Score, 0, "a term the extraction did not find scores 50 (§7.4.20 step 7)")
	assert.Equal(t, []string{"retention_days was not found"}, got.Factors[0].Notes)
	assert.InDelta(t, 100, got.Factors[1].Score, 0, "a worse field found still wins")
	assert.InDelta(t, 75, got.Score, 0)

	none := ScoreRisk(RiskInputs{Rules: rules, Positions: positions})
	assert.InDelta(t, 50, none.Score, 0, "nothing found is an unknown risk, not no risk")
}

func TestScoreRisk_FieldThatDoesNotApply_ScoresZeroAndIsNoted(t *testing.T) {
	rules := riskRules(profile.RiskFactor{Key: "bonds", FieldKeys: []string{"bond_percent", "advance_percent"}, Weight: 1})
	positions := []ContractPosition{{FieldKey: "bond_percent", Direction: DirectionAtMost, AcceptedBound: 10}}

	all := ScoreRisk(RiskInputs{Rules: rules, NotApplicable: []string{"advance_percent", "bond_percent"}, Positions: positions})
	assert.Zero(t, all.Score, "a term that does not arise is no risk (§7.4.20 step 7)")
	assert.Equal(t, []string{"bond_percent does not apply", "advance_percent does not apply"}, all.Factors[0].Notes)

	one := ScoreRisk(RiskInputs{Rules: rules, NotApplicable: []string{"advance_percent"}, Positions: positions})
	assert.InDelta(t, 50, one.Score, 0, "the other field was looked for and not found")
	assert.Equal(t, []string{"bond_percent was not found", "advance_percent does not apply"}, one.Factors[0].Notes)
}

func TestScoreRiskWithNoWeightScoresZero(t *testing.T) {
	got := ScoreRisk(RiskInputs{Rules: riskRules(profile.RiskFactor{Key: "f", FieldKeys: []string{"x"}, Weight: 0})})
	assert.Zero(t, got.Score)
	assert.NotNil(t, got.Factors[0].DeviationIDs, "never null")
}

func TestRecommendBidAtOrBelowTheThreshold(t *testing.T) {
	assert.True(t, RecommendBid(39.99, 40))
	assert.True(t, RecommendBid(40, 40), "a score equal to the threshold bids (§7.4.20 step 9)")
	assert.False(t, RecommendBid(40.01, 40))
}

func TestReadNumberRefusesWhatIsNotFinite(t *testing.T) {
	for _, v := range []any{"NaN", "Inf", "1e999", nil, true, []any{1}, "  ", json.Number("x")} {
		_, ok := readNumber(v)
		assert.False(t, ok, "%v", v)
	}
	x, ok := readNumber(" 12.5 ")
	assert.True(t, ok)
	assert.InDelta(t, 12.5, x, 0)
}

func TestRiskSignatureChangesWithEachInput(t *testing.T) {
	kti, dev, outcome := uuid.New(), uuid.New(), uuid.New()
	in := RiskInputsRecord{Positions: []ContractPosition{{FieldKey: "a", Direction: DirectionAtMost, AcceptedBound: 1}},
		Deviations: []Deviation{{ID: dev}}, OutcomeIDs: []uuid.UUID{outcome}}
	values := map[string]any{"payment_days": 75.0, "warranty_months": "30"}
	na := []string{"bond_percent"}
	base, err := RiskSignature(kti, "r1", values, na, in)
	require.NoError(t, err)
	assert.Len(t, base, 64)
	again, err := RiskSignature(kti, "r1", values, na, in)
	require.NoError(t, err)
	assert.Equal(t, base, again)
	reordered, err := RiskSignature(kti, "r1", map[string]any{"warranty_months": "30", "payment_days": 75.0}, na, in)
	require.NoError(t, err)
	assert.Equal(t, base, reordered, "the order of the fields does not matter")

	changed := []func() (string, error){
		func() (string, error) { return RiskSignature(uuid.New(), "r1", values, na, in) },
		func() (string, error) { return RiskSignature(kti, "r2", values, na, in) },
		func() (string, error) { c := in; c.Positions = nil; return RiskSignature(kti, "r1", values, na, c) },
		func() (string, error) { c := in; c.Deviations = nil; return RiskSignature(kti, "r1", values, na, c) },
		func() (string, error) { c := in; c.OutcomeIDs = nil; return RiskSignature(kti, "r1", values, na, c) },
		func() (string, error) {
			return RiskSignature(kti, "r1", map[string]any{"payment_days": 120.0, "warranty_months": "30"}, na, in)
		},
		func() (string, error) { return RiskSignature(kti, "r1", map[string]any{"payment_days": 75.0}, na, in) },
		func() (string, error) { return RiskSignature(kti, "r1", nil, na, in) },
		func() (string, error) { return RiskSignature(kti, "r1", values, nil, in) },
		func() (string, error) { return RiskSignature(kti, "r1", values, []string{"ld_percent"}, in) },
	}
	for i, f := range changed {
		got, err := f()
		require.NoError(t, err)
		assert.NotEqual(t, base, got, "input %d", i)
	}
}
