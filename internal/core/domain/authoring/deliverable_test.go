package authoring_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
)

func TestDeliverableDepartments(t *testing.T) {
	owner, contributor, stranger := uuid.New(), uuid.New(), uuid.New()
	d := authoring.Deliverable{OwningDepartmentID: owner, ContributingDepartments: []uuid.UUID{contributor}}

	assert.Equal(t, []uuid.UUID{owner, contributor}, d.Departments(), "the owner comes first")
	assert.True(t, d.HasDepartment(owner))
	assert.True(t, d.HasDepartment(contributor))
	assert.False(t, d.HasDepartment(stranger))
}

func TestDeliverableIsOpenUntilApprovedOrAbandoned(t *testing.T) {
	for state, open := range map[authoring.DeliverableState]bool{
		authoring.DeliverableInPreparation:    true,
		authoring.DeliverableInReview:         true,
		authoring.DeliverableAwaitingApproval: true,
		authoring.DeliverableApproved:         false,
		authoring.DeliverableAbandoned:        false,
	} {
		assert.Equal(t, open, authoring.Deliverable{State: state}.Open(), state)
	}
}

func TestNodeKeysHeldTier(t *testing.T) {
	key := func(s string) *string { return &s }
	nodes := authoring.NodeKeys{Prepare: key("p"), Review: key("r"), Approve: key("a")}

	assert.Equal(t, authoring.TierReview, nodes.HeldTier([]string{"other", "r"}))
	assert.Equal(t, authoring.TierApprove, nodes.HeldTier([]string{"p", "a"}), "the highest live tier is held")
	assert.Equal(t, authoring.Tier(0), nodes.HeldTier([]string{"other"}), "no node of the Deliverable is live")
	assert.Equal(t, authoring.Tier(0), nodes.HeldTier(nil))
	assert.Equal(t, authoring.Tier(0), authoring.NodeKeys{Prepare: key("p")}.HeldTier([]string{"r"}), "a tier with no node key is never held")
}
