package commercial

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
)

func TestOutcomeJSON(t *testing.T) {
	base := commercial.Outcome{ID: uuid.New(), TenderID: uuid.New(), FinalState: "lost", ClosedOn: "2026-12-01", Competitors: json.RawMessage(`[]`), RecordVersion: 2}
	client, sent := uuid.New(), time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
	full := base
	full.ClientID, full.SubmittedAt = &client, &sent
	full.Sector, full.Region, full.ReasonCategory = new("infrastructure"), new("gcc"), new("price")
	full.EstimatedValue, full.AwardedValue, full.Currency = new("1.00"), new("2.00"), new("AED")
	full.BidCostHours, full.BidCostAmount, full.BidCostCurrency = new("40.50"), new("5000.25"), new("USD")

	tests := []struct {
		name    string
		in      commercial.Outcome
		present []string
		absent  []string
	}{
		{name: "unset optional fields are omitted", in: base,
			present: []string{"id", "tender_id", "final_state", "closed_on", "competitors", "record_version"},
			absent: []string{"client_id", "sector", "region", "reason_category", "estimated_value", "awarded_value", "currency", "bid_cost_hours",
				"bid_cost_amount", "bid_cost_currency", "submitted_at", "restricted", "chain_seq"}},
		{name: "set optional fields are sent", in: full,
			present: []string{"client_id", "sector", "region", "reason_category", "estimated_value", "awarded_value", "currency", "bid_cost_hours",
				"bid_cost_amount", "bid_cost_currency", "submitted_at"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(outcomeJSON(tc.in))
			require.NoError(t, err)
			var got map[string]any
			require.NoError(t, json.Unmarshal(raw, &got))
			for _, k := range tc.present {
				assert.Contains(t, got, k)
			}
			for _, k := range tc.absent {
				assert.NotContains(t, got, k)
			}
		})
	}
	raw, err := json.Marshal(outcomeJSON(full))
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal(raw, &got))
	assert.EqualValues(t, 40.5, got["bid_cost_hours"], "hours are a JSON number, as the schema says")
	assert.Equal(t, "5000.25", got["bid_cost_amount"], "money stays a string")
	assert.Equal(t, "USD", got["bid_cost_currency"])
}
