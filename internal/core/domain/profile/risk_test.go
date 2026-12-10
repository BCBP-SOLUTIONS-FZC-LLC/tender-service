package profile

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCarriesRisk(t *testing.T) {
	const withRules = `{"version":"v1","compliance":{"risk_rules":{"rule_version":"r1","bid_threshold":60,"factors":[
		{"key":"payment","field_keys":["payment_terms","advance_payment"],"weight":2},
		{"key":"liability","field_keys":["liability_cap"],"weight":1}]}}}`
	tests := []struct {
		name  string
		body  string
		field string
		want  bool
	}{
		{"a field a factor names", withRules, "liability_cap", true},
		{"a second field of a factor", withRules, "advance_payment", true},
		{"a field no factor names", withRules, "submission_deadline", false},
		{"an empty key", withRules, "", false},
		{"a profile with no risk rules", `{"version":"v1"}`, "liability_cap", false},
		{"a profile with an empty rule set", `{"compliance":{"risk_rules":{"factors":[]}}}`, "liability_cap", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := Parse([]byte(tt.body))
			require.NoError(t, err)
			assert.Equal(t, tt.want, p.CarriesRisk(tt.field))
		})
	}
	assert.False(t, Profile{}.CarriesRisk("x"), "a zero profile carries no risk")
}
