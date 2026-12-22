//go:build integration

package postgres_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// memCache is an in-memory cache with no expiry.
type memCache struct {
	mu sync.Mutex
	m  map[string][]byte
}

func (c *memCache) Get(_ context.Context, key string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.m[key]
	return v, ok
}

func (c *memCache) Set(_ context.Context, key string, value []byte, _ time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.m[key] = value
}

func (c *memCache) Delete(_ context.Context, keys ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, k := range keys {
		delete(c.m, k)
	}
}

func (c *memCache) GetMany(ctx context.Context, keys []string) map[string][]byte {
	out := map[string][]byte{}
	for _, k := range keys {
		if v, ok := c.Get(ctx, k); ok {
			out[k] = v
		}
	}
	return out
}

func (c *memCache) HashGet(context.Context, string, []string) map[string][]byte       { return nil }
func (c *memCache) HashSet(context.Context, string, map[string][]byte, time.Duration) {}
func (c *memCache) Lock(context.Context, string, time.Duration) bool                  { return true }

type authoringEnv struct {
	*readsEnv
	svc      *svcauth.Authoring
	deps     svcauth.Deps
	cache    *memCache
	store    *pgauth.Store
	profiles *mocks.MockProfileSource
	writes   *write.Runner
	// preparator holds the prepare step and the owning department's preparator level.
	preparator identity.Identity
}

func newAuthoringEnv(t *testing.T) *authoringEnv {
	t.Helper()
	r := newReadsEnv(t)
	ctrl := gomock.NewController(t)
	prof, err := profile.Parse([]byte(assignmentProfile))
	require.NoError(t, err)
	profiles := mocks.NewMockProfileSource(ctrl)
	profiles.EXPECT().Pinned(gomock.Any(), r.id.TenantID, "v7").Return(prof, nil).AnyTimes()
	profiles.EXPECT().Latest(gomock.Any(), r.id.TenantID).Return(prof, nil).AnyTimes()
	pool := tenantPool(t, postgres.RoleApp)
	store := pgauth.NewStore(pool)
	tx := postgres.NewTransactor(pool)
	cache := &memCache{m: map[string][]byte{}}
	writes := write.NewRunner(tx, pgidem.NewStore())
	deps := svcauth.Deps{
		Tx: tx, Store: store, Reads: store, Tenders: svclc.NewGate(r.tenders), Engine: r.engine, Grants: r.grants,
		Profiles: profiles, Objects: r.objects, Crypto: openCrypto{}, Cache: cache, Evidence: pgevidence.NewLog(),
		Outbox: postgres.NewOutbox(), Writes: writes, Lease: 10 * time.Second,
		FileMaxBytes: 1 << 30,
	}
	svc := svcauth.New(deps)
	r.reads = svcauth.NewReads(svcauth.ReadsDeps{
		Store: store, Tenders: svclc.NewGate(r.tenders), Engine: r.engine, Grants: r.grants, Profiles: profiles, Objects: r.objects,
		Crypto: openCrypto{},
	})
	prep := identity.Identity{TenantID: r.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{engDept: identity.LevelPreparator}}
	r.engine.steps = []portlc.Step{{ID: uuid.New(), InstanceID: r.instance, NodeKey: "Eng/Prep", Status: "READY", Holders: []uuid.UUID{prep.UserID}}}
	return &authoringEnv{readsEnv: r, svc: svc, deps: deps, cache: cache, store: store, profiles: profiles, writes: writes, preparator: prep}
}

func TestDraftSaveReadAndDiscard(t *testing.T) {
	e := newAuthoringEnv(t)
	scope := e.section(t, "scope")

	saved, err := e.svc.SaveDraft(e.ctx, e.preparator, e.tender, scope, "First thoughts.", 0)
	require.NoError(t, err)
	assert.Equal(t, int64(1), saved.RecordVersion)
	_, err = e.svc.SaveDraft(e.ctx, e.preparator, e.tender, scope, "Again from zero.", 0)
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err), "a draft that appeared when 0 was sent (§7.3.3 step 6)")
	saved, err = e.svc.SaveDraft(e.ctx, e.preparator, e.tender, scope, "Second thoughts.", 1)
	require.NoError(t, err)
	assert.Equal(t, int64(2), saved.RecordVersion)
	var stored string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT protected FROM section_draft WHERE section_id = $1`, scope).Scan(&stored))
	assert.NotContains(t, stored, "Second thoughts.", "the draft is stored sealed")

	got, err := e.svc.Draft(e.ctx, e.id, e.tender, scope)
	require.NoError(t, err)
	assert.Equal(t, "Second thoughts.", got.Text)
	assert.Equal(t, "not_started", string(got.SectionState), "a save moves no state (§7.3.3 step 7)")
	assert.Empty(t, entryTypes(t, e.tender)[2:], "a draft never enters the log")

	e.engine.steps = nil
	_, err = e.svc.SaveDraft(e.ctx, e.preparator, e.tender, scope, "From the cache.", 2)
	require.NoError(t, err, "the draft routes read a cached step holder (§7.3.1 rule 7)")
	err = e.svc.DiscardDraft(e.ctx, e.preparator, e.tender, scope, 3)
	assert.Equal(t, "NOT_STEP_HOLDER", codeName(t, err), "a discard reads the step uncached (§7.3.4 step 1)")

	err = e.svc.DiscardDraft(e.ctx, e.id, e.tender, scope, 1)
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err))
	require.NoError(t, e.svc.DiscardDraft(e.ctx, e.id, e.tender, scope, 3), "a Tender Admin may discard (§7.3.4 step 1)")
	_, err = e.svc.Draft(e.ctx, e.id, e.tender, scope)
	assert.Equal(t, "DRAFT_NOT_FOUND", codeName(t, err))
	err = e.svc.DiscardDraft(e.ctx, e.id, e.tender, scope, 1)
	assert.Equal(t, "DRAFT_NOT_FOUND", codeName(t, err))
}

func TestDraftSaveRefusals(t *testing.T) {
	e := newAuthoringEnv(t)
	scope := e.section(t, "scope")
	outsider := identity.Identity{TenantID: e.id.TenantID, UserID: e.preparator.UserID, Departments: map[uuid.UUID]identity.Level{finDept: identity.LevelApprover}}
	_, err := e.svc.SaveDraft(e.ctx, outsider, e.tender, scope, "x", 0)
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err), "a preparator or above in the owning department (§7.3.3 step 2)")

	other := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: e.preparator.Departments}
	_, err = e.svc.SaveDraft(e.ctx, other, e.tender, scope, "x", 0)
	assert.Equal(t, "NOT_STEP_HOLDER", codeName(t, err))

	_, err = admin(t).Exec(context.Background(), `UPDATE deliverable SET state = 'in_preparation' WHERE id = $1`, e.deliverable)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE deliverable SET state = 'in_review' WHERE id = $1`, e.deliverable)
	require.NoError(t, err)
	_, err = e.svc.SaveDraft(e.ctx, e.preparator, e.tender, scope, "x", 0)
	assert.Equal(t, "DELIVERABLE_STATE_CONFLICT", codeName(t, err), "a Deliverable past preparation (§7.3.3 step 4)")
}

func TestDraftWritesFailWholeOnAnyDependencyFailure(t *testing.T) {
	e := newAuthoringEnv(t)
	scope := e.section(t, "scope")
	f := newArmedFaults(t)
	svc := e.failing(f)

	save := failEveryDependency(t, f, e.id.TenantID, func(attempt int) error {
		e.cache.m = map[string][]byte{}
		_, err := svc.SaveDraft(e.ctx, e.preparator, e.tender, scope, "First thoughts.", 0)
		return err
	})
	assert.Contains(t, save, "Crypto.Encrypt")
	assert.Contains(t, save, "Store.InsertDraft")
	got, err := e.svc.Draft(e.ctx, e.id, e.tender, scope)
	require.NoError(t, err)
	assert.Equal(t, "First thoughts.", got.Text, "the run no failure reached saved the draft")

	update := failEveryDependency(t, f, e.id.TenantID, func(attempt int) error {
		e.cache.m = map[string][]byte{}
		_, err := svc.SaveDraft(e.ctx, e.preparator, e.tender, scope, "Second thoughts.", 1)
		return err
	})
	assert.Contains(t, update, "Store.UpdateDraft")

	read := failEveryDependency(t, f, e.id.TenantID, func(attempt int) error {
		_, err := svc.Draft(e.ctx, e.id, e.tender, scope)
		return err
	})
	assert.Contains(t, read, "Crypto.Decrypt")

	discard := failEveryDependency(t, f, e.id.TenantID, func(attempt int) error {
		return svc.DiscardDraft(e.ctx, e.preparator, e.tender, scope, 2)
	})
	assert.Contains(t, discard, "Store.DeleteDraft")
	_, err = e.svc.Draft(e.ctx, e.id, e.tender, scope)
	assert.Equal(t, "DRAFT_NOT_FOUND", codeName(t, err), "the run no failure reached discarded the draft")
}
