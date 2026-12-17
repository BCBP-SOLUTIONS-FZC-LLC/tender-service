package authoring

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

func TestForwardTarget(t *testing.T) {
	deliverable := authoring.Deliverable{Nodes: authoring.NodeKeys{Prepare: new("Eng/Prep"), Review: new("Eng/Review"), Approve: new("Eng/Approve")}}
	node := func(key string, successors ...string) portlc.Node {
		return portlc.Node{Key: key, Successors: successors}
	}
	tests := []struct {
		name  string
		nodes []portlc.Node
		live  []string
		want  string
		ok    bool
	}{
		{name: "the first node after the Deliverable's last tier", ok: true, want: "Ops/Next", live: []string{"Eng/Prep"},
			nodes: []portlc.Node{node("Eng/Prep", "Eng/Review"), node("Eng/Review", "Eng/Approve"), node("Eng/Approve", "Ops/Next"), node("Ops/Next")}},
		{name: "a live node late in the chain", ok: true, want: "Ops/Next", live: []string{"Eng/Approve"},
			nodes: []portlc.Node{node("Eng/Prep", "Eng/Review"), node("Eng/Review", "Eng/Approve"), node("Eng/Approve", "Ops/Next")}},
		{name: "a successor that is not a human step is the target", ok: true, want: "Auto/Notify", live: []string{"Eng/Approve"},
			nodes: []portlc.Node{node("Eng/Approve", "Auto/Notify")}},
		{name: "one target reached along two paths counts once", ok: true, want: "Ops/Next", live: []string{"Eng/Prep"},
			nodes: []portlc.Node{node("Eng/Prep", "Eng/Review", "Ops/Next"), node("Eng/Review", "Ops/Next")}},
		{name: "a loop through the Deliverable's own nodes ends", ok: true, want: "Ops/Next", live: []string{"Eng/Prep"},
			nodes: []portlc.Node{node("Eng/Prep", "Eng/Review"), node("Eng/Review", "Eng/Prep", "Ops/Next")}},
		{name: "a loop with no way out has no target", live: []string{"Eng/Prep"},
			nodes: []portlc.Node{node("Eng/Prep", "Eng/Review"), node("Eng/Review", "Eng/Prep")}},
		{name: "two different targets are ambiguous", live: []string{"Eng/Review"},
			nodes: []portlc.Node{node("Eng/Review", "Ops/Next", "Fin/Next")}},
		{name: "the end of the plan has no target", live: []string{"Eng/Approve"}, nodes: []portlc.Node{node("Eng/Approve")}},
		{name: "a live node the plan does not list has no target", live: []string{"Eng/Approve"}},
		{name: "a live node of another owner is not walked from", live: []string{"Ops/Other"},
			nodes: []portlc.Node{node("Ops/Other", "Ops/Next")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := forwardTarget(deliverable, tt.nodes, tt.live)
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}
