package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

type dashFixture struct {
	svc    *Dashboard
	store  *lifecyclemocks.MockStore
	engine *lifecyclemocks.MockWorkflowEngine
	grants *mocks.MockGrants
	hash   map[string][]byte
	epochs map[string][]byte
	locks  []string
	id     identity.Identity
	now    time.Time
}

func newDashFixture(t *testing.T, broad bool) *dashFixture {
	t.Helper()
	ctrl := gomock.NewController(t)
	f := &dashFixture{
		store: lifecyclemocks.NewMockStore(ctrl), engine: lifecyclemocks.NewMockWorkflowEngine(ctrl), grants: mocks.NewMockGrants(ctrl),
		hash: map[string][]byte{}, epochs: map[string][]byte{}, now: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC),
		id: identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{uuid.New(): identity.LevelReviewer}},
	}
	if broad {
		f.id.Roles = []string{identity.RoleTenderAdmin}
	}
	depts := mocks.NewMockSystemDepartments(ctrl)
	depts.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(access.SystemDepartments{}, nil).AnyTimes()
	cache := mocks.NewMockCache(ctrl)
	cache.EXPECT().HashGet(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, _ string, fields []string) map[string][]byte {
		out := map[string][]byte{}
		for _, k := range fields {
			if v, ok := f.hash[k]; ok {
				out[k] = v
			}
		}
		return out
	}).AnyTimes()
	cache.EXPECT().HashSet(gomock.Any(), "tnd:dash:"+f.id.TenantID.String()+":"+f.id.UserID.String(), gomock.Any(), 180*time.Second).
		Do(func(_ context.Context, _ string, fields map[string][]byte, _ time.Duration) {
			for k, v := range fields {
				f.hash[k] = v
			}
		}).AnyTimes()
	cache.EXPECT().GetMany(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, keys []string) map[string][]byte {
		out := map[string][]byte{}
		for _, k := range keys {
			if v, ok := f.epochs[k]; ok {
				out[k] = v
			}
		}
		return out
	}).AnyTimes()
	cache.EXPECT().Lock(gomock.Any(), gomock.Any(), 5*time.Second).DoAndReturn(func(_ context.Context, k string, _ time.Duration) bool {
		f.locks = append(f.locks, k)
		return len(f.locks) == 1
	}).AnyTimes()
	f.store.EXPECT().LiveStages(gomock.Any(), gomock.Any(), gomock.Any()).Return(map[uuid.UUID][]lifecycle.LiveStage{}, nil).AnyTimes()
	f.store.EXPECT().StagesOfInstances(gomock.Any(), gomock.Any(), gomock.Any()).Return(map[uuid.UUID]lifecycle.LiveStage{}, nil).AnyTimes()
	a := NewAccess(depts, f.grants, f.store)
	a.now = func() time.Time { return f.now }
	f.svc = NewDashboard(a, f.store, f.engine, cache)
	f.svc.now = func() time.Time { return f.now }
	f.svc.spawn = func(run func()) { run() }
	return f
}

func TestDashboardVisibility(t *testing.T) {
	f := newDashFixture(t, false)
	worked, other, granted, denied := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	f.store.EXPECT().TendersByIDs(gomock.Any(), f.id.TenantID, gomock.Any()).Return([]lifecycle.Tender{
		{ID: worked, State: lifecycle.StateActive}, {ID: other, State: lifecycle.StateActive},
		{ID: granted, Restricted: true, State: lifecycle.StateActive}, {ID: denied, Restricted: true, State: lifecycle.StateActive},
	}, nil)
	f.engine.EXPECT().MyOpenSteps(gomock.Any(), f.id).Return(nil, false, assert.AnError)
	f.grants.EXPECT().BatchCheck(gomock.Any(), f.id.TenantID, gomock.Len(2)).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, pairs []port.GrantPair) ([]access.Grant, error) {
			out := make([]access.Grant, len(pairs))
			for i, p := range pairs {
				if p.TenderID == granted {
					out[i] = access.Grant{Level: access.LevelView}
				}
			}
			return out, nil
		})
	f.store.EXPECT().WithDepartmentStanding(gomock.Any(), f.id.TenantID, gomock.Any(), gomock.Any()).Return([]uuid.UUID{worked}, nil)

	page, err := f.svc.Read(context.Background(), f.id, []uuid.UUID{worked, other, granted, denied})
	require.NoError(t, err)
	var shown []uuid.UUID
	for _, it := range page.Items {
		shown = append(shown, it.TenderID)
		assert.False(t, it.StepsComplete, "a failed engine read still answers, marked incomplete")
	}
	assert.Equal(t, []uuid.UUID{worked, granted}, shown, "Tenders without standing are left out without a trace")
	assert.Len(t, f.hash, 2, "the built items are cached")
}

func TestDashboardServesFreshItemsAndRebuildsStaleOnes(t *testing.T) {
	f := newDashFixture(t, true)
	fresh, old, secured := uuid.New(), uuid.New(), uuid.New()
	put := func(tid uuid.UUID, age time.Duration) {
		b, _ := json.Marshal(DashboardItem{TenderID: tid, BuiltAt: f.now.Add(-age)})
		f.hash[tid.String()] = b
	}
	put(fresh, 40*time.Second)
	put(old, 61*time.Second)
	put(secured, 20*time.Second)
	f.epochs[epochKey(f.id.TenantID, secured)] = []byte(strconv.FormatInt(f.now.Add(-10*time.Second).UnixMilli(), 10))
	sameInstant, garbled := uuid.New(), uuid.New()
	put(sameInstant, 20*time.Second)
	put(garbled, 20*time.Second)
	f.epochs[epochKey(f.id.TenantID, sameInstant)] = []byte(strconv.FormatInt(f.now.Add(-20*time.Second).UnixMilli(), 10))
	f.epochs[epochKey(f.id.TenantID, garbled)] = []byte("soon")

	// An epoch at the build time makes the item stale, and a value that is no number is ignored.
	f.store.EXPECT().TendersByIDs(gomock.Any(), f.id.TenantID, []uuid.UUID{old, secured, sameInstant}).Return([]lifecycle.Tender{
		{ID: old, State: lifecycle.StateActive}, {ID: secured, State: lifecycle.StateActive}, {ID: sameInstant, State: lifecycle.StateActive},
	}, nil)
	f.engine.EXPECT().MyOpenSteps(gomock.Any(), f.id).Return([]portlc.Step{}, true, nil)
	f.grants.EXPECT().BatchCheck(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

	page, err := f.svc.Read(context.Background(), f.id, []uuid.UUID{fresh, old, secured, sameInstant, garbled})
	require.NoError(t, err)
	require.Len(t, page.Items, 5)
	assert.Equal(t, f.now.Add(-40*time.Second), page.AsOf, "as_of is the oldest build time served")
	assert.Empty(t, f.locks, "no item is near its expiry")
}

// Each requested item is counted once: a hit under 45 seconds, a stale when it is served older than that and rebuilt
// ahead of expiry, a miss when it is absent, expired or built before its Tender's security epoch.
func TestDashboardCountsEachItemByResult(t *testing.T) {
	f := newDashFixture(t, true)
	m := mocks.NewMockMetrics(gomock.NewController(t))
	f.svc.WithMetrics(m)
	fresh, ageing, old, secured, absent := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	put := func(tid uuid.UUID, age time.Duration) {
		b, _ := json.Marshal(DashboardItem{TenderID: tid, BuiltAt: f.now.Add(-age)})
		f.hash[tid.String()] = b
	}
	put(fresh, 40*time.Second)
	put(ageing, 50*time.Second)
	put(old, 61*time.Second)
	put(secured, 20*time.Second)
	f.epochs[epochKey(f.id.TenantID, secured)] = []byte(strconv.FormatInt(f.now.Add(-10*time.Second).UnixMilli(), 10))
	f.store.EXPECT().TendersByIDs(gomock.Any(), f.id.TenantID, gomock.Any()).Return([]lifecycle.Tender{}, nil).AnyTimes()
	f.engine.EXPECT().MyOpenSteps(gomock.Any(), f.id).Return([]portlc.Step{}, true, nil).AnyTimes()
	m.EXPECT().CacheRequest(port.CacheDashboard, port.CacheHit).Times(1)
	m.EXPECT().CacheRequest(port.CacheDashboard, port.CacheStale).Times(1)
	m.EXPECT().CacheRequest(port.CacheDashboard, port.CacheMiss).Times(3)

	_, err := f.svc.Read(context.Background(), f.id, []uuid.UUID{fresh, ageing, old, secured, absent})
	require.NoError(t, err)
}

// failingCache is a cache whose reads fail.
type failingCache struct{ port.Cache }

func (failingCache) GetChecked(context.Context, string) ([]byte, error) { return nil, assert.AnError }
func (failingCache) HashGetChecked(context.Context, string, []string) (map[string][]byte, error) {
	return nil, assert.AnError
}

func TestDashboardCountsEachItemAsAnErrorWhenTheCacheFails(t *testing.T) {
	f := newDashFixture(t, true)
	m := mocks.NewMockMetrics(gomock.NewController(t))
	f.svc.WithMetrics(m)
	f.svc.cache = failingCache{f.svc.cache}
	a, b := uuid.New(), uuid.New()
	f.store.EXPECT().TendersByIDs(gomock.Any(), f.id.TenantID, []uuid.UUID{a, b}).Return([]lifecycle.Tender{
		{ID: a, State: lifecycle.StateActive}, {ID: b, State: lifecycle.StateActive},
	}, nil)
	f.engine.EXPECT().MyOpenSteps(gomock.Any(), f.id).Return([]portlc.Step{}, true, nil)
	m.EXPECT().CacheRequest(port.CacheDashboard, port.CacheError).Times(2)

	page, err := f.svc.Read(context.Background(), f.id, []uuid.UUID{a, b})
	require.NoError(t, err, "a cache failure assembles the items from the database (§11.2)")
	assert.Len(t, page.Items, 2)
}

// lifecycleEpochDownCache reads the dashboard hash and fails the read of the security epochs.
type lifecycleEpochDownCache struct{ port.Cache }

func (c lifecycleEpochDownCache) GetChecked(context.Context, string) ([]byte, error) {
	return nil, port.ErrCacheMiss
}

func (c lifecycleEpochDownCache) HashGetChecked(ctx context.Context, key string, fields []string) (map[string][]byte, error) {
	return c.HashGet(ctx, key, fields), nil
}

func (lifecycleEpochDownCache) GetManyChecked(context.Context, []string) (map[string][]byte, error) {
	return nil, assert.AnError
}

func TestDashboardRebuildsEveryItemWhenTheEpochReadFails(t *testing.T) {
	f := newDashFixture(t, true)
	m := mocks.NewMockMetrics(gomock.NewController(t))
	f.svc.WithMetrics(m)
	f.svc.cache = lifecycleEpochDownCache{f.svc.cache}
	tid := uuid.New()
	b, _ := json.Marshal(DashboardItem{TenderID: tid, Title: "cached", BuiltAt: f.now.Add(-30 * time.Second)})
	f.hash[tid.String()] = b
	f.store.EXPECT().TendersByIDs(gomock.Any(), f.id.TenantID, []uuid.UUID{tid}).
		Return([]lifecycle.Tender{{ID: tid, Title: "from the database", State: lifecycle.StateActive}}, nil)
	f.engine.EXPECT().MyOpenSteps(gomock.Any(), f.id).Return([]portlc.Step{}, true, nil)
	m.EXPECT().CacheRequest(port.CacheDashboard, port.CacheError).Times(1)

	page, err := f.svc.Read(context.Background(), f.id, []uuid.UUID{tid})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, "from the database", page.Items[0].Title, "an epoch that cannot be read leaves no cached item fresh (§11.1 rule 3)")
}

func TestDashboardRefreshesAheadOfExpiry(t *testing.T) {
	f := newDashFixture(t, true)
	ageing := uuid.New()
	b, _ := json.Marshal(DashboardItem{TenderID: ageing, Title: "old", BuiltAt: f.now.Add(-50 * time.Second)})
	f.hash[ageing.String()] = b
	f.store.EXPECT().TendersByIDs(gomock.Any(), f.id.TenantID, []uuid.UUID{ageing}).
		Return([]lifecycle.Tender{{ID: ageing, Title: "new", State: lifecycle.StateActive}}, nil).Times(1)
	f.engine.EXPECT().MyOpenSteps(gomock.Any(), f.id).Return([]portlc.Step{}, true, nil).Times(1)

	page, err := f.svc.Read(context.Background(), f.id, []uuid.UUID{ageing})
	require.NoError(t, err)
	assert.Equal(t, "old", page.Items[0].Title, "an item older than 45 seconds is served")
	var rebuilt DashboardItem
	require.NoError(t, json.Unmarshal(f.hash[ageing.String()], &rebuilt))
	assert.Equal(t, "new", rebuilt.Title, "and rebuilt for the next read")
	assert.Equal(t, []string{"tnd:dashlock:" + f.id.TenantID.String() + ":" + f.id.UserID.String()}, f.locks)

	_, err = f.svc.Read(context.Background(), f.id, []uuid.UUID{ageing})
	require.NoError(t, err)
	b, _ = json.Marshal(DashboardItem{TenderID: ageing, BuiltAt: f.now.Add(-50 * time.Second)})
	f.hash[ageing.String()] = b
	_, err = f.svc.Read(context.Background(), f.id, []uuid.UUID{ageing})
	require.NoError(t, err)
	assert.Len(t, f.locks, 2, "a held lock means another rebuild is running")
}

func TestDashboardGrantCheckFailureFailsTheRead(t *testing.T) {
	f := newDashFixture(t, true)
	tid := uuid.New()
	f.store.EXPECT().TendersByIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return([]lifecycle.Tender{{ID: tid, Restricted: true}}, nil)
	f.engine.EXPECT().MyOpenSteps(gomock.Any(), gomock.Any()).Return(nil, true, nil)
	f.grants.EXPECT().BatchCheck(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, errcode.New(errcode.TenderACLUnavailable, ""))
	_, err := f.svc.Read(context.Background(), f.id, []uuid.UUID{tid})
	assert.Equal(t, errcode.TenderACLUnavailable, codeOf(t, err))
}

// dashRig is a Tender Admin's dashboard over an empty cache and a store the test scripts.
func dashRig(t *testing.T) (*Dashboard, *lifecyclemocks.MockStore, *lifecyclemocks.MockWorkflowEngine, identity.Identity) {
	t.Helper()
	ctrl := gomock.NewController(t)
	store, engine := lifecyclemocks.NewMockStore(ctrl), lifecyclemocks.NewMockWorkflowEngine(ctrl)
	depts := mocks.NewMockSystemDepartments(ctrl)
	depts.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(access.SystemDepartments{}, nil).AnyTimes()
	cache := mocks.NewMockCache(ctrl)
	cache.EXPECT().HashGet(gomock.Any(), gomock.Any(), gomock.Any()).Return(map[string][]byte{}).AnyTimes()
	cache.EXPECT().GetMany(gomock.Any(), gomock.Any()).Return(map[string][]byte{}).AnyTimes()
	cache.EXPECT().HashSet(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	svc := NewDashboard(NewAccess(depts, mocks.NewMockGrants(ctrl), store), store, engine, cache)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	return svc, store, engine, id
}

func TestDashboardStoreFailuresAreReturned(t *testing.T) {
	down := errors.New("database down")
	tender := lifecycle.Tender{ID: uuid.New(), State: lifecycle.StateAssessing, Title: "Bridge works"}
	steps := func(engine *lifecyclemocks.MockWorkflowEngine) {
		engine.EXPECT().MyOpenSteps(gomock.Any(), gomock.Any()).Return(nil, true, nil)
	}
	t.Run("the Tenders cannot be read", func(t *testing.T) {
		svc, store, _, id := dashRig(t)
		store.EXPECT().TendersByIDs(gomock.Any(), id.TenantID, []uuid.UUID{tender.ID}).Return(nil, down)
		_, err := svc.Read(context.Background(), id, []uuid.UUID{tender.ID})
		assert.ErrorIs(t, err, down)
	})
	t.Run("the live Stages cannot be read", func(t *testing.T) {
		svc, store, engine, id := dashRig(t)
		store.EXPECT().TendersByIDs(gomock.Any(), id.TenantID, gomock.Any()).Return([]lifecycle.Tender{tender}, nil)
		steps(engine)
		store.EXPECT().LiveStages(gomock.Any(), id.TenantID, gomock.Any()).Return(nil, down)
		_, err := svc.Read(context.Background(), id, []uuid.UUID{tender.ID})
		assert.ErrorIs(t, err, down)
	})
	t.Run("the Stages of the open steps cannot be read", func(t *testing.T) {
		svc, store, engine, id := dashRig(t)
		store.EXPECT().TendersByIDs(gomock.Any(), id.TenantID, gomock.Any()).Return([]lifecycle.Tender{tender}, nil)
		steps(engine)
		store.EXPECT().LiveStages(gomock.Any(), id.TenantID, gomock.Any()).Return(map[uuid.UUID][]lifecycle.LiveStage{}, nil)
		store.EXPECT().StagesOfInstances(gomock.Any(), id.TenantID, gomock.Any()).Return(nil, down)
		_, err := svc.Read(context.Background(), id, []uuid.UUID{tender.ID})
		assert.ErrorIs(t, err, down)
	})
}

func TestDashboardListsTheCallersOpenStepsOnEachTender(t *testing.T) {
	svc, store, engine, id := dashRig(t)
	tender := lifecycle.Tender{ID: uuid.New(), State: lifecycle.StateActive, Title: "Bridge works"}
	instance, stage, step := uuid.New(), uuid.New(), uuid.New()
	store.EXPECT().TendersByIDs(gomock.Any(), id.TenantID, gomock.Any()).Return([]lifecycle.Tender{tender}, nil)
	engine.EXPECT().MyOpenSteps(gomock.Any(), gomock.Any()).Return([]portlc.Step{
		{ID: step, InstanceID: instance, NodeKey: "Eng/Prep", Status: "READY"}, {ID: uuid.New(), InstanceID: uuid.New(), NodeKey: "Elsewhere"},
	}, true, nil)
	store.EXPECT().LiveStages(gomock.Any(), id.TenantID, gomock.Any()).Return(map[uuid.UUID][]lifecycle.LiveStage{}, nil)
	store.EXPECT().StagesOfInstances(gomock.Any(), id.TenantID, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, instances []uuid.UUID) (map[uuid.UUID]lifecycle.LiveStage, error) {
			assert.Contains(t, instances, instance, "the instances of the caller's open steps are asked for")
			return map[uuid.UUID]lifecycle.LiveStage{instance: {ID: stage, TenderID: tender.ID}}, nil
		})

	page, err := svc.Read(context.Background(), id, []uuid.UUID{tender.ID})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Len(t, page.Items[0].MyOpenSteps, 1, "a step of an instance no listed Stage holds is left out")
	assert.Equal(t, OpenStep{StepID: step, StageID: stage, NodeKey: "Eng/Prep", Status: "READY"}, page.Items[0].MyOpenSteps[0])
	assert.True(t, page.Items[0].StepsComplete)
}
