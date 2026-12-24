package lifecycle

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHoldReasonsAndWhenTheSenderIsAsked(t *testing.T) {
	tender := uuid.New()
	clean := HandoverFacts{SenderCheck: SenderPassed, MailKind: MailNewEnquiry, SenderKnown: true}
	cases := []struct {
		name string
		f    func(*HandoverFacts)
		want []HoldReason
	}{
		{"a known contact", func(*HandoverFacts) {}, nil},
		{"unreadable", func(f *HandoverFacts) { f.Unreadable = true }, []HoldReason{HoldUnreadable}},
		{"a matched Tender", func(f *HandoverFacts) { f.Matched = &tender }, []HoldReason{HoldMatchesTender}},
		{"a failed sender check", func(f *HandoverFacts) { f.SenderCheck = SenderFailed }, []HoldReason{HoldSenderCheck}},
		{"another kind", func(f *HandoverFacts) { f.MailKind = "addendum" }, []HoldReason{HoldKind}},
		{"an unknown sender", func(f *HandoverFacts) { f.SenderKnown, f.SenderAsked = false, true }, []HoldReason{HoldSenderUnknown}},
		{"no sender and nothing else", func(f *HandoverFacts) { f.SenderKnown = false }, []HoldReason{HoldSenderUnknown}},
		{"every reason", func(f *HandoverFacts) {
			*f = HandoverFacts{Unreadable: true, Matched: &tender, SenderCheck: SenderUnknown, MailKind: "unsure", SenderAsked: true}
		}, []HoldReason{HoldUnreadable, HoldMatchesTender, HoldSenderCheck, HoldKind, HoldSenderUnknown}},
		{"an unasked unknown sender beside another reason", func(f *HandoverFacts) { f.MailKind, f.SenderKnown = "unsure", false }, []HoldReason{HoldKind}},
	}
	for _, c := range cases {
		f := clean
		c.f(&f)
		assert.Equal(t, c.want, f.HoldReasons(), c.name)
	}
	assert.True(t, HandoverFacts{SenderCheck: SenderPassed, MailKind: MailNewEnquiry}.AsksSender(true))
	assert.False(t, HandoverFacts{SenderCheck: SenderPassed, MailKind: MailNewEnquiry}.AsksSender(false), "no sender")
	assert.False(t, HandoverFacts{SenderCheck: SenderPassed, MailKind: MailNewEnquiry, Matched: &tender}.AsksSender(true))
	assert.False(t, HandoverFacts{SenderCheck: SenderFailed, MailKind: MailNewEnquiry}.AsksSender(true))
	assert.False(t, HandoverFacts{SenderCheck: SenderPassed, MailKind: "addendum"}.AsksSender(true))
	assert.False(t, HandoverFacts{SenderCheck: SenderPassed, MailKind: MailNewEnquiry, Unreadable: true}.AsksSender(true))
}

func TestSuggestedTenderPrefersTheThreadThenTheReference(t *testing.T) {
	day := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	older, newer, byRef := uuid.New(), uuid.New(), uuid.New()
	thread := []MatchCandidate{{TenderID: older, ReceivedAt: day}, {TenderID: newer, ReceivedAt: day.Add(time.Hour)}}
	refs := []ReferenceCandidate{{MatchCandidate: MatchCandidate{TenderID: byRef, ReceivedAt: day.Add(48 * time.Hour)}, Reference: "RFQ-2026/17"}}

	got := SuggestTender(thread, refs, "about rfq-2026/17", "")
	require.NotNil(t, got)
	assert.Equal(t, newer, *got, "the thread comes first, its most recent Tender")

	for _, text := range []string{"Ref RFQ-2026/17.", "(rfq-2026/17)", "rfq-2026/17"} {
		got = SuggestTender(nil, refs, "", text)
		require.NotNil(t, got, text)
		assert.Equal(t, byRef, *got, text)
	}
	for _, text := range []string{"RFQ-2026/170", "XRFQ-2026/17", "nothing"} {
		assert.Nil(t, SuggestTender(nil, refs, "", text), text)
	}
	assert.Nil(t, SuggestTender(nil, []ReferenceCandidate{{Reference: "AB12"}}, "AB12", ""), "a short reference never matches")
	got = SuggestTender(nil, refs, "XRFQ-2026/17 then RFQ-2026/17", "")
	require.NotNil(t, got, "a later whole occurrence counts")
}

func TestHandoverContentKeepsFileAndOrdinaryLinks(t *testing.T) {
	c := HandoverContent{Links: []MailLink{{URL: "u1"}, {URL: "u2"}}}
	raw, err := c.Encode()
	require.NoError(t, err)
	back, err := DecodeHandoverContent(raw)
	require.NoError(t, err)
	assert.Equal(t, c.Links, back.Links)
	_, err = DecodeHandoverContent([]byte("{"))
	require.Error(t, err)
}
