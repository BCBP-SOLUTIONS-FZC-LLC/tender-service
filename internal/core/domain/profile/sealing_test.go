package profile

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResponseNode(t *testing.T) {
	p, err := Parse([]byte(`{"intake_flow":{"response_nodes":{"award":"AwaitAward","eoi_reply":""}}}`))
	require.NoError(t, err)

	node, ok := p.ResponseNode("award")
	assert.True(t, ok)
	assert.Equal(t, "AwaitAward", node)
	_, ok = p.ResponseNode("eoi_reply")
	assert.False(t, ok, "an empty node key maps nothing")
	_, ok = p.ResponseNode("client_verdict")
	assert.False(t, ok)
}

func TestSubmissionNode(t *testing.T) {
	p, err := Parse([]byte(`{"intake_flow":{"submission_nodes":{"SendClarification":"clarification","Blank":""}}}`))
	require.NoError(t, err)

	kind, ok := p.SubmissionNode("SendClarification")
	assert.True(t, ok)
	assert.Equal(t, "clarification", kind)
	_, ok = p.SubmissionNode("Blank")
	assert.False(t, ok, "an empty kind maps nothing")
	_, ok = p.SubmissionNode("Other")
	assert.False(t, ok)
}

func TestRiskRuleSet(t *testing.T) {
	p, err := Parse([]byte(`{"compliance":{"risk_rules":{"rule_version":"r1","bid_threshold":40,
		"factors":[{"key":"payment","field_keys":["payment_terms_days"],"weight":2}]}}}`))
	require.NoError(t, err)
	rules, ok := p.RiskRuleSet()
	require.True(t, ok)
	assert.Equal(t, "r1", rules.RuleVersion)
	assert.InDelta(t, 40, rules.BidThreshold, 0)
	assert.Equal(t, []string{"payment_terms_days"}, rules.Factors[0].FieldKeys)

	for name, raw := range map[string]string{
		"no compliance":     `{}`,
		"no rule set":       `{"compliance":{}}`,
		"no factors":        `{"compliance":{"risk_rules":{"rule_version":"r1","factors":[]}}}`,
		"no rule_version":   `{"compliance":{"risk_rules":{"factors":[{"key":"k","weight":1}]}}}`,
		"zero weights":      `{"compliance":{"risk_rules":{"rule_version":"r1","factors":[{"key":"k","weight":0}]}}}`,
		"a negative weight": `{"compliance":{"risk_rules":{"rule_version":"r1","factors":[{"key":"k","weight":2},{"key":"j","weight":-1}]}}}`,
	} {
		p, err := Parse([]byte(raw))
		require.NoError(t, err, name)
		_, ok := p.RiskRuleSet()
		assert.False(t, ok, name)
	}
}
