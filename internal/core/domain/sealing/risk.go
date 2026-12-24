package sealing

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	platformseal "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/seal"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
)

// Evidence entry and event of a Risk Profile version (§7.4.20 step 10).
const (
	EntryRiskComputed       = "RiskProfileComputed"
	EventRecommendationRead = "TenderRecommendationReady"
)

func init() {
	evidence.RegisterShape(EntryRiskComputed, "risk_profile_id", "version_no", "kti_version_id", "rule_version", "score", "recommend_bid",
		"input_signature")
}

// RiskProfile is one version of a Tender's Risk Profile (§2.12.5). Score is a decimal string with two decimals.
type RiskProfile struct {
	ID           uuid.UUID
	TenantID     uuid.UUID
	TenderID     uuid.UUID
	VersionNo    int
	KTIVersionID uuid.UUID
	RuleVersion  string
	Score        string
	Factors      []RiskFactor
	RecommendBid bool
	Inputs       RiskInputsRecord
	CreatedAt    time.Time
}

// RiskVersion is a version without its factors and inputs, as the version list shows it.
type RiskVersion struct {
	ID           uuid.UUID
	VersionNo    int
	KTIVersionID uuid.UUID
	RuleVersion  string
	Score        string
	RecommendBid bool
	CreatedAt    time.Time
}

// RiskFactor is one scored factor and what drove it. Notes name a field whose value could not be read.
type RiskFactor struct {
	Key          string      `json:"key"`
	Score        float64     `json:"score"`
	Weight       float64     `json:"weight"`
	FieldKeys    []string    `json:"field_keys"`
	DeviationIDs []uuid.UUID `json:"deviation_ids"`
	Notes        []string    `json:"notes,omitempty"`
}

// ContractPosition is one standard contract position of the tenant (§2.18.8).
type ContractPosition struct {
	FieldKey      string   `json:"field_key"`
	Direction     string   `json:"direction"`
	AcceptedBound float64  `json:"accepted_bound"`
	FallbackBound *float64 `json:"fallback_bound,omitempty"`
	Unit          string   `json:"unit,omitempty"`
}

// Deviation is an active contract-review deviation or matrix item that states a deviation.
type Deviation struct {
	ID             uuid.UUID `json:"id"`
	FieldKey       string    `json:"field_key,omitempty"`
	PositionResult string    `json:"position_result,omitempty"`
	Handling       string    `json:"handling,omitempty"`
}

// RiskInputsRecord is what a computation read and stores with its version (§2.12.5 step 6).
type RiskInputsRecord struct {
	Signature  string             `json:"signature"`
	Positions  []ContractPosition `json:"positions"`
	Deviations []Deviation        `json:"deviations"`
	OutcomeIDs []uuid.UUID        `json:"outcome_ids"`
}

// RiskInputs is what a scorer reads: the rule set, the values of the Key Tender Information fields found, the keys of
// the fields that do not apply to the Tender, the company positions and the active deviations.
type RiskInputs struct {
	Rules         profile.RiskRules
	Values        map[string]any
	NotApplicable []string
	Positions     []ContractPosition
	Deviations    []Deviation
}

// RiskScore is a scorer's answer: the factors and the overall score from 0 to 100.
type RiskScore struct {
	Factors []RiskFactor
	Score   float64
}

// RiskSignature is the SHA-256 of the canonical JSON of the Key Tender Information version, the values of its fields
// found with evidence, the sorted keys of those that do not apply, the rule version, the positions, the active deviations and the outcome ids (§7.4.20 step 5). A
// field edited in place keeps the version id, so its value is part of the signature. The values are hashed and never
// stored.
func RiskSignature(ktiVersionID uuid.UUID, ruleVersion string, values map[string]any, notApplicable []string, in RiskInputsRecord) (string, error) {
	canonical, err := platformseal.Canonical(map[string]any{
		"kti_version_id": ktiVersionID, "values": nonNilMap(values), "not_applicable": nonNil(notApplicable), "rule_version": ruleVersion,
		"positions": nonNil(in.Positions), "deviations": nonNil(in.Deviations), "outcome_ids": nonNil(in.OutcomeIDs),
	})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

func nonNilMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// Direction values of a contract position.
const (
	DirectionAtMost  = "at_most"
	DirectionAtLeast = "at_least"
)

// Scores of a field under the provisional rule (§7.4.20 step 7).
const (
	scoreBeyondBoth     = 100
	scoreBeyondAccepted = 50
	scoreNotFound       = 50
)

// ScoreRisk applies the provisional rule: a field beyond both bounds of its position scores 100, beyond the accepted
// bound and within the fallback 50, otherwise 0; a field the extraction did not find scores 50 and is noted, a missing
// term being an unknown risk; a field that does not apply to the Tender scores 0 and is noted; a value that cannot be read as a number scores 0 and is noted; a factor scores as its
// worst field; the score is the weighted mean of the factors, 0 to 100 (§7.4.20 steps 7 and 8).
func ScoreRisk(in RiskInputs) RiskScore {
	var weighted, weights float64
	factors := make([]RiskFactor, 0, len(in.Rules.Factors))
	for _, rf := range in.Rules.Factors {
		f := RiskFactor{Key: rf.Key, Weight: rf.Weight, FieldKeys: nonNil(rf.FieldKeys), DeviationIDs: []uuid.UUID{}}
		for _, key := range rf.FieldKeys {
			raw, found := in.Values[key]
			if !found && slices.Contains(in.NotApplicable, key) {
				f.Notes = append(f.Notes, key+" does not apply")
				continue
			}
			if !found {
				f.Notes = append(f.Notes, key+" was not found")
				f.Score = math.Max(f.Score, scoreNotFound)
				continue
			}
			x, ok := readNumber(raw)
			if !ok {
				f.Notes = append(f.Notes, "the value of "+key+" is not a number")
				continue
			}
			f.Score = math.Max(f.Score, fieldScore(in.Positions, key, x))
		}
		for _, d := range in.Deviations {
			if d.FieldKey != "" && slices.Contains(rf.FieldKeys, d.FieldKey) {
				f.DeviationIDs = append(f.DeviationIDs, d.ID)
			}
		}
		factors = append(factors, f)
		weighted += rf.Weight * f.Score
		weights += rf.Weight
	}
	score := 0.0
	if weights > 0 {
		score = math.Round(weighted/weights*100) / 100
	}
	return RiskScore{Factors: factors, Score: score}
}

// fieldScore is the worst score of the positions that name the field.
func fieldScore(positions []ContractPosition, key string, x float64) float64 {
	worst := 0.0
	for _, p := range positions {
		if p.FieldKey != key {
			continue
		}
		accepted, fallback := p.AcceptedBound, p.AcceptedBound
		if p.FallbackBound != nil {
			fallback = *p.FallbackBound
		}
		var score float64
		switch p.Direction {
		case DirectionAtMost:
			score = bandScore(x <= accepted, x <= fallback)
		case DirectionAtLeast:
			score = bandScore(x >= accepted, x >= fallback)
		}
		worst = math.Max(worst, score)
	}
	return worst
}

func bandScore(withinAccepted, withinFallback bool) float64 {
	switch {
	case withinAccepted:
		return 0
	case withinFallback:
		return scoreBeyondAccepted
	}
	return scoreBeyondBoth
}

// readNumber reads a Key Tender Information value as a finite number.
func readNumber(v any) (float64, bool) {
	var x float64
	switch t := v.(type) {
	case float64:
		x = t
	case json.Number:
		f, err := t.Float64()
		if err != nil {
			return 0, false
		}
		x = f
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		if err != nil {
			return 0, false
		}
		x = f
	default:
		return 0, false
	}
	return x, !math.IsNaN(x) && !math.IsInf(x, 0)
}

// FormatScore is a score as the decimal string of the numeric(5,2) column.
func FormatScore(score float64) string { return strconv.FormatFloat(score, 'f', 2, 64) }

// RecommendBid is the recommendation: bid when the score is at or below the rule version's threshold (§7.4.20 step 9).
func RecommendBid(score, threshold float64) bool { return score <= threshold }
