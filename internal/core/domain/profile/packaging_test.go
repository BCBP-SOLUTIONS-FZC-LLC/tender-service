package profile

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeliverableSources(t *testing.T) {
	p, err := Parse([]byte(`{"intake_flow": {"stage_types": {
		"bid_preparation": {"deliverables": [{"key": "technical_proposal"}, {"key": "forms"}],
			"deliverable_roles": {"technical_proposal": "compiled_offer"}},
		"vendor": {"deliverables": [{"key": "price_schedule"}]}}}}`))
	require.NoError(t, err)

	assert.Equal(t, map[string]bool{"technical_proposal": true, "forms": true, "price_schedule": true}, p.DeliverableKeys())
	assert.Equal(t, map[string]string{"technical_proposal": "compiled_offer"}, p.DeliverableRoles())

	empty, err := Parse([]byte(`{}`))
	require.NoError(t, err)
	assert.Empty(t, empty.DeliverableKeys())
	assert.Empty(t, empty.DeliverableRoles())
}
