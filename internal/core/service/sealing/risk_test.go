package sealing

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
)

func TestRiskKeyValues_FieldOutcomes_SeparateFoundValuesFromFieldsThatDoNotApply(t *testing.T) {
	t.Parallel()
	info := documents.KeyInformation{Fields: []documents.KeyField{
		{Key: "payment_days", Outcome: documents.OutcomeFound, Interpretation: map[string]any{"value": 45.0}},
		{Key: "bond_percent", Outcome: documents.OutcomeNotApplicable},
		{Key: "advance_percent", Outcome: documents.OutcomeNotApplicable},
		{Key: "ld_percent", Outcome: documents.OutcomeNoSupport},
	}}

	values, notApplicable := keyValues(info)

	assert.Equal(t, map[string]any{"payment_days": 45.0}, values)
	assert.Equal(t, []string{"advance_percent", "bond_percent"}, notApplicable, "sorted, so the order of the fields does not change the signature")
}
