package lifecycle

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

func ptr[T any](v T) *T { return &v }

func TestHeadline(t *testing.T) {
	tests := []struct {
		name  string
		state State
		live  []LiveStage
		want  string
	}{
		{name: "no live stage", state: StateReceived, want: "Received"},
		{name: "on hold", state: StateOnHold, want: "On hold"},
		{name: "two stage types (§2.1.3)", state: StateActive,
			live: []LiveStage{{Type: "bid_preparation"}, {Type: "subcontractor_procurement"}, {Type: "subcontractor_procurement"}},
			want: "Active: Clarification and Bid Preparation, Subcontractor Procurement"},
		{name: "unknown type shown as is", state: StateAssessing, live: []LiveStage{{Type: "custom"}}, want: "Assessing: custom"},
		{name: "empty state", state: "", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, Headline(tt.state, tt.live))
		})
	}
}

func TestClosed(t *testing.T) {
	for _, s := range []State{StateRejected, StateDeclined, StateContracted, StateLost, StateLapsed, StateWithdrawn} {
		assert.True(t, s.Closed(), s)
	}
	for _, s := range []State{StateReceived, StateAssessing, StateActive, StateSubmitted, StateWon, StateOnHold} {
		assert.False(t, s.Closed(), s)
	}
}

func fieldsOf(t *testing.T, err error) []string {
	t.Helper()
	if err == nil {
		return nil
	}
	e, ok := errcode.As(err)
	require.True(t, ok)
	require.Equal(t, errcode.ValidationFailed, e.Code)
	var out []string
	for _, f := range e.Fields {
		out = append(out, f.Field)
	}
	return out
}

func TestNewTenderValidate(t *testing.T) {
	tests := []struct {
		name   string
		in     NewTender
		fields []string
	}{
		{name: "minimal", in: NewTender{Title: "  Bridge works  "}},
		{name: "empty title after trim (§7.1.1 step 2)", in: NewTender{Title: "   "}, fields: []string{"title"}},
		{name: "title over 300", in: NewTender{Title: string(make([]rune, 301))}, fields: []string{"title"}},
		{name: "control character", in: NewTender{Title: "a\x07b"}, fields: []string{"title"}},
		{name: "value without currency", in: NewTender{Title: "x", EstimatedValue: ptr("10.00")}, fields: []string{"estimated_value"}},
		{name: "bad money and currency", in: NewTender{Title: "x", EstimatedValue: ptr("1.234"), EstimatedValueCurrency: ptr("usd")}, fields: []string{"estimated_value", "estimated_value_currency"}},
		{name: "percent over 100", in: NewTender{Title: "x", WinProbabilityPct: ptr(101)}, fields: []string{"win_probability_pct"}},
		{name: "bad date", in: NewTender{Title: "x", ExpectedIssueDate: ptr("2026-13-01")}, fields: []string{"expected_issue_date"}},
		{name: "empty client reference", in: NewTender{Title: "x", ClientReference: ptr("")}, fields: []string{"client_reference"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := tt.in
			assert.Equal(t, tt.fields, fieldsOf(t, in.Validate()))
		})
	}
	n := NewTender{Title: "  Bridge  "}
	require.NoError(t, n.Validate())
	assert.Equal(t, "Bridge", n.Title)
}

func TestPatchValidate(t *testing.T) {
	cur := "AED"
	tests := []struct {
		name   string
		p      Patch
		fields []string
	}{
		{name: "title", p: Patch{Title: ptr(" New ")}},
		{name: "clear client", p: Patch{ClientID: Field[uuid.UUID]{Set: true}}},
		{name: "nothing changed", p: Patch{}, fields: []string{""}},
		{name: "value set without currency", p: Patch{EstimatedValue: Field[string]{Set: true, Value: ptr("1")}}, fields: []string{"estimated_value"}},
		{name: "value and currency cleared together", p: Patch{EstimatedValue: Field[string]{Set: true}, EstimatedValueCurrency: Field[string]{Set: true}}},
		{name: "value and currency set", p: Patch{EstimatedValue: Field[string]{Set: true, Value: ptr("1.5")}, EstimatedValueCurrency: Field[string]{Set: true, Value: &cur}}},
		{name: "sector over 64", p: Patch{Sector: Field[string]{Set: true, Value: ptr(string(make([]rune, 65)))}}, fields: []string{"sector"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := tt.p
			assert.Equal(t, tt.fields, fieldsOf(t, p.Validate()))
		})
	}
	p := Patch{Title: ptr("x"), Region: Field[string]{Set: true}, WinProbabilityPct: Field[int]{Set: true}}
	assert.Equal(t, []string{"title", "win_probability_pct", "region"}, p.Changed())
}

func TestBidCostValidate(t *testing.T) {
	assert.Nil(t, fieldsOf(t, (&BidCost{Hours: ptr("12.5")}).Validate()))
	assert.Nil(t, fieldsOf(t, (&BidCost{}).Validate()), "clearing everything")
	assert.Equal(t, []string{"hours"}, fieldsOf(t, (&BidCost{Hours: ptr("x")}).Validate()))
	assert.Equal(t, []string{"amount"}, fieldsOf(t, (&BidCost{Amount: ptr("10")}).Validate()))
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
