package lifecycle

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
)

func ptr[T any](v T) *T { return &v }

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
		{name: "value below zero", in: NewTender{Title: "x", EstimatedValue: ptr("-0.01"), EstimatedValueCurrency: ptr("USD")}, fields: []string{"estimated_value"}},
		{name: "value of zero", in: NewTender{Title: "x", EstimatedValue: ptr("0"), EstimatedValueCurrency: ptr("USD")}},
		{name: "percent over 100", in: NewTender{Title: "x", WinProbabilityPct: ptr(101)}, fields: []string{"win_probability_pct"}},
		{name: "bad date", in: NewTender{Title: "x", ExpectedIssueDate: ptr("2026-13-01")}, fields: []string{"expected_issue_date"}},
		{name: "empty client reference", in: NewTender{Title: "x", ClientReference: ptr("")}, fields: []string{"client_reference"}},
		{name: "sector and region of 64 characters", in: NewTender{Title: "x", Sector: ptr(strings.Repeat("a", 64)), Region: ptr(strings.Repeat("b", 64))}},
		{name: "sector over 64", in: NewTender{Title: "x", Sector: ptr(strings.Repeat("a", 65))}, fields: []string{"sector"}},
		{name: "region over 64", in: NewTender{Title: "x", Region: ptr(strings.Repeat("a", 65))}, fields: []string{"region"}},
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

func TestNewTenderTakesTheClientsDetails(t *testing.T) {
	var none NewTender
	none.TakeClientDetails(ptr("marine"), ptr("AE-DU"))
	assert.Equal(t, NewTender{Sector: ptr("marine"), Region: ptr("AE-DU")}, none)

	own := NewTender{Sector: ptr("roads")}
	own.TakeClientDetails(ptr("marine"), nil)
	assert.Equal(t, NewTender{Sector: ptr("roads")}, own, "the Tender's own sector stays and a client without a region gives none")
}

func TestPatchTakesTheClientsDetails(t *testing.T) {
	set := func(v *string) Field[string] { return Field[string]{Set: true, Value: v} }
	tests := []struct {
		name   string
		p      Patch
		t      Tender
		sector *string
		want   Field[string]
	}{
		{name: "a Tender without a value takes the client's", sector: ptr("marine"), want: set(ptr("marine"))},
		{name: "the Tender's own value stays", t: Tender{Sector: ptr("roads"), Region: ptr("roads")}, sector: ptr("marine")},
		{name: "a value the request sets stays", p: Patch{Sector: set(ptr("rail")), Region: set(ptr("rail"))}, sector: ptr("marine"), want: set(ptr("rail"))},
		{name: "a value the request clears stays cleared", p: Patch{Sector: set(nil), Region: set(nil)}, sector: ptr("marine"), want: set(nil)},
		{name: "a client without a value changes nothing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := tt.p
			p.TakeClientDetails(tt.t, tt.sector, tt.sector)
			assert.Equal(t, tt.want, p.Sector)
			assert.Equal(t, tt.want, p.Region)
		})
	}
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
		{name: "value below zero", p: Patch{EstimatedValue: Field[string]{Set: true, Value: ptr("-1.5")}, EstimatedValueCurrency: Field[string]{Set: true, Value: &cur}}, fields: []string{"estimated_value"}},
		{
			name: "empty optional texts",
			p: Patch{
				ClientReference: Field[string]{Set: true, Value: ptr("")}, Sector: Field[string]{Set: true, Value: ptr("")},
				Region: Field[string]{Set: true, Value: ptr("")},
			},
			fields: []string{"client_reference", "sector", "region"},
		},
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
