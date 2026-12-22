package sealing

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

func ptr[T any](v T) *T { return &v }

func TestResponseFieldsValidate(t *testing.T) {
	validity := time.Date(2026, 12, 20, 23, 59, 59, 0, time.UTC)
	award := ResponseFields{Kind: ResponseAward, Favourable: ptr(true), AwardKind: ptr("letter_of_award"), AwardedOn: ptr("2026-12-03"),
		ContractValue: ptr("10.50"), Currency: ptr("AED")}
	assert.NoError(t, award.Validate(nil))

	tests := []struct {
		name string
		edit func(f *ResponseFields)
	}{
		{"favourable on an eoi reply", func(f *ResponseFields) {
			f.Kind, f.AwardKind, f.AwardedOn, f.ContractValue, f.Currency = ResponseEOIReply, nil, nil, nil, nil
		}},
		{"no favourable on an award", func(f *ResponseFields) { f.Favourable = nil }},
		{"no awarded_on on an award", func(f *ResponseFields) { f.AwardedOn = nil }},
		{"no award_kind on a favourable award", func(f *ResponseFields) { f.AwardKind = nil }},
		{"an award kind on an unfavourable award", func(f *ResponseFields) { f.Favourable, f.ContractValue, f.Currency = ptr(false), nil, nil }},
		{"an unknown award kind", func(f *ResponseFields) { f.AwardKind = ptr("verbal") }},
		{"a value without a currency", func(f *ResponseFields) { f.Currency = nil }},
		{"a negative value", func(f *ResponseFields) { f.ContractValue = ptr("-1") }},
		{"a validity date on an award", func(f *ResponseFields) { f.RequestedValidUntil = ptr("2027-01-01") }},
		{"too many competitors", func(f *ResponseFields) { f.Competitors = make([]Competitor, 51) }},
		{"a nameless competitor", func(f *ResponseFields) { f.Competitors = []Competitor{{}} }},
		{"a long competitor name", func(f *ResponseFields) { f.Competitors = []Competitor{{Name: strings.Repeat("a", 201)}} }},
	}
	for _, tt := range tests {
		f := award
		tt.edit(&f)
		assert.Error(t, f.Validate(nil), tt.name)
	}

	request := ResponseFields{Kind: ResponseValidityExtensionReq, RequestedValidUntil: ptr("2026-12-21")}
	assert.NoError(t, request.Validate(&validity), "a date after the offer validity end")
	request.RequestedValidUntil = ptr("2026-12-20")
	assert.Error(t, request.Validate(&validity), "the end of that day is not after the validity end")
	request.RequestedValidUntil = ptr("not a date")
	assert.Error(t, request.Validate(&validity))
	request.RequestedValidUntil = nil
	assert.Error(t, request.Validate(nil), "a validity request names its date")
}

func TestIsMoney(t *testing.T) {
	for s, want := range map[string]bool{
		"0": true, "-12.5": true, "1250.50": true, "": false, "ten": false, "1/3": false, "1e5": false, "5.125": false, "12345678901234567": false,
	} {
		assert.Equal(t, want, IsMoney(s), s)
	}
}

func TestResponseAllowedIn(t *testing.T) {
	yes, no := true, false
	assert.True(t, ResponseAllowedIn(ResponseAward, &yes, lifecycle.StateSubmitted))
	assert.True(t, ResponseAllowedIn(ResponseAward, &yes, lifecycle.StateWon))
	assert.False(t, ResponseAllowedIn(ResponseAward, &no, lifecycle.StateWon), "an unfavourable award on a Won Tender")
	assert.True(t, ResponseAllowedIn(ResponseAward, &no, lifecycle.StateSubmitted))
	assert.False(t, ResponseAllowedIn(ResponseAward, &yes, lifecycle.StateAssessing))
	assert.True(t, ResponseAllowedIn(ResponseClientVerdict, nil, lifecycle.StateContracted))
	assert.False(t, ResponseAllowedIn(ResponseEOIReply, nil, lifecycle.StateActive))
}

func TestCheckReasonCategoryAndText(t *testing.T) {
	assert.NoError(t, CheckReasonCategory(nil))
	assert.NoError(t, CheckReasonCategory(ptr("best_value")))
	assert.Error(t, CheckReasonCategory(ptr("Best Value")))
	assert.Error(t, CheckReasonCategory(ptr(strings.Repeat("a", 65))))

	long := strings.Repeat("a", 5001)
	assert.NoError(t, CheckResponseText(ResponseText{CounterpartyReason: ptr("fine")}))
	assert.Error(t, CheckResponseText(ResponseText{Notes: &long}))
	assert.True(t, ResponseText{}.Empty())
}
