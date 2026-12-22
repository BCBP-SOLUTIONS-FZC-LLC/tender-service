package lifecycle

import (
	"context"
	"errors"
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

func TestContractsStanding(t *testing.T) {
	ctrl := gomock.NewController(t)
	contracts := uuid.New()
	depts := mocks.NewMockSystemDepartments(ctrl)
	depts.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(access.SystemDepartments{Contracts: contracts}, nil).AnyTimes()
	a := NewAccess(depts, mocks.NewMockGrants(ctrl), lifecyclemocks.NewMockStore(ctrl))
	in := func(level identity.Level) identity.Identity {
		return identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{contracts: level}}
	}
	ctx := context.Background()

	level, err := a.ContractsLevel(ctx, in(identity.LevelReviewer))
	require.NoError(t, err)
	assert.Equal(t, identity.LevelReviewer, level)
	level, err = a.ContractsLevel(ctx, identity.Identity{TenantID: uuid.New()})
	require.NoError(t, err)
	assert.Equal(t, identity.LevelNone, level, "a caller outside the department has no level")

	require.NoError(t, a.RequireContractsApprover(ctx, in(identity.LevelApprover)))
	err = a.RequireContractsApprover(ctx, in(identity.LevelReviewer))
	assert.Equal(t, errcode.RoleInsufficient, codeOf(t, err), "approver level is the bar (§7.6.14 step 2)")
	err = a.RequireContractsApprover(ctx, identity.Identity{TenantID: uuid.New()})
	assert.Equal(t, errcode.RoleInsufficient, codeOf(t, err))
}

func TestContractsStandingWithoutTheDepartment(t *testing.T) {
	ctrl := gomock.NewController(t)
	depts := mocks.NewMockSystemDepartments(ctrl)
	depts.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(access.SystemDepartments{}, nil)
	a := NewAccess(depts, mocks.NewMockGrants(ctrl), lifecyclemocks.NewMockStore(ctrl))
	id := identity.Identity{TenantID: uuid.New(), Departments: map[uuid.UUID]identity.Level{uuid.Nil: identity.LevelApprover}}
	level, err := a.ContractsLevel(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, identity.LevelNone, level, "a tenant with no Contracts department admits no one")
}

func TestContractsStandingFailsWithTheCatalogue(t *testing.T) {
	ctrl := gomock.NewController(t)
	depts := mocks.NewMockSystemDepartments(ctrl)
	depts.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(access.SystemDepartments{}, errcode.New(errcode.DepartmentsUnavailable, ""))
	a := NewAccess(depts, mocks.NewMockGrants(ctrl), lifecyclemocks.NewMockStore(ctrl))
	err := a.RequireContractsApprover(context.Background(), identity.Identity{TenantID: uuid.New()})
	assert.Equal(t, errcode.DepartmentsUnavailable, codeOf(t, err))
}

func TestAccessFailuresOfTheCataloguePeersAndStoresAreReturned(t *testing.T) {
	down := errors.New("peer down")
	ctrl := gomock.NewController(t)
	store, grants := lifecyclemocks.NewMockStore(ctrl), mocks.NewMockGrants(ctrl)
	depts := mocks.NewMockSystemDepartments(ctrl)
	a := NewAccess(depts, grants, store)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	tender := lifecycle.Tender{ID: uuid.New(), TenantID: id.TenantID}

	depts.EXPECT().Resolve(gomock.Any(), id.TenantID).Return(access.SystemDepartments{}, down).Times(2)
	assert.ErrorIs(t, a.RequireTenderBDOrAdmin(context.Background(), id), down, "a caller who is no admin needs the Tender/BD department")
	assert.ErrorIs(t, a.Prepare(context.Background(), id), down)

	depts.EXPECT().Resolve(gomock.Any(), id.TenantID).Return(access.SystemDepartments{}, nil).AnyTimes()
	store.EXPECT().WorkingDepartments(gomock.Any(), id.TenantID, tender.ID).Return(nil, down)
	assert.ErrorIs(t, a.Standing(context.Background(), id, tender, access.LevelView, false), down, "an unreadable working-department list fails the read")

	tender.Restricted = true
	grants.EXPECT().BatchCheck(gomock.Any(), id.TenantID, gomock.Any()).Return(nil, down)
	_, err := a.grantsOf(context.Background(), id.TenantID, tender.ID, []uuid.UUID{id.UserID})
	assert.ErrorIs(t, err, down)
	grants.EXPECT().BatchCheck(gomock.Any(), id.TenantID, gomock.Any()).Return(nil, down)
	_, err = a.VisibleRestricted(context.Background(), id, []uuid.UUID{tender.ID})
	assert.ErrorIs(t, err, down, "no restricted Tender is shown on an unchecked grant")

	engine := lifecyclemocks.NewMockWorkflowEngine(ctrl)
	steps := a.WithSteps(engine)
	engine.EXPECT().OpenSteps(gomock.Any(), id, nil, &id.UserID).Return([]portlc.Step{{InstanceID: uuid.New()}}, nil)
	store.EXPECT().StagesOfInstances(gomock.Any(), id.TenantID, gomock.Any()).Return(nil, down)
	_, err = steps.holdsStepOf(context.Background(), id, []uuid.UUID{tender.ID})
	assert.ErrorIs(t, err, down)
}

func TestContractsApproverNeedsTheApproverLevel(t *testing.T) {
	ctrl := gomock.NewController(t)
	contracts := uuid.New()
	depts := mocks.NewMockSystemDepartments(ctrl)
	depts.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(access.SystemDepartments{Contracts: contracts}, nil).AnyTimes()
	a := NewAccess(depts, mocks.NewMockGrants(ctrl), lifecyclemocks.NewMockStore(ctrl))
	reviewer := identity.Identity{TenantID: uuid.New(), Departments: map[uuid.UUID]identity.Level{contracts: identity.LevelReviewer}}
	assert.Equal(t, errcode.RoleInsufficient, codeOf(t, a.RequireContractsApprover(context.Background(), reviewer)), "a reviewer is not an approver")
	approver := identity.Identity{TenantID: uuid.New(), Departments: map[uuid.UUID]identity.Level{contracts: identity.LevelApprover}}
	require.NoError(t, a.RequireContractsApprover(context.Background(), approver))
}

func TestStandingOnAnUnrestrictedTenderByDepartment(t *testing.T) {
	bd, working := uuid.New(), uuid.New()
	ctrl := gomock.NewController(t)
	store := lifecyclemocks.NewMockStore(ctrl)
	depts := mocks.NewMockSystemDepartments(ctrl)
	depts.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(access.SystemDepartments{TenderBD: bd}, nil).AnyTimes()
	a := NewAccess(depts, mocks.NewMockGrants(ctrl), store)
	in := func(dept uuid.UUID) identity.Identity {
		return identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{dept: identity.LevelPreparator}}
	}
	tender := lifecycle.Tender{ID: uuid.New()}
	ctx := context.Background()

	// The store has no expectation yet: Tender/BD is broad and reads no working department.
	require.NoError(t, a.Standing(ctx, in(bd), tender, access.LevelEdit, true))
	member := in(working)
	store.EXPECT().WorkingDepartments(gomock.Any(), member.TenantID, tender.ID).Return([]uuid.UUID{working}, nil).Times(2)
	for _, need := range []access.Level{access.LevelView, access.LevelEdit} {
		require.NoError(t, a.Standing(ctx, member, tender, need, false), "a working department has standing at %v", need)
	}
}

func TestNoStepIsReadWithoutAStepClientOrATender(t *testing.T) {
	ctrl := gomock.NewController(t)
	a := NewAccess(mocks.NewMockSystemDepartments(ctrl), mocks.NewMockGrants(ctrl), lifecyclemocks.NewMockStore(ctrl))
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}

	held, err := a.holdsStepOf(context.Background(), id, []uuid.UUID{uuid.New()})
	require.NoError(t, err)
	assert.Empty(t, held)
	// The engine has no expectation: no Tender, no call.
	held, err = a.WithSteps(lifecyclemocks.NewMockWorkflowEngine(ctrl)).holdsStepOf(context.Background(), id, nil)
	require.NoError(t, err)
	assert.Empty(t, held)
}
