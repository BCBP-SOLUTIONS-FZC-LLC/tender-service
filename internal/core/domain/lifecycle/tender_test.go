package lifecycle

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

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
