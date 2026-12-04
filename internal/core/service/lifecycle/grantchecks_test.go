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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

type grantCheckRig struct {
	svc    *GrantChecks
	store  *lifecyclemocks.MockStore
	grants *mocks.MockGrants
	engine *lifecyclemocks.MockWorkflowEngine
	outbox *mocks.MockOutbox
	tenant uuid.UUID
}

func newGrantCheckRig(t *testing.T) *grantCheckRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	r := &grantCheckRig{store: lifecyclemocks.NewMockStore(ctrl), grants: mocks.NewMockGrants(ctrl),
		engine: lifecyclemocks.NewMockWorkflowEngine(ctrl), outbox: mocks.NewMockOutbox(ctrl), tenant: uuid.New()}
	r.svc = NewGrantChecks(tx, r.store, r.grants, r.engine, r.outbox)
	return r
}

func TestReassignedTaskOnARestrictedTender(t *testing.T) {
	down := errors.New("peer down")
	tender, stage, task, user := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	restricted := lifecycle.Tender{ID: tender, Restricted: true}

	t.Run("the grant cannot be checked", func(t *testing.T) {
		r := newGrantCheckRig(t)
		r.store.EXPECT().Get(gomock.Any(), r.tenant, tender).Return(restricted, nil)
		r.grants.EXPECT().Check(gomock.Any(), r.tenant, tender, user, true).Return(access.Grant{}, down)
		assert.ErrorIs(t, r.svc.Reassigned(context.Background(), r.tenant, tender, stage, task, user), down, "nothing is published on an unchecked grant")
	})
	t.Run("a user with edit level needs nothing", func(t *testing.T) {
		r := newGrantCheckRig(t)
		r.store.EXPECT().Get(gomock.Any(), r.tenant, tender).Return(restricted, nil)
		r.grants.EXPECT().Check(gomock.Any(), r.tenant, tender, user, true).Return(access.Grant{Level: access.LevelEdit}, nil)
		require.NoError(t, r.svc.Reassigned(context.Background(), r.tenant, tender, stage, task, user))
	})
	t.Run("a user with no grant is reported to the Tender Admin", func(t *testing.T) {
		r := newGrantCheckRig(t)
		r.store.EXPECT().Get(gomock.Any(), r.tenant, tender).Return(restricted, nil)
		r.grants.EXPECT().Check(gomock.Any(), r.tenant, tender, user, true).Return(access.Grant{}, nil)
		r.outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, events ...port.Event) error {
			require.Len(t, events, 1)
			assert.Equal(t, lifecycle.EventGrantRequired, events[0].Type)
			assert.Equal(t, ReasonReassignedWithoutGrant, events[0].Payload.(map[string]any)["reason"])
			return nil
		})
		require.NoError(t, r.svc.Reassigned(context.Background(), r.tenant, tender, stage, task, user))
	})
}

func TestRevokedMemberOpenTasks(t *testing.T) {
	down := errors.New("peer down")
	user, instance, stage, tender, step := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	open := []portlc.Step{{ID: step, InstanceID: instance}}

	t.Run("the engine cannot be read", func(t *testing.T) {
		r := newGrantCheckRig(t)
		r.engine.EXPECT().OpenSteps(gomock.Any(), gomock.Any(), gomock.Nil(), gomock.Any()).Return(nil, down)
		assert.ErrorIs(t, r.svc.MembershipRevoked(context.Background(), r.tenant, user), down)
	})
	t.Run("the Stages of the instances cannot be read", func(t *testing.T) {
		r := newGrantCheckRig(t)
		r.engine.EXPECT().OpenSteps(gomock.Any(), gomock.Any(), gomock.Nil(), gomock.Any()).Return(open, nil)
		r.store.EXPECT().StagesOfInstances(gomock.Any(), r.tenant, []uuid.UUID{instance}).Return(nil, down)
		assert.ErrorIs(t, r.svc.MembershipRevoked(context.Background(), r.tenant, user), down, "no event is published")
	})
	t.Run("a task of an instance no Stage holds publishes nothing", func(t *testing.T) {
		r := newGrantCheckRig(t)
		r.engine.EXPECT().OpenSteps(gomock.Any(), gomock.Any(), gomock.Nil(), gomock.Any()).Return(open, nil)
		r.store.EXPECT().StagesOfInstances(gomock.Any(), r.tenant, []uuid.UUID{instance}).Return(map[uuid.UUID]lifecycle.LiveStage{}, nil)
		require.NoError(t, r.svc.MembershipRevoked(context.Background(), r.tenant, user))
	})
	t.Run("a task of a Stage is reported with its Tender", func(t *testing.T) {
		r := newGrantCheckRig(t)
		r.engine.EXPECT().OpenSteps(gomock.Any(), gomock.Any(), gomock.Nil(), gomock.Any()).Return(open, nil)
		r.store.EXPECT().StagesOfInstances(gomock.Any(), r.tenant, []uuid.UUID{instance}).Return(
			map[uuid.UUID]lifecycle.LiveStage{instance: {ID: stage, TenderID: tender}}, nil)
		r.outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, events ...port.Event) error {
			require.Len(t, events, 1)
			assert.Equal(t, tender, events[0].OrderingKey)
			assert.Equal(t, ReasonMembershipRevoked, events[0].Payload.(map[string]any)["reason"])
			return nil
		})
		require.NoError(t, r.svc.MembershipRevoked(context.Background(), r.tenant, user))
	})
}
