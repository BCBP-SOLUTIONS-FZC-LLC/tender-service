package lifecycle

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

type bindingFixture struct {
	svc     *Bindings
	store   *lifecyclemocks.MockBindingStore
	catalog *lifecyclemocks.MockWorkflowCatalog
	log     *mocks.MockEvidenceLog
	id      identity.Identity
}

func newBindingFixture(t *testing.T) *bindingFixture {
	t.Helper()
	ctrl := gomock.NewController(t)
	f := &bindingFixture{
		store: lifecyclemocks.NewMockBindingStore(ctrl), catalog: lifecyclemocks.NewMockWorkflowCatalog(ctrl),
		log: mocks.NewMockEvidenceLog(ctrl),
		id:  identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenantAdmin}},
	}
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	f.svc = NewBindings(tx, f.store, f.catalog, f.log)
	return f
}

func (f *bindingFixture) published(wid uuid.UUID) {
	v := uuid.New()
	f.catalog.EXPECT().Workflow(gomock.Any(), f.id, wid).Return(portlc.Workflow{ID: wid, PublishedVersion: &v}, nil)
}

func (f *bindingFixture) appendsTenantEntry(t *testing.T, removed bool) {
	f.log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		assert.Equal(t, lifecycle.EntryBindingChanged, d.EntryType)
		assert.Equal(t, f.id.TenantID, d.ChainKey, "the tenant chain (§7.1.26 step 5)")
		assert.Equal(t, removed, d.Payload["removed"])
		return evidence.Entry{Draft: d, Seq: 1}, nil
	})
}

func TestBindingPut(t *testing.T) {
	f := newBindingFixture(t)
	wid := uuid.New()
	f.published(wid)
	in := lifecycle.Binding{WorkflowID: wid, StageType: "vendor_bid_evaluation", PerPackage: true}
	f.store.EXPECT().UpsertBinding(gomock.Any(), gomock.Any(), f.id.TenantID, in).Return(lifecycle.Binding{WorkflowID: wid, RecordVersion: 1}, nil)
	f.appendsTenantEntry(t, false)
	got, err := f.svc.Put(context.Background(), f.id, in)
	require.NoError(t, err)
	assert.Equal(t, int64(1), got.RecordVersion)
}

func TestBindingPutRefusals(t *testing.T) {
	wid := uuid.New()
	tests := []struct {
		name  string
		roles []string
		in    lifecycle.Binding
		setup func(f *bindingFixture)
		want  string
	}{
		{name: "tender admin cannot bind", roles: []string{identity.RoleTenderAdmin}, in: lifecycle.Binding{StageType: "generic"}, want: "ROLE_INSUFFICIENT"},
		{name: "unknown stage type", in: lifecycle.Binding{StageType: "nope"}, want: "VALIDATION_FAILED"},
		{name: "per package on a stage-level type", in: lifecycle.Binding{StageType: "bid_preparation", PerPackage: true}, want: "WORKFLOW_BINDING_INVALID"},
		{name: "unpublished", in: lifecycle.Binding{WorkflowID: wid, StageType: "generic"}, want: "WORKFLOW_NOT_PUBLISHED",
			setup: func(f *bindingFixture) {
				f.catalog.EXPECT().Workflow(gomock.Any(), gomock.Any(), wid).Return(portlc.Workflow{ID: wid}, nil)
			}},
		{name: "second package workflow", in: lifecycle.Binding{WorkflowID: wid, StageType: "vendor_bid_evaluation", PerPackage: true}, want: "PACKAGE_WORKFLOW_ALREADY_BOUND",
			setup: func(f *bindingFixture) {
				f.published(wid)
				f.store.EXPECT().UpsertBinding(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(lifecycle.Binding{}, lifecycle.ErrPackageWorkflowBound)
			}},
		{name: "second stage-level workflow", in: lifecycle.Binding{WorkflowID: wid, StageType: "bid_preparation"}, want: "STAGE_BINDING_EXISTS",
			setup: func(f *bindingFixture) {
				f.published(wid)
				f.store.EXPECT().UpsertBinding(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(lifecycle.Binding{}, lifecycle.ErrStageBindingExists)
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newBindingFixture(t)
			if tt.roles != nil {
				f.id.Roles = tt.roles
			}
			if tt.setup != nil {
				tt.setup(f)
			}
			_, err := f.svc.Put(context.Background(), f.id, tt.in)
			assert.Equal(t, tt.want, codeOf(t, err).Name())
		})
	}
}

func TestBindingDelete(t *testing.T) {
	f := newBindingFixture(t)
	wid := uuid.New()
	f.store.EXPECT().Binding(gomock.Any(), f.id.TenantID, wid).Return(lifecycle.Binding{WorkflowID: wid, StageType: "generic"}, nil)
	f.store.EXPECT().DeleteBinding(gomock.Any(), f.id.TenantID, wid).Return(true, nil)
	f.appendsTenantEntry(t, true)
	require.NoError(t, f.svc.Delete(context.Background(), f.id, wid))

	f.store.EXPECT().Binding(gomock.Any(), f.id.TenantID, wid).Return(lifecycle.Binding{}, lifecycle.ErrNotFound)
	require.NoError(t, f.svc.Delete(context.Background(), f.id, wid), "an absent binding is removed already")
}

func TestBindingListRoles(t *testing.T) {
	f := newBindingFixture(t)
	f.id.Roles = []string{identity.RoleTenderAdmin}
	f.store.EXPECT().Bindings(gomock.Any(), f.id.TenantID).Return(nil, nil)
	_, err := f.svc.List(context.Background(), f.id)
	require.NoError(t, err)

	f.id.Roles = nil
	_, err = f.svc.List(context.Background(), f.id)
	assert.Equal(t, errcode.RoleInsufficient, codeOf(t, err))
}

func TestBindingListTenantAdminWithoutTenderAdminRole(t *testing.T) {
	f := newBindingFixture(t)
	require.NotContains(t, f.id.Roles, identity.RoleTenderAdmin)
	want := []lifecycle.Binding{{WorkflowID: uuid.New(), StageType: "generic", RecordVersion: 1}}
	f.store.EXPECT().Bindings(gomock.Any(), f.id.TenantID).Return(want, nil)
	got, err := f.svc.List(context.Background(), f.id)
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestBindingFailuresOfThePeersAreReturned(t *testing.T) {
	down := errors.New("peer down")
	wid := uuid.New()
	in := lifecycle.Binding{WorkflowID: wid, StageType: "generic"}

	t.Run("the catalog cannot be read", func(t *testing.T) {
		f := newBindingFixture(t)
		f.catalog.EXPECT().Workflow(gomock.Any(), f.id, wid).Return(portlc.Workflow{}, down)
		_, err := f.svc.Put(context.Background(), f.id, in)
		assert.ErrorIs(t, err, down, "nothing is stored for a workflow that could not be read")
	})
	t.Run("the binding cannot be stored", func(t *testing.T) {
		f := newBindingFixture(t)
		f.published(wid)
		f.store.EXPECT().UpsertBinding(gomock.Any(), gomock.Any(), f.id.TenantID, in).Return(lifecycle.Binding{}, down)
		_, err := f.svc.Put(context.Background(), f.id, in)
		assert.ErrorIs(t, err, down, "no evidence entry follows a failed store")
	})
	t.Run("a deletion is for a tenant admin", func(t *testing.T) {
		f := newBindingFixture(t)
		f.id.Roles = []string{identity.RoleTenderAdmin}
		e, ok := errcode.As(f.svc.Delete(context.Background(), f.id, wid))
		require.True(t, ok)
		assert.Equal(t, errcode.RoleInsufficient, e.Code)
	})
	t.Run("the binding to delete cannot be read", func(t *testing.T) {
		f := newBindingFixture(t)
		f.store.EXPECT().Binding(gomock.Any(), f.id.TenantID, wid).Return(lifecycle.Binding{}, down)
		assert.ErrorIs(t, f.svc.Delete(context.Background(), f.id, wid), down)
	})
	t.Run("the binding cannot be deleted", func(t *testing.T) {
		f := newBindingFixture(t)
		f.store.EXPECT().Binding(gomock.Any(), f.id.TenantID, wid).Return(lifecycle.Binding{WorkflowID: wid, StageType: "generic"}, nil)
		f.store.EXPECT().DeleteBinding(gomock.Any(), f.id.TenantID, wid).Return(false, down)
		assert.ErrorIs(t, f.svc.Delete(context.Background(), f.id, wid), down, "no evidence entry follows a failed delete")
	})
}

func TestBindingDeleteLostRaceWritesNoEntry(t *testing.T) {
	f := newBindingFixture(t)
	wid := uuid.New()
	f.store.EXPECT().Binding(gomock.Any(), f.id.TenantID, wid).Return(lifecycle.Binding{WorkflowID: wid, StageType: "generic"}, nil)
	f.store.EXPECT().DeleteBinding(gomock.Any(), f.id.TenantID, wid).Return(false, nil)
	require.NoError(t, f.svc.Delete(context.Background(), f.id, wid), "a concurrent removal already took the row; the evidence chain holds one removal")
}

func TestBindingPutUnknownStageTypeNamesTheField(t *testing.T) {
	f := newBindingFixture(t)
	_, err := f.svc.Put(context.Background(), f.id, lifecycle.Binding{StageType: "nope"})
	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.ValidationFailed, e.Code)
	assert.Equal(t, []errcode.FieldError{{Field: "stage_type", Message: "is not a stage type"}}, e.Fields)
}
