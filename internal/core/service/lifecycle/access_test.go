package lifecycle

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

func TestStandingByStepHolding(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, engine := lifecyclemocks.NewMockStore(ctrl), lifecyclemocks.NewMockWorkflowEngine(ctrl)
	depts := mocks.NewMockSystemDepartments(ctrl)
	depts.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(access.SystemDepartments{}, nil).AnyTimes()
	a := NewAccess(depts, mocks.NewMockGrants(ctrl), store).WithSteps(engine)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	held, other, inst := uuid.New(), uuid.New(), uuid.New()

	store.EXPECT().WorkingDepartments(gomock.Any(), id.TenantID, gomock.Any()).Return(nil, nil).Times(2)
	engine.EXPECT().OpenSteps(gomock.Any(), id, nil, &id.UserID).Return([]portlc.Step{{InstanceID: inst}}, nil).Times(2)
	store.EXPECT().StagesOfInstances(gomock.Any(), id.TenantID, []uuid.UUID{inst}).
		Return(map[uuid.UUID]lifecycle.LiveStage{inst: {TenderID: held}}, nil).Times(2)

	require.NoError(t, a.Standing(context.Background(), id, lifecycle.Tender{ID: held}, access.LevelView, false),
		"the holder of an open step of the Tender's workflow has standing (§7.1.0)")
	err := a.Standing(context.Background(), id, lifecycle.Tender{ID: other}, access.LevelView, false)
	assert.Equal(t, errcode.TenderNotFound, codeOf(t, err))
}

func TestSharedDepartmentGivesViewOnly(t *testing.T) {
	ctrl := gomock.NewController(t)
	store := lifecyclemocks.NewMockStore(ctrl)
	depts := mocks.NewMockSystemDepartments(ctrl)
	depts.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(access.SystemDepartments{}, nil).AnyTimes()
	a := NewAccess(depts, mocks.NewMockGrants(ctrl), store)
	dept := uuid.New()
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{dept: identity.LevelApprover}}
	tender := lifecycle.Tender{ID: uuid.New(), SharedDepartmentIDs: []uuid.UUID{dept}}

	require.NoError(t, a.Standing(context.Background(), id, tender, access.LevelView, false))
	store.EXPECT().WorkingDepartments(gomock.Any(), id.TenantID, tender.ID).Return(nil, nil)
	err := a.Standing(context.Background(), id, tender, access.LevelEdit, false)
	assert.Equal(t, errcode.TenderNotFound, codeOf(t, err), "a shared department may read and act on nothing (§12.5)")
}
