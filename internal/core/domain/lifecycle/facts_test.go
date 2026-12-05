package lifecycle

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

func TestUpdatedFactsCarryTheHashOfTheNewValues(t *testing.T) {
	owner := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	tender := Tender{
		ID: uuid.New(), Title: "New title", Sector: ptr("roads"), BDOwnerUserID: &owner, WinProbabilityPct: ptr(40),
		EstimatedValue: ptr("100.00"), EstimatedValueCurrency: ptr("USD"),
		BidCostHours: ptr("3"), BidCostAmount: ptr("5"), BidCostCurrency: ptr("USD"),
	}
	cases := []struct {
		name   string
		fields []string
		want   string
	}{
		{"a title", []string{"title"}, `{"title":"New title"}`},
		{"two fields", []string{"sector", "bd_owner_user_id"}, `{"bd_owner_user_id":"11111111-1111-1111-1111-111111111111","sector":"roads"}`},
		{"a cleared field", []string{"region"}, `{"region":null}`},
		{"the estimated value and its currency", []string{"estimated_value"}, `{"estimated_value":"100.00","estimated_value_currency":"USD"}`},
		{"the bid cost", []string{"bid_cost"}, `{"bid_cost_amount":"5","bid_cost_currency":"USD","bid_cost_hours":"3"}`},
		{"the win probability", []string{"win_probability_pct"}, `{"win_probability_pct":40}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			facts := UpdatedFacts(tender, tc.fields)
			assert.Equal(t, evidence.HashText(tc.want), facts["new_values_sha256"], "SHA-256 of the changed fields' new values as sorted JSON")
			d := evidence.Draft{ID: uuid.New(), TenantID: uuid.New(), ChainKey: tender.ID, OccurredAt: time.Now(), EntryType: EntryTenderUpdated,
				Actor: evidence.Actor{Kind: evidence.ActorPerson}, Payload: facts}
			require.NoError(t, evidence.Validate(d), "the payload fits its registered shape")
		})
	}
}

func TestFacts(t *testing.T) {
	id, client := uuid.New(), uuid.New()
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	tender := Tender{ID: id, Title: "Bridge", ClientID: &client, ClientReference: ptr("RFQ-1"), State: StateReceived,
		ReceivedAt: now, StateChangedAt: now, Sector: ptr("roads"), BDOwnerUserID: ptr(uuid.New()),
		SubmissionDeadline: &now, TerminalAt: &now}

	rec := RecordedFacts(tender, "manual")
	assert.Equal(t, evidence.HashText("Bridge"), rec["title_sha256"], "no free text in an entry")
	assert.Equal(t, evidence.HashText("RFQ-1"), rec["client_reference_sha256"])
	d := evidence.Draft{ID: uuid.New(), TenantID: uuid.New(), ChainKey: id, OccurredAt: now, EntryType: EntryTenderRecorded,
		Actor: evidence.Actor{Kind: evidence.ActorPerson}, Payload: rec}
	require.NoError(t, evidence.Validate(d), "the payload fits its registered shape")
	d.EntryType, d.Payload = EntryTenderUpdated, UpdatedFacts(tender, []string{"title"})
	require.NoError(t, evidence.Validate(d))
	d.EntryType, d.Payload = EntryTenderMoved, MovedFacts(id, StateReceived, StateAssessing, CauseAcceptance)
	require.NoError(t, evidence.Validate(d))

	ev := LifecycleEvent(tender, 3, map[string]any{"origin": "manual"})
	assert.Equal(t, int64(3), ev["chain_seq"])
	assert.Equal(t, "received", ev["state"])
	assert.Equal(t, "manual", ev["origin"])
	assert.Equal(t, "roads", ev["sector"])
	assert.Equal(t, client.String(), ev["client_id"])
	assert.Contains(t, ev, "submission_deadline")
	assert.Contains(t, ev, "terminal_at")

	det := DetailsEvent(tender, 4)
	assert.NotContains(t, det, "state")
	assert.Equal(t, int64(4), det["chain_seq"])
}
