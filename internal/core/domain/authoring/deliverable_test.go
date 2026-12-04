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
