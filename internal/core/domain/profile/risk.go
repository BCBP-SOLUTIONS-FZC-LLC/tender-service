package profile

import (
	"encoding/json"
	"slices"
)

type riskFactor struct {
	FieldKeys []string `json:"field_keys"`
}

// CarriesRisk reports whether a factor of the profile's risk rules (`compliance.risk_rules`) names the Key Tender
// Information field (LLD §2.18.8 step 1, §7.4.20).
func (p Profile) CarriesRisk(fieldKey string) bool {
	if fieldKey == "" || len(p.raw) == 0 {
		return false
	}
	var doc struct {
		Compliance struct {
			RiskRules struct {
				Factors []riskFactor `json:"factors"`
			} `json:"risk_rules"`
		} `json:"compliance"`
	}
	if json.Unmarshal(p.raw, &doc) != nil {
		return false
	}
	return slices.ContainsFunc(doc.Compliance.RiskRules.Factors, func(f riskFactor) bool {
		return slices.Contains(f.FieldKeys, fieldKey)
	})
}
