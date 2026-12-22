//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	lifecyclehttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/encryption"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/valkey"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// fakeACL keeps one Tender's grants in memory and answers as the Tender ACL Service does. It records who read the
// grant list: the person of each person list, and a count of the system lists.
type fakeACL struct {
	grants map[uuid.UUID]lifecycle.AccessGrant
	calls  int

	// listErr fails every list.
	listErr error

	mu          sync.Mutex
	listedBy    []uuid.UUID
	systemLists int
}

func (a *fakeACL) Grants(_ context.Context, caller identity.Identity, _ uuid.UUID, _, _ int) ([]lifecycle.AccessGrant, bool, error) {
	a.mu.Lock()
	a.listedBy = append(a.listedBy, caller.UserID)
	a.mu.Unlock()
	return a.list()
}

func (a *fakeACL) SystemGrants(context.Context, uuid.UUID, uuid.UUID, int, int) ([]lifecycle.AccessGrant, bool, error) {
	a.mu.Lock()
	a.systemLists++
	a.mu.Unlock()
	if a.listErr != nil {
		return nil, false, a.listErr
	}
	return a.list()
}

// personListers answers the people who read the grant list, and the number of system lists.
func (a *fakeACL) personListers() ([]uuid.UUID, int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.listedBy), a.systemLists
}

func (a *fakeACL) list() ([]lifecycle.AccessGrant, bool, error) {
	var out []lifecycle.AccessGrant
	for _, g := range a.grants {
		out = append(out, g)
	}
	slices.SortFunc(out, func(x, y lifecycle.AccessGrant) int { return strings.Compare(x.UserID.String(), y.UserID.String()) })
	return out, false, nil
}

func (a *fakeACL) Grant(_ context.Context, caller identity.Identity, _ uuid.UUID, g lifecycle.AccessGrant) (lifecycle.AccessGrant, error) {
	a.calls++
	if _, ok := a.grants[g.UserID]; ok {
		return lifecycle.AccessGrant{}, lifecycle.ErrGrantExists
	}
	g.GrantedBy, g.RecordVersion = caller.UserID, 1
	a.grants[g.UserID] = g
	return g, nil
}

func (a *fakeACL) Revoke(_ context.Context, _ identity.Identity, _, userID uuid.UUID, version int64) error {
	a.calls++
	if a.grants[userID].RecordVersion != version {
		return lifecycle.ErrGrantChanged
	}
	delete(a.grants, userID)
	return nil
}

// goneGrantsACL answers a grant request with a duplicate and then lists no grant, as when the grant was revoked between the
// two calls.
type goneGrantsACL struct{ *fakeACL }

func (goneGrantsACL) Grant(context.Context, identity.Identity, uuid.UUID, lifecycle.AccessGrant) (lifecycle.AccessGrant, error) {
	return lifecycle.AccessGrant{}, lifecycle.ErrGrantExists
}

func (goneGrantsACL) Grants(context.Context, identity.Identity, uuid.UUID, int, int) ([]lifecycle.AccessGrant, bool, error) {
	return nil, false, nil
}

func TestAccessGrantDuplicateWhoseGrantIsGoneFromTheList_AnswersGrantNotFound(t *testing.T) {
	tenant, tender := acceptedTender(t)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, tender)
	require.NoError(t, err)
	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	ctrl := gomock.NewController(t)
	cache := mocks.NewMockCache(ctrl)
	cache.EXPECT().Delete(gomock.Any(), gomock.Any()).AnyTimes()
	crypto := mocks.NewMockEncrypter(ctrl)
	crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("vault:v1:reason", nil).AnyTimes()
	svc := svclc.NewGrants(svclc.GrantDeps{
		Store: pglc.NewStore(pool), ACL: goneGrantsACL{&fakeACL{grants: map[uuid.UUID]lifecycle.AccessGrant{}}}, Engine: &fakeEngine{},
		Writes: write.NewRunner(tx, pgidem.NewStore()), Tx: tx, Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(), Cache: cache,
		Crypto: crypto, Log: mocks.NewMockLogger(ctrl), Lease: 30 * time.Second,
	})
	id := identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}

	_, _, err = svc.Grant(asTenant(tenant), id, &write.Key{Value: "g1", Fingerprint: "g1"}, tender,
		lifecycle.AccessGrant{UserID: uuid.New(), Level: access.LevelView})

	assert.Equal(t, "GRANT_NOT_FOUND", codeName(t, err))
}

func TestAccessGrantAndRevoke(t *testing.T) {
	tenant, tender := acceptedTender(t)
	stage := insertStage(t, tenant, tender, "bid_preparation", true)
	var instance uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT workflow_instance_id FROM stage WHERE id = $1`, stage).Scan(&instance))
	user, other := uuid.New(), uuid.New()
	acl := &fakeACL{grants: map[uuid.UUID]lifecycle.AccessGrant{}}
	engine := &fakeEngine{steps: []portlc.Step{{ID: uuid.New(), InstanceID: instance, NodeKey: "prep", Holders: []uuid.UUID{user}}}}

	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	ctrl := gomock.NewController(t)
	cache := mocks.NewMockCache(ctrl)
	cache.EXPECT().Delete(gomock.Any(), gomock.Any()).AnyTimes()
	cache.EXPECT().Set(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	crypto := mocks.NewMockEncrypter(ctrl)
	crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("vault:v1:reason", nil).AnyTimes()
	svc := svclc.NewGrants(svclc.GrantDeps{
		Store: pglc.NewStore(pool), ACL: acl, Engine: engine, Writes: write.NewRunner(tx, pgidem.NewStore()), Tx: tx,
		Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(), Cache: cache, Crypto: crypto, Log: mocks.NewMockLogger(ctrl), Lease: 30 * time.Second,
	})
	id := identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(tenant)
	reason := "needs to price the works"
	expires := time.Now().Add(30 * 24 * time.Hour)
	grant := lifecycle.AccessGrant{UserID: user, Level: access.LevelEdit, Reason: &reason, ExpiresAt: &expires}

	_, _, err := svc.Grant(ctx, id, &write.Key{Value: "g0", Fingerprint: "g0"}, tender, grant)
	assert.Equal(t, "TENDER_NOT_RESTRICTED", codeName(t, err))
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, tender)
	require.NoError(t, err)

	g, replayed, err := svc.Grant(ctx, id, &write.Key{Value: "g1", Fingerprint: "g1"}, tender, grant)
	require.NoError(t, err)
	assert.False(t, replayed)
	assert.Equal(t, access.LevelEdit, g.Level)
	_, replayed, err = svc.Grant(ctx, id, &write.Key{Value: "g1", Fingerprint: "g1"}, tender, grant)
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, 1, acl.calls, "a replay makes no peer call")

	other2 := "another reason"
	held, _, err := svc.Grant(ctx, id, &write.Key{Value: "g2", Fingerprint: "g2"}, tender,
		lifecycle.AccessGrant{UserID: user, Level: access.LevelEdit, Reason: &other2})
	require.NoError(t, err, "a duplicate of the same level is success")
	assert.Equal(t, &reason, held.Reason, "the answer is the grant that is held, not the request")
	require.NotNil(t, held.ExpiresAt)
	assert.True(t, expires.Equal(*held.ExpiresAt))
	_, _, err = svc.Grant(ctx, id, &write.Key{Value: "g3", Fingerprint: "g3"}, tender,
		lifecycle.AccessGrant{UserID: user, Level: access.LevelApprove})
	assert.Equal(t, "GRANT_DUPLICATE", codeName(t, err))

	page, err := svc.List(ctx, id, tender, 50, 0)
	require.NoError(t, err)
	assert.Len(t, page.Items, 1)

	_, err = svc.Revoke(ctx, id, &write.Key{Value: "r0", Fingerprint: "r0"}, tender, other)
	assert.Equal(t, "GRANT_NOT_FOUND", codeName(t, err))
	_, err = svc.Revoke(ctx, id, &write.Key{Value: "r1", Fingerprint: "r1"}, tender, user)
	require.NoError(t, err)
	assert.Empty(t, acl.grants)
	listers, systemLists := acl.personListers()
	require.NotEmpty(t, listers, "the list, the duplicate check and the revoke lookup read the grant list")
	for _, u := range listers {
		assert.Equal(t, id.UserID, u, "the grant list is read as the acting person, whom the Tender ACL Service admits by role (§16.3)")
	}
	assert.Zero(t, systemLists, "a person's request never reads the grant list as the system caller")

	types := map[string]int{}
	rows, err := admin(t).Query(context.Background(), `SELECT event_type FROM outbox_events WHERE ordering_key = $1`, tender.String())
	require.NoError(t, err)
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		types[s]++
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, 2, types["TenderAccessGranted"], "the first grant and the same-level duplicate")
	assert.Equal(t, 1, types["TenderAccessRevoked"])
	assert.Equal(t, 1, types["TenderGrantRequired"], "the revoked user holds an open step")

	var requested, revoked int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT
		count(*) FILTER (WHERE entry_type = 'GrantRequested'), count(*) FILTER (WHERE entry_type = 'GrantRevoked')
		FROM evidence_log WHERE chain_key = $1`, tender).Scan(&requested, &revoked))
	assert.Equal(t, 3, requested, "one per key that reached the claim: g1, g2 and g3")
	assert.Equal(t, 1, revoked)
}

func TestRevokeReadsTheGrantListAgainAfterAVersionConflict(t *testing.T) {
	cases := []struct {
		name string
		// before is what a second writer does to the grant just before the first revoke reaches the peer.
		before func(a *fakeACL, user uuid.UUID)
		every  bool
		// code is the error the revoke answers, none when it succeeds; peerCalls is how many revokes reached the peer.
		code      string
		peerCalls int
	}{
		{"the grant was revoked meanwhile, so it is gone on the second read", func(a *fakeACL, user uuid.UUID) {
			delete(a.grants, user)
		}, false, "", 1},
		{"the grant changed version meanwhile, so the second attempt names the new version", func(a *fakeACL, user uuid.UUID) {
			g := a.grants[user]
			g.RecordVersion++
			a.grants[user] = g
		}, false, "", 2},
		{"a grant that keeps changing is given up after the second attempt", func(a *fakeACL, user uuid.UUID) {
			g := a.grants[user]
			g.RecordVersion++
			a.grants[user] = g
		}, true, "TENDER_ACL_UNAVAILABLE", 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newGrantRepairEnv(t, true)
			e.acl.revokeErr = nil
			e.held(access.LevelEdit)
			e.acl.beforeRevoke = func(a *fakeACL) { tc.before(a, e.user) }
			e.acl.everyRevoke = tc.every
			key := &write.Key{Value: "conflict", Fingerprint: "c"}

			replayed, err := e.request.Revoke(e.ctx, e.id, key, e.tender, e.user)
			assert.False(t, replayed)
			assert.Equal(t, tc.peerCalls, e.acl.calls, "a conflict is answered by one read of the list and at most one more attempt")
			var entries int
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'GrantRevoked'`,
				e.tender).Scan(&entries))
			if tc.code != "" {
				assert.Equal(t, tc.code, codeName(t, err))
				assert.Zero(t, entries)
				assert.Zero(t, e.outbox(t, "TenderAccessRevoked"))
				return
			}
			require.NoError(t, err, "a grant gone after the conflict was revoked by the other writer, which is success")
			assert.Empty(t, e.acl.grants)
			assert.Equal(t, 1, entries, "the revoke records its entry and event")
			assert.Equal(t, 1, e.outbox(t, "TenderAccessRevoked"))
			assert.Equal(t, 1, e.outbox(t, "TenderGrantRequired"), "the revoked user holds an open step")
		})
	}
}

func TestRevokeOfAnAbsentGrantIsSuccessOnlyOnARepeatAfterATakeover(t *testing.T) {
	t.Run("a first attempt names the missing grant", func(t *testing.T) {
		e := newGrantRepairEnv(t, true)
		_, err := e.request.Revoke(e.ctx, e.id, &write.Key{Value: "first", Fingerprint: "f"}, e.tender, e.user)
		assert.Equal(t, "GRANT_NOT_FOUND", codeName(t, err))
		assert.Zero(t, e.outbox(t, "TenderAccessRevoked"))
		_, held := keyRow(t, e.tenant, "first")
		assert.False(t, held, "a refused revoke leaves no key for the sweep to read as a revoke that took effect (§8.6)")
	})
	t.Run("a refused grant leaves no key", func(t *testing.T) {
		e := newGrantRepairEnv(t, true)
		e.held(access.LevelEdit)
		e.acl.beforeErr = errcode.New(errcode.GrantInvalid, "")

		_, _, err := e.request.Grant(e.ctx, e.id, &write.Key{Value: "refused", Fingerprint: "g"}, e.tender,
			lifecycle.AccessGrant{UserID: e.user, Level: access.LevelEdit})

		assert.Equal(t, "GRANT_INVALID", codeName(t, err))
		_, held := keyRow(t, e.tenant, "refused")
		assert.False(t, held, "the sweep would announce the grant held before as the one this request asked for")
	})
	t.Run("a repeat after a takeover finds the grant gone, as the earlier attempt left it", func(t *testing.T) {
		e := newGrantRepairEnv(t, true)
		e.held(access.LevelEdit)
		key := &write.Key{Value: "takeover", Fingerprint: "t"}
		_, err := e.request.Revoke(e.ctx, e.id, key, e.tender, e.user)
		require.Equal(t, "TENDER_ACL_UNAVAILABLE", codeName(t, err), "the peer took the revoke and its answer was lost")
		require.Empty(t, e.acl.grants)
		makeStale(t, e.tenant, key.Value)

		e.acl.revokeErr = nil
		replayed, err := e.request.Revoke(e.ctx, e.id, key, e.tender, e.user)
		require.NoError(t, err, "the repeat finds no grant and goes on to its second transaction")
		assert.False(t, replayed)
		assert.Equal(t, 1, e.acl.calls, "the repeat makes no second peer call")
		assert.Equal(t, 1, e.outbox(t, "TenderAccessRevoked"))
		status, _ := keyRow(t, e.tenant, key.Value)
		require.NotNil(t, status)
		assert.Equal(t, 204, *status)
	})
}

// lifecycleRevokeACL is the Tender ACL fake with a count of the revokes that reached it.
type lifecycleRevokeACL struct {
	mu    sync.Mutex
	inner *fakeACL
	// lostAnswer is returned after the peer took the revoke, as an answer that never reached the service.
	lostAnswer error
	revokes    int
}

func (a *lifecycleRevokeACL) Grants(ctx context.Context, caller identity.Identity, tender uuid.UUID, limit, offset int) ([]lifecycle.AccessGrant, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.inner.Grants(ctx, caller, tender, limit, offset)
}

func (a *lifecycleRevokeACL) Grant(ctx context.Context, caller identity.Identity, tender uuid.UUID, g lifecycle.AccessGrant) (lifecycle.AccessGrant, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.inner.Grant(ctx, caller, tender, g)
}

func (a *lifecycleRevokeACL) Revoke(ctx context.Context, caller identity.Identity, tender, user uuid.UUID, version int64) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.revokes++
	err := a.inner.Revoke(ctx, caller, tender, user, version)
	if err == nil && a.lostAnswer != nil {
		return a.lostAnswer
	}
	return err
}

func (a *lifecycleRevokeACL) held() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.inner.grants)
}

func (a *lifecycleRevokeACL) revokeCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.revokes
}

// lifecycleRevokeFailingStore fails the read of a Tender.
type lifecycleRevokeFailingStore struct {
	portlc.Store
	err error
}

func (s lifecycleRevokeFailingStore) Get(context.Context, uuid.UUID, uuid.UUID) (lifecycle.Tender, error) {
	return lifecycle.Tender{}, s.err
}

// lifecycleRevokeSetup replaces the parts of the revoke route's wiring a test needs to change. A nil field keeps the default.
type lifecycleRevokeSetup struct {
	crypto port.Encrypter
	cache  port.Cache
	store  func(portlc.Store) portlc.Store
	// unrestricted leaves the Tender open to every grant holder, as a Tender that was never restricted.
	unrestricted bool
}

// lifecycleRevokeEnv is the revoke route over the real stores and the real router, with a restricted Tender whose
// grantee holds an edit grant at the ACL fake and an open step.
type lifecycleRevokeEnv struct {
	api                  *httpAPI
	tenant, tender, user uuid.UUID
	instance             uuid.UUID
	admin                identity.Identity
	acl                  *lifecycleRevokeACL
	engine               *fakeEngine
	cache                *memCache
}

func newLifecycleRevokeEnv(t *testing.T, setup lifecycleRevokeSetup) *lifecycleRevokeEnv {
	t.Helper()
	tenant, tender := acceptedTender(t)
	stage := insertStage(t, tenant, tender, "bid_preparation", true)
	var instance uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT workflow_instance_id FROM stage WHERE id = $1`, stage).Scan(&instance))
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = $2 WHERE id = $1`, tender, !setup.unrestricted)
	require.NoError(t, err)
	user := uuid.New()
	e := &lifecycleRevokeEnv{
		tenant: tenant, tender: tender, user: user, instance: instance, cache: &memCache{m: map[string][]byte{}},
		admin: identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}},
		acl: &lifecycleRevokeACL{inner: &fakeACL{grants: map[uuid.UUID]lifecycle.AccessGrant{
			user: {UserID: user, Level: access.LevelEdit, RecordVersion: 1},
		}}},
		engine: &fakeEngine{steps: []portlc.Step{{ID: uuid.New(), InstanceID: instance, NodeKey: "prep", Holders: []uuid.UUID{user}}}},
	}
	var crypto port.Encrypter = openCrypto{}
	if setup.crypto != nil {
		crypto = setup.crypto
	}
	var cache port.Cache = e.cache
	if setup.cache != nil {
		cache = setup.cache
	}
	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	var store portlc.Store = pglc.NewStore(pool)
	if setup.store != nil {
		store = setup.store(store)
	}
	ctrl := gomock.NewController(t)
	logger := mocks.NewMockLogger(ctrl)
	logger.EXPECT().Warn(gomock.Any(), gomock.Any()).AnyTimes()
	logger.EXPECT().Error(gomock.Any(), gomock.Any()).AnyTimes()
	grants := svclc.NewGrants(svclc.GrantDeps{
		Store: store, ACL: e.acl, Engine: e.engine, Writes: write.NewRunner(tx, pgidem.NewStore()), Tx: tx,
		Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(), Cache: cache, Crypto: crypto, Log: logger, Lease: 30 * time.Second,
	})
	e.api = newHTTPAPI(t, lifecyclehttp.Routes(lifecyclehttp.Services{Grants: grants}))
	return e
}

func lifecycleRevokePath(tender, user uuid.UUID) string {
	return "/api/v1/tenders/" + tender.String() + "/access-grants/" + user.String()
}

// revoke sends the DELETE as the person with the Idempotency-Key.
func (e *lifecycleRevokeEnv) revoke(id identity.Identity, tender, user uuid.UUID, key string) *apiResponse {
	return e.api.do(id, http.MethodDelete, lifecycleRevokePath(tender, user), nil, "Idempotency-Key", key)
}

// addTender adds a second restricted Tender with a started Stage to the tenant and answers its id and its Stage's workflow instance.
func (e *lifecycleRevokeEnv) addTender(t *testing.T) (tender, instance uuid.UUID) {
	t.Helper()
	tender = uuid.New()
	require.NoError(t, insertTender(asTenant(e.tenant), tenantPool(t, postgres.RoleApp), tender, e.tenant))
	stage := insertStage(t, e.tenant, tender, "bid_preparation", true)
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT workflow_instance_id FROM stage WHERE id = $1`, stage).Scan(&instance))
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, tender)
	require.NoError(t, err)
	return tender, instance
}

func lifecycleRevokeOutboxCount(t *testing.T, tender uuid.UUID, eventType string) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM outbox_events WHERE ordering_key = $1 AND event_type = $2`,
		tender.String(), eventType).Scan(&n))
	return n
}

// lifecycleRevokeUntouched checks that a refused revoke left the grant, the outbox, the evidence chain and the ACL alone.
func lifecycleRevokeUntouched(t *testing.T, e *lifecycleRevokeEnv, tender uuid.UUID) {
	t.Helper()
	assert.Equal(t, 1, e.acl.held(), "the grant is still held")
	assert.Zero(t, e.acl.revokeCount())
	assert.Zero(t, lifecycleRevokeOutboxCount(t, tender, "TenderAccessRevoked"))
	var entries int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'GrantRevoked'`,
		tender).Scan(&entries))
	assert.Zero(t, entries)
}

func TestRevokeRoute_TenantAdminWithoutTenderAdminRoleOrGrant_Returns204(t *testing.T) {
	e := newLifecycleRevokeEnv(t, lifecycleRevokeSetup{})
	caller := identity.Identity{TenantID: e.tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenantAdmin}}

	e.revoke(caller, e.tender, e.user, uuid.NewString()).ok(t, http.StatusNoContent)

	assert.Zero(t, e.acl.held())
	assert.Equal(t, 1, lifecycleRevokeOutboxCount(t, e.tender, "TenderAccessRevoked"))
}

func TestRevokeRoute_CallerIsNeitherTenderAdminNorTenantAdmin_Returns403(t *testing.T) {
	cases := []struct {
		name  string
		roles []string
	}{
		{"a caller with no role", nil},
		{"a caller with another role", []string{"tender_member"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLifecycleRevokeEnv(t, lifecycleRevokeSetup{})
			caller := identity.Identity{TenantID: e.tenant, UserID: uuid.New(), Roles: tc.roles}

			e.revoke(caller, e.tender, e.user, uuid.NewString()).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")

			lifecycleRevokeUntouched(t, e, e.tender)
		})
	}
}

func TestRevokeRoute_TenderIsNotVisibleToTheAdmin_Returns404(t *testing.T) {
	cases := []struct {
		name string
		// target answers the Tender the request names and the person who sends it.
		target func(e *lifecycleRevokeEnv) (uuid.UUID, identity.Identity)
	}{
		{"a Tender that does not exist", func(e *lifecycleRevokeEnv) (uuid.UUID, identity.Identity) { return uuid.New(), e.admin }},
		{"a restricted Tender of another tenant", func(e *lifecycleRevokeEnv) (uuid.UUID, identity.Identity) {
			return e.tender, identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLifecycleRevokeEnv(t, lifecycleRevokeSetup{})
			tender, caller := tc.target(e)

			e.revoke(caller, tender, e.user, uuid.NewString()).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

			lifecycleRevokeUntouched(t, e, e.tender)
		})
	}
}

func TestRevokeRoute_TenderIsNotRestricted_Returns409(t *testing.T) {
	e := newLifecycleRevokeEnv(t, lifecycleRevokeSetup{unrestricted: true})

	e.revoke(e.admin, e.tender, e.user, uuid.NewString()).refused(t, http.StatusConflict, "TENDER_NOT_RESTRICTED")

	lifecycleRevokeUntouched(t, e, e.tender)
}

func TestRevokeRoute_ReadOfTheTenderFails_Returns500WithoutDetail(t *testing.T) {
	failure := errors.New("connection reset by the database")
	e := newLifecycleRevokeEnv(t, lifecycleRevokeSetup{store: func(s portlc.Store) portlc.Store {
		return lifecycleRevokeFailingStore{Store: s, err: failure}
	}})

	r := e.revoke(e.admin, e.tender, e.user, uuid.NewString())

	r.refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
	assert.NotContains(t, string(r.Body), failure.Error())
	lifecycleRevokeUntouched(t, e, e.tender)
}

func TestRevokeRoute_KeyUsedEarlierForAnotherUserOrTender_Returns422(t *testing.T) {
	cases := []struct {
		name string
		// again answers the Tender and the user of the second request.
		again func(t *testing.T, e *lifecycleRevokeEnv) (tender, user uuid.UUID)
	}{
		{"another user", func(*testing.T, *lifecycleRevokeEnv) (uuid.UUID, uuid.UUID) { return uuid.Nil, uuid.New() }},
		{"another Tender", func(t *testing.T, e *lifecycleRevokeEnv) (uuid.UUID, uuid.UUID) {
			tender, _ := e.addTender(t)
			return tender, uuid.Nil
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLifecycleRevokeEnv(t, lifecycleRevokeSetup{})
			key := uuid.NewString()
			e.revoke(e.admin, e.tender, e.user, key).ok(t, http.StatusNoContent)
			tender, user := tc.again(t, e)
			if tender == uuid.Nil {
				tender = e.tender
			}
			if user == uuid.Nil {
				user = e.user
			}

			e.revoke(e.admin, tender, user, key).refused(t, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED")

			assert.Equal(t, 1, e.acl.revokeCount(), "the reused key makes no peer call")
			assert.Equal(t, 1, lifecycleRevokeOutboxCount(t, e.tender, "TenderAccessRevoked"))
		})
	}
}

func TestRevokeRoute_RetryAfterTheAnswerWasLostAndTheLeaseLapsed_Returns204(t *testing.T) {
	e := newLifecycleRevokeEnv(t, lifecycleRevokeSetup{})
	key := uuid.NewString()
	e.acl.lostAnswer = errcode.New(errcode.TenderACLUnavailable, "")
	e.revoke(e.admin, e.tender, e.user, key).refused(t, http.StatusServiceUnavailable, "TENDER_ACL_UNAVAILABLE")
	require.Zero(t, e.acl.held(), "the peer took the revoke before its answer was lost")
	makeStale(t, e.tenant, key)
	e.acl.lostAnswer = nil

	e.revoke(e.admin, e.tender, e.user, key).ok(t, http.StatusNoContent)

	assert.Equal(t, 1, e.acl.revokeCount(), "the retry finds the grant gone and makes no second peer call")
	assert.Equal(t, 1, lifecycleRevokeOutboxCount(t, e.tender, "TenderAccessRevoked"))
	status, found := keyRow(t, e.tenant, key)
	require.True(t, found)
	require.NotNil(t, status)
	assert.Equal(t, http.StatusNoContent, *status)
}

// lifecycleGrantSwitchCrypto seals as the open test crypto does until down is set, then fails as an unreachable key service.
type lifecycleGrantSwitchCrypto struct {
	openCrypto
	down atomic.Bool
}

func (c *lifecycleGrantSwitchCrypto) Encrypt(ctx context.Context, tenant uuid.UUID, table string, id uuid.UUID, plain []byte) (string, error) {
	if c.down.Load() {
		return "", errcode.New(errcode.EncryptionUnavailable, "")
	}
	return c.openCrypto.Encrypt(ctx, tenant, table, id, plain)
}

func TestRevokeRoute_RepeatOfACompletedKeyWhileTheEngineAndEncryptionAreDown_Returns204WithoutAnyPeerCall(t *testing.T) {
	crypto := &lifecycleGrantSwitchCrypto{}
	e := newLifecycleRevokeEnv(t, lifecycleRevokeSetup{crypto: crypto})
	key := uuid.NewString()
	e.revoke(e.admin, e.tender, e.user, key).ok(t, http.StatusNoContent)
	require.Equal(t, 1, e.acl.revokeCount())
	crypto.down.Store(true)
	e.engine.mu.Lock()
	e.engine.down = true
	e.engine.mu.Unlock()

	e.revoke(e.admin, e.tender, e.user, key).ok(t, http.StatusNoContent)

	assert.Equal(t, 1, e.acl.revokeCount(), "the repeat makes no second revoke call")
	assert.Equal(t, 1, lifecycleRevokeOutboxCount(t, e.tender, "TenderAccessRevoked"), "the event is published once")
}

func TestGrantRoute_RepeatOfACompletedKeyWhileEncryptionIsDown_Returns201WithTheMintedGrant(t *testing.T) {
	crypto := &lifecycleGrantSwitchCrypto{}
	e := newLifecycleGrantEnv(t, lifecycleGrantSetup{crypto: crypto})
	key, user := uuid.NewString(), uuid.New()
	body := lifecycleGrantBody(user, "view", nil)
	e.grant(e.admin, e.tender, body, key).ok(t, http.StatusCreated)
	crypto.down.Store(true)

	got := e.grant(e.admin, e.tender, body, key).ok(t, http.StatusCreated).JSON(t)

	assert.Equal(t, user.String(), got["user_id"])
	assert.Equal(t, 1, lifecycleGrantCount(t, `SELECT count(*) FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderAccessGranted'`, e.tender.String()),
		"the event is published once")
}

func TestRevokeRoute_EncryptionServiceUnavailable_Returns503AndRecordsNothing(t *testing.T) {
	cases := []struct {
		name   string
		crypto func(t *testing.T) port.Encrypter
	}{
		{"the service token cannot be read", func(t *testing.T) port.Encrypter {
			return lifecycleGrantDownKeys(t, filepath.Join(t.TempDir(), "absent"))
		}},
		{"the key service refuses connections", func(t *testing.T) port.Encrypter {
			token := filepath.Join(t.TempDir(), "token")
			require.NoError(t, os.WriteFile(token, []byte("static"), 0o600))
			return lifecycleGrantDownKeys(t, token)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLifecycleRevokeEnv(t, lifecycleRevokeSetup{crypto: tc.crypto(t)})
			key := uuid.NewString()

			e.revoke(e.admin, e.tender, e.user, key).refused(t, http.StatusServiceUnavailable, "ENCRYPTION_UNAVAILABLE")

			lifecycleRevokeUntouched(t, e, e.tender)
			_, found := keyRow(t, e.tenant, key)
			assert.False(t, found, "the request is sealed before the claim, so no key row is made")
		})
	}
}

func TestRevokeRoute_Success_EnqueuesAccessRevokedWithTenderUserAndRevoker(t *testing.T) {
	e := newLifecycleRevokeEnv(t, lifecycleRevokeSetup{})

	e.revoke(e.admin, e.tender, e.user, uuid.NewString()).ok(t, http.StatusNoContent)

	var tender, user, revokedBy string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload::jsonb -> 'data' ->> 'tender_id', payload::jsonb -> 'data' ->> 'user_id',
		payload::jsonb -> 'data' ->> 'revoked_by' FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderAccessRevoked'`,
		e.tender.String()).Scan(&tender, &user, &revokedBy))
	assert.Equal(t, e.tender.String(), tender)
	assert.Equal(t, e.user.String(), user)
	assert.Equal(t, e.admin.UserID.String(), revokedBy)
}

func TestRevokeRoute_GranteeHoldsOpenStepsOfTheTender_EnqueuesOneGrantRequiredPerStep(t *testing.T) {
	other := uuid.New()
	var held, shared, elsewhere portlc.Step
	e := newLifecycleRevokeEnv(t, lifecycleRevokeSetup{})
	_, otherInstance := e.addTender(t)
	held = portlc.Step{ID: uuid.New(), InstanceID: e.instance, NodeKey: "prep", Holders: []uuid.UUID{e.user}}
	shared = portlc.Step{ID: uuid.New(), InstanceID: e.instance, NodeKey: "review", Holders: []uuid.UUID{other, e.user}}
	notHeld := portlc.Step{ID: uuid.New(), InstanceID: e.instance, NodeKey: "approve", Holders: []uuid.UUID{other}}
	elsewhere = portlc.Step{ID: uuid.New(), InstanceID: otherInstance, NodeKey: "prep", Holders: []uuid.UUID{e.user}}
	e.engine.steps = []portlc.Step{held, shared, notHeld, elsewhere}

	e.revoke(e.admin, e.tender, e.user, uuid.NewString()).ok(t, http.StatusNoContent)

	rows, err := admin(t).Query(context.Background(), `SELECT payload::jsonb -> 'data' ->> 'step_id', payload::jsonb -> 'data' ->> 'user_id',
		payload::jsonb -> 'data' ->> 'reason', payload::jsonb -> 'data' ->> 'tender_id' FROM outbox_events
		WHERE ordering_key = $1 AND event_type = 'TenderGrantRequired'`, e.tender.String())
	require.NoError(t, err)
	defer rows.Close()
	var steps []string
	for rows.Next() {
		var step, user, reason, tender string
		require.NoError(t, rows.Scan(&step, &user, &reason, &tender))
		assert.Equal(t, e.user.String(), user)
		assert.Equal(t, "grant_revoked", reason)
		assert.Equal(t, e.tender.String(), tender)
		steps = append(steps, step)
	}
	require.NoError(t, rows.Err())
	assert.ElementsMatch(t, []string{held.ID.String(), shared.ID.String()}, steps,
		"a step the grantee does not hold, and a step of another Tender, raise nothing")
}

func TestRevokeRoute_Success_AppendsGrantRevokedEntryToTheTenderChain(t *testing.T) {
	e := newLifecycleRevokeEnv(t, lifecycleRevokeSetup{})

	e.revoke(e.admin, e.tender, e.user, uuid.NewString()).ok(t, http.StatusNoContent)

	var actor uuid.UUID
	var tender, user string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT actor_subject_id, payload ->> 'tender_id', payload ->> 'user_id'
		FROM evidence_log WHERE chain_key = $1 AND entry_type = 'GrantRevoked'`, e.tender).Scan(&actor, &tender, &user))
	assert.Equal(t, e.admin.UserID, actor)
	assert.Equal(t, e.tender.String(), tender)
	assert.Equal(t, e.user.String(), user)
	assert.Equal(t, 1, lifecycleRevokeOutboxCount(t, e.tender, "TenderAccessRevoked"), "the entry and the event commit together")
}

type lifecycleListRead struct {
	caller        uuid.UUID
	limit, offset int
}

// lifecycleListACL answers the grant list with a fixed page and records each read that reached it.
type lifecycleListACL struct {
	mu     sync.Mutex
	grants []lifecycle.AccessGrant
	more   bool
	reads  []lifecycleListRead
}

func (a *lifecycleListACL) Grants(_ context.Context, caller identity.Identity, _ uuid.UUID, limit, offset int) ([]lifecycle.AccessGrant, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reads = append(a.reads, lifecycleListRead{caller: caller.UserID, limit: limit, offset: offset})
	return a.grants, a.more, nil
}

func (a *lifecycleListACL) Grant(context.Context, identity.Identity, uuid.UUID, lifecycle.AccessGrant) (lifecycle.AccessGrant, error) {
	return lifecycle.AccessGrant{}, errors.New("a grant list mints nothing")
}

func (a *lifecycleListACL) Revoke(context.Context, identity.Identity, uuid.UUID, uuid.UUID, int64) error {
	return errors.New("a grant list revokes nothing")
}

func (a *lifecycleListACL) seen() []lifecycleListRead {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.reads)
}

// lifecycleListFailingStore fails the read of a Tender.
type lifecycleListFailingStore struct {
	portlc.Store
	err error
}

func (s lifecycleListFailingStore) Get(context.Context, uuid.UUID, uuid.UUID) (lifecycle.Tender, error) {
	return lifecycle.Tender{}, s.err
}

// lifecycleListEnv is the grant list route over the real Tender store and the real router, with a Tender whose ACL
// holds two grants.
type lifecycleListEnv struct {
	api            *httpAPI
	tenant, tender uuid.UUID
	admin          identity.Identity
	acl            *lifecycleListACL
}

func newLifecycleListEnv(t *testing.T, restricted bool, wrap func(portlc.Store) portlc.Store) *lifecycleListEnv {
	t.Helper()
	tenant, tender := acceptedTender(t)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = $2 WHERE id = $1`, tender, restricted)
	require.NoError(t, err)
	e := &lifecycleListEnv{
		tenant: tenant, tender: tender,
		admin: identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}},
		acl: &lifecycleListACL{grants: []lifecycle.AccessGrant{
			{UserID: uuid.New(), Level: access.LevelEdit, GrantedBy: uuid.New(), RecordVersion: 1},
			{UserID: uuid.New(), Level: access.LevelView, GrantedBy: uuid.New(), RecordVersion: 1},
		}},
	}
	pool := tenantPool(t, postgres.RoleApp)
	var store portlc.Store = pglc.NewStore(pool)
	if wrap != nil {
		store = wrap(store)
	}
	grants := svclc.NewGrants(svclc.GrantDeps{Store: store, ACL: e.acl, Lease: 30 * time.Second})
	e.api = newHTTPAPI(t, lifecyclehttp.Routes(lifecyclehttp.Services{Grants: grants}))
	return e
}

func (e *lifecycleListEnv) list(id identity.Identity, tender uuid.UUID, query string) *apiResponse {
	e.api.t.Helper()
	return e.api.do(id, http.MethodGet, "/api/v1/tenders/"+tender.String()+"/access-grants"+query, nil)
}

func TestListGrantsRoute_TenantAdminWithoutTenderAdminRoleOrGrant_Returns200WithTheGrants(t *testing.T) {
	e := newLifecycleListEnv(t, true, nil)
	caller := identity.Identity{TenantID: e.tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenantAdmin}}

	items := e.list(caller, e.tender, "").ok(t, http.StatusOK).Items(t)

	require.Len(t, items, 2)
	assert.Equal(t, e.acl.grants[0].UserID.String(), items[0]["user_id"])
	assert.Equal(t, "edit", items[0]["access_level"])
	assert.Equal(t, e.acl.grants[1].UserID.String(), items[1]["user_id"])
	assert.Equal(t, "view", items[1]["access_level"])
	assert.Equal(t, []lifecycleListRead{{caller: caller.UserID, limit: 50}}, e.acl.seen())
}

func TestListGrantsRoute_CallerIsNeitherTenderAdminNorTenantAdmin_Returns403(t *testing.T) {
	cases := []struct {
		name   string
		roles  []string
		absent bool
	}{
		{"a caller with no role on a restricted Tender", nil, false},
		{"a caller with another role on a restricted Tender", []string{"tender_member"}, false},
		{"a caller with no role on a Tender that does not exist", nil, true},
		{"a caller with another role on a Tender that does not exist", []string{"tender_member"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLifecycleListEnv(t, true, nil)
			caller := identity.Identity{TenantID: e.tenant, UserID: uuid.New(), Roles: tc.roles}
			tender := e.tender
			if tc.absent {
				tender = uuid.New()
			}

			e.list(caller, tender, "").refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")

			assert.Empty(t, e.acl.seen())
		})
	}
}

func TestListGrantsRoute_TenderIsNotVisibleToTheAdmin_Returns404(t *testing.T) {
	cases := []struct {
		name string
		// target answers the Tender the request names and the person who sends it.
		target func(e *lifecycleListEnv) (uuid.UUID, identity.Identity)
	}{
		{"a Tender that does not exist", func(e *lifecycleListEnv) (uuid.UUID, identity.Identity) { return uuid.New(), e.admin }},
		{"a restricted Tender of another tenant", func(e *lifecycleListEnv) (uuid.UUID, identity.Identity) {
			return e.tender, identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLifecycleListEnv(t, true, nil)
			tender, caller := tc.target(e)

			e.list(caller, tender, "").refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

			assert.Empty(t, e.acl.seen())
		})
	}
}

func TestListGrantsRoute_TenderIsNotRestricted_Returns200WithNoItemsAndNoACLRead(t *testing.T) {
	e := newLifecycleListEnv(t, false, nil)

	r := e.list(e.admin, e.tender, "").ok(t, http.StatusOK)

	assert.Equal(t, []any{}, r.JSON(t)["items"])
	r.lastPage(t)
	assert.Empty(t, e.acl.seen())
}

func TestListGrantsRoute_LimitAndCursor_ReachTheACLAsGiven(t *testing.T) {
	cases := []struct {
		name  string
		query string
		want  lifecycleListRead
	}{
		{"no limit and no cursor", "", lifecycleListRead{limit: 50, offset: 0}},
		{"the smallest limit", "?limit=1", lifecycleListRead{limit: 1}},
		{"the largest limit", "?limit=100", lifecycleListRead{limit: 100}},
		{"a cursor", "?limit=10&cursor=" + web.EncodeOffset(7), lifecycleListRead{limit: 10, offset: 7}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLifecycleListEnv(t, true, nil)
			tc.want.caller = e.admin.UserID

			e.list(e.admin, e.tender, tc.query).ok(t, http.StatusOK)

			assert.Equal(t, []lifecycleListRead{tc.want}, e.acl.seen())
		})
	}
}

func TestListGrantsRoute_MoreGrantsAtThePeer_NamesTheOffsetAfterThePage(t *testing.T) {
	e := newLifecycleListEnv(t, true, nil)
	e.acl.more = true

	first := e.list(e.admin, e.tender, "?limit=2").ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, web.EncodeOffset(2), first["next_cursor"])
	later := e.list(e.admin, e.tender, "?limit=2&cursor="+web.EncodeOffset(7)).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, web.EncodeOffset(9), later["next_cursor"])

	e.acl.more = false
	assert.Nil(t, e.list(e.admin, e.tender, "?limit=2").ok(t, http.StatusOK).JSON(t)["next_cursor"])
}

func TestListGrantsRoute_InvalidCursorAndInvalidLimit_Returns400InvalidCursor(t *testing.T) {
	e := newLifecycleListEnv(t, true, nil)

	r := e.list(e.admin, e.tender, "?cursor=%21%21&limit=0")

	r.refused(t, http.StatusBadRequest, "INVALID_CURSOR")
	assert.NotContains(t, string(r.Body), "limit")
	assert.Empty(t, e.acl.seen())
}

func TestListGrantsRoute_CursorBeyondTheLastGrant_Returns200WithNoItemsAndNoNextCursor(t *testing.T) {
	e := newLifecycleListEnv(t, true, nil)
	e.acl.grants = nil

	r := e.list(e.admin, e.tender, "?cursor="+web.EncodeOffset(500)).ok(t, http.StatusOK)

	assert.Equal(t, []any{}, r.JSON(t)["items"])
	r.lastPage(t)
	assert.Equal(t, []lifecycleListRead{{caller: e.admin.UserID, limit: 50, offset: 500}}, e.acl.seen())
}

func TestListGrantsRoute_ReadOfTheTenderFails_Returns500WithoutDetail(t *testing.T) {
	failure := errors.New("connection reset by the database")
	e := newLifecycleListEnv(t, true, func(s portlc.Store) portlc.Store { return lifecycleListFailingStore{Store: s, err: failure} })

	r := e.list(e.admin, e.tender, "")

	r.refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
	assert.NotContains(t, string(r.Body), failure.Error())
	assert.Empty(t, e.acl.seen())
}

func TestRevokeRoute_Success_SetsTheSecurityEpochAndClearsTheDashboardKeyEvenWhenTheCacheFails(t *testing.T) {
	t.Run("a reachable cache", func(t *testing.T) {
		e := newLifecycleRevokeEnv(t, lifecycleRevokeSetup{})
		dashboard := svclc.DashboardKey(e.tenant, e.user)
		e.cache.Set(context.Background(), dashboard, []byte("stale"), time.Minute)

		e.revoke(e.admin, e.tender, e.user, uuid.NewString()).ok(t, http.StatusNoContent)

		_, found := e.cache.Get(context.Background(), dashboard)
		assert.False(t, found, "the grantee's dashboard is dropped")
		epoch, found := e.cache.Get(context.Background(), "tnd:dashx:"+e.tenant.String()+":"+e.tender.String())
		require.True(t, found, "the Tender's security epoch is set")
		millis, err := strconv.ParseInt(string(epoch), 10, 64)
		require.NoError(t, err)
		assert.Positive(t, millis)
	})
	t.Run("a cache that cannot be reached", func(t *testing.T) {
		rdb := valkey.Dial("127.0.0.1:1", "")
		t.Cleanup(func() { _ = rdb.Close() })
		e := newLifecycleRevokeEnv(t, lifecycleRevokeSetup{cache: valkey.New(rdb, time.Second)})

		e.revoke(e.admin, e.tender, e.user, uuid.NewString()).ok(t, http.StatusNoContent)

		assert.Zero(t, e.acl.held())
		assert.Equal(t, 1, lifecycleRevokeOutboxCount(t, e.tender, "TenderAccessRevoked"))
	})
}

// lifecycleGrantACL is the Tender ACL fake with a hook that runs when a grant reaches it.
type lifecycleGrantACL struct {
	*fakeACL
	onGrant func()
}

func (a *lifecycleGrantACL) Grant(ctx context.Context, caller identity.Identity, tender uuid.UUID, g lifecycle.AccessGrant) (lifecycle.AccessGrant, error) {
	if a.onGrant != nil {
		a.onGrant()
	}
	return a.fakeACL.Grant(ctx, caller, tender, g)
}

// lifecycleGrantFailingStore fails the read of a Tender.
type lifecycleGrantFailingStore struct {
	portlc.Store
	err error
}

func (s lifecycleGrantFailingStore) Get(context.Context, uuid.UUID, uuid.UUID) (lifecycle.Tender, error) {
	return lifecycle.Tender{}, s.err
}

// lifecycleGrantSetup replaces the parts of the grant route's wiring a test needs to change. A nil field keeps the default.
type lifecycleGrantSetup struct {
	crypto port.Encrypter
	cache  port.Cache
	store  func(portlc.Store) portlc.Store
	// unrestricted leaves the Tender open to every grant holder, as a Tender that was never restricted.
	unrestricted bool
}

// lifecycleGrantEnv is the grant route over the real stores and the real router, with a restricted Tender and an
// empty grant list at the ACL fake.
type lifecycleGrantEnv struct {
	api            *httpAPI
	tenant, tender uuid.UUID
	admin          identity.Identity
	acl            *lifecycleGrantACL
	cache          *memCache
}

func newLifecycleGrantEnv(t *testing.T, setup lifecycleGrantSetup) *lifecycleGrantEnv {
	t.Helper()
	tenant, tender := acceptedTender(t)
	insertStage(t, tenant, tender, "bid_preparation", true)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = $2 WHERE id = $1`, tender, !setup.unrestricted)
	require.NoError(t, err)
	e := &lifecycleGrantEnv{
		tenant: tenant, tender: tender, cache: &memCache{m: map[string][]byte{}},
		admin: identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}},
		acl:   &lifecycleGrantACL{fakeACL: &fakeACL{grants: map[uuid.UUID]lifecycle.AccessGrant{}}},
	}
	var crypto port.Encrypter = openCrypto{}
	if setup.crypto != nil {
		crypto = setup.crypto
	}
	var cache port.Cache = e.cache
	if setup.cache != nil {
		cache = setup.cache
	}
	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	var store portlc.Store = pglc.NewStore(pool)
	if setup.store != nil {
		store = setup.store(store)
	}
	ctrl := gomock.NewController(t)
	logger := mocks.NewMockLogger(ctrl)
	logger.EXPECT().Warn(gomock.Any(), gomock.Any()).AnyTimes()
	logger.EXPECT().Error(gomock.Any(), gomock.Any()).AnyTimes()
	grants := svclc.NewGrants(svclc.GrantDeps{
		Store: store, ACL: e.acl, Engine: &fakeEngine{}, Writes: write.NewRunner(tx, pgidem.NewStore()), Tx: tx,
		Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(), Cache: cache, Crypto: crypto, Log: logger, Lease: 30 * time.Second,
	})
	e.api = newHTTPAPI(t, lifecyclehttp.Routes(lifecyclehttp.Services{Grants: grants}))
	return e
}

// grant sends the POST as the person with the Idempotency-Key.
func (e *lifecycleGrantEnv) grant(id identity.Identity, tender uuid.UUID, body any, key string) *apiResponse {
	return e.api.do(id, http.MethodPost, "/api/v1/tenders/"+tender.String()+"/access-grants", body, "Idempotency-Key", key)
}

// addTender adds a second restricted Tender to the tenant and answers its id.
func (e *lifecycleGrantEnv) addTender(t *testing.T) uuid.UUID {
	t.Helper()
	tender := uuid.New()
	require.NoError(t, insertTender(asTenant(e.tenant), tenantPool(t, postgres.RoleApp), tender, e.tenant))
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, tender)
	require.NoError(t, err)
	return tender
}

func lifecycleGrantBody(user uuid.UUID, level string, extra map[string]any) map[string]any {
	body := map[string]any{"user_id": user.String(), "access_level": level}
	for k, v := range extra {
		body[k] = v
	}
	return body
}

func lifecycleGrantCount(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), query, args...).Scan(&n))
	return n
}

// lifecycleGrantUntouched checks that a refused grant reached no peer and left no key row, evidence entry or event.
func lifecycleGrantUntouched(t *testing.T, e *lifecycleGrantEnv, tender uuid.UUID, key string) {
	t.Helper()
	assert.Zero(t, e.acl.calls, "no peer call")
	assert.Empty(t, e.acl.grants)
	_, found := keyRow(t, e.tenant, key)
	assert.False(t, found, "no key row")
	assert.Zero(t, lifecycleGrantCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'GrantRequested'`, tender))
	assert.Zero(t, lifecycleGrantCount(t, `SELECT count(*) FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderAccessGranted'`, tender.String()))
}

type lifecycleGrantTransit struct {
	name   string
	crypto func(t *testing.T) port.Encrypter
}

// lifecycleGrantTransitDown answers key services that cannot seal: the service token cannot be read, and the key
// service refuses connections.
func lifecycleGrantTransitDown() []lifecycleGrantTransit {
	return []lifecycleGrantTransit{
		{"the service token cannot be read", func(t *testing.T) port.Encrypter {
			return lifecycleGrantDownKeys(t, filepath.Join(t.TempDir(), "absent"))
		}},
		{"the key service refuses connections", func(t *testing.T) port.Encrypter {
			token := filepath.Join(t.TempDir(), "token")
			require.NoError(t, os.WriteFile(token, []byte("static"), 0o600))
			return lifecycleGrantDownKeys(t, token)
		}},
	}
}

// lifecycleGrantOpenGate never closes a tenant's encryption.
type lifecycleGrantOpenGate struct{}

func (lifecycleGrantOpenGate) EncryptionClosed(context.Context, uuid.UUID) (bool, error) {
	return false, nil
}

// lifecycleGrantDownKeys is the platform-encryption adapter pointed at a refused port, with no retry.
func lifecycleGrantDownKeys(t *testing.T, tokenFile string) port.Encrypter {
	t.Helper()
	k, err := encryption.New(encryption.Config{
		Addr: "http://127.0.0.1:1", Mount: "transit", ErasureKeyTemplate: "erasure-{tenant_id}", DocumentKeyTemplate: "document-{tenant_id}",
		TokenFile: tokenFile, Environment: "local", Timeout: time.Second, Retries: -1,
	}, lifecycleGrantOpenGate{}, port.NopMetrics{})
	require.NoError(t, err)
	return k
}

func TestGrantRoute_TenantAdminWithoutTenderAdminRoleOrGrant_Returns201(t *testing.T) {
	e := newLifecycleGrantEnv(t, lifecycleGrantSetup{})
	caller := identity.Identity{TenantID: e.tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenantAdmin}}
	user := uuid.New()

	r := e.grant(caller, e.tender, lifecycleGrantBody(user, "edit", nil), uuid.NewString()).ok(t, http.StatusCreated)

	body := r.JSON(t)
	assert.Equal(t, user.String(), body["user_id"])
	assert.Equal(t, "edit", body["access_level"])
	assert.Equal(t, caller.UserID.String(), body["granted_by"])
	assert.Contains(t, e.acl.grants, user)
}

func TestGrantRoute_CallerIsNeitherTenderAdminNorTenantAdmin_Returns403(t *testing.T) {
	cases := []struct {
		name          string
		roles         []string
		unknownTender bool
	}{
		{"a caller with no role", nil, false},
		{"a caller with another role", []string{"tender_member"}, false},
		{"a caller with no role on a Tender that does not exist", nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLifecycleGrantEnv(t, lifecycleGrantSetup{})
			caller := identity.Identity{TenantID: e.tenant, UserID: uuid.New(), Roles: tc.roles}
			tender, key := e.tender, uuid.NewString()
			if tc.unknownTender {
				tender = uuid.New()
			}

			e.grant(caller, tender, lifecycleGrantBody(uuid.New(), "view", nil), key).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")

			lifecycleGrantUntouched(t, e, tender, key)
		})
	}
}

func TestGrantRoute_TenderIsNotVisibleToTheAdmin_Returns404(t *testing.T) {
	cases := []struct {
		name string
		// target answers the Tender the request names and the person who sends it.
		target func(e *lifecycleGrantEnv) (uuid.UUID, identity.Identity)
	}{
		{"a Tender that does not exist", func(e *lifecycleGrantEnv) (uuid.UUID, identity.Identity) { return uuid.New(), e.admin }},
		{"a restricted Tender of another tenant", func(e *lifecycleGrantEnv) (uuid.UUID, identity.Identity) {
			return e.tender, identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLifecycleGrantEnv(t, lifecycleGrantSetup{})
			tender, caller := tc.target(e)
			key := uuid.NewString()

			e.grant(caller, tender, lifecycleGrantBody(uuid.New(), "view", nil), key).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

			lifecycleGrantUntouched(t, e, e.tender, key)
			_, found := keyRow(t, caller.TenantID, key)
			assert.False(t, found, "no key row in the caller's tenant either")
		})
	}
}

func TestGrantRoute_TenderIsNotRestricted_Returns409(t *testing.T) {
	e := newLifecycleGrantEnv(t, lifecycleGrantSetup{unrestricted: true})
	key := uuid.NewString()

	e.grant(e.admin, e.tender, lifecycleGrantBody(uuid.New(), "view", nil), key).refused(t, http.StatusConflict, "TENDER_NOT_RESTRICTED")

	lifecycleGrantUntouched(t, e, e.tender, key)
}

func TestGrantRoute_ReadOfTheTenderFails_Returns500WithoutDetail(t *testing.T) {
	failure := errors.New("connection reset by the database")
	e := newLifecycleGrantEnv(t, lifecycleGrantSetup{store: func(s portlc.Store) portlc.Store {
		return lifecycleGrantFailingStore{Store: s, err: failure}
	}})
	key := uuid.NewString()

	r := e.grant(e.admin, e.tender, lifecycleGrantBody(uuid.New(), "view", nil), key)

	r.refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
	assert.NotContains(t, string(r.Body), failure.Error())
	lifecycleGrantUntouched(t, e, e.tender, key)
}

func TestGrantRoute_ReasonLength_Returns201AtTheLimitAnd400BeyondIt(t *testing.T) {
	cases := []struct {
		name   string
		reason string
		status int
	}{
		{"500 characters", strings.Repeat("a", 500), http.StatusCreated},
		{"500 multi-byte characters", strings.Repeat("é", 500), http.StatusCreated},
		{"501 characters", strings.Repeat("a", 501), http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLifecycleGrantEnv(t, lifecycleGrantSetup{})
			key := uuid.NewString()

			r := e.grant(e.admin, e.tender, lifecycleGrantBody(uuid.New(), "view", map[string]any{"reason": tc.reason}), key)

			if tc.status == http.StatusCreated {
				r.ok(t, http.StatusCreated)
				return
			}
			r.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
			problems, _ := r.JSON(t)["validationErrors"].([]any)
			require.NotEmpty(t, problems, "body: %s", r.Body)
			first, _ := problems[0].(map[string]any)
			assert.Equal(t, "reason", first["field"])
			assert.Equal(t, "is longer than 500 characters", first["message"])
			lifecycleGrantUntouched(t, e, e.tender, key)
		})
	}
}

func TestGrantRoute_KeyUsedEarlierForAnotherBodyUserOrTender_Returns422(t *testing.T) {
	cases := []struct {
		name string
		// again answers the Tender, the grantee and the level of the second request.
		again func(t *testing.T, e *lifecycleGrantEnv, user uuid.UUID) (tender, grantee uuid.UUID, level string)
	}{
		{"another level", func(_ *testing.T, e *lifecycleGrantEnv, user uuid.UUID) (uuid.UUID, uuid.UUID, string) {
			return e.tender, user, "approve"
		}},
		{"another grantee", func(_ *testing.T, e *lifecycleGrantEnv, _ uuid.UUID) (uuid.UUID, uuid.UUID, string) {
			return e.tender, uuid.New(), "edit"
		}},
		{"another Tender", func(t *testing.T, e *lifecycleGrantEnv, user uuid.UUID) (uuid.UUID, uuid.UUID, string) {
			return e.addTender(t), user, "edit"
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLifecycleGrantEnv(t, lifecycleGrantSetup{})
			key, user := uuid.NewString(), uuid.New()
			e.grant(e.admin, e.tender, lifecycleGrantBody(user, "edit", nil), key).ok(t, http.StatusCreated)
			tender, grantee, level := tc.again(t, e, user)

			e.grant(e.admin, tender, lifecycleGrantBody(grantee, level, nil), key).refused(t, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED")

			assert.Equal(t, 1, e.acl.calls, "the reused key makes no peer call")
			assert.Len(t, e.acl.grants, 1)
			assert.Equal(t, 1, lifecycleGrantCount(t, `SELECT count(*) FROM outbox_events WHERE tenant_id = $1 AND event_type = 'TenderAccessGranted'`, e.tenant))
		})
	}
}

func TestGrantRoute_EncryptionServiceUnavailableWhenSealingTheRequest_Returns503AndRecordsNothing(t *testing.T) {
	for _, tc := range lifecycleGrantTransitDown() {
		t.Run(tc.name, func(t *testing.T) {
			e := newLifecycleGrantEnv(t, lifecycleGrantSetup{crypto: tc.crypto(t)})
			key := uuid.NewString()

			e.grant(e.admin, e.tender, lifecycleGrantBody(uuid.New(), "view", nil), key).refused(t, http.StatusServiceUnavailable, "ENCRYPTION_UNAVAILABLE")

			lifecycleGrantUntouched(t, e, e.tender, key)
		})
	}
}

func TestGrantRoute_EncryptionServiceUnavailableWhenSealingTheReason_Returns503AndRecordsNothing(t *testing.T) {
	for _, tc := range lifecycleGrantTransitDown() {
		t.Run(tc.name, func(t *testing.T) {
			e := newLifecycleGrantEnv(t, lifecycleGrantSetup{crypto: tc.crypto(t)})
			key := uuid.NewString()

			e.grant(e.admin, e.tender, lifecycleGrantBody(uuid.New(), "view", map[string]any{"reason": "needs to price the works"}), key).
				refused(t, http.StatusServiceUnavailable, "ENCRYPTION_UNAVAILABLE")

			lifecycleGrantUntouched(t, e, e.tender, key)
		})
	}
}

func TestGrantRoute_Success_EnqueuesAccessGrantedWithTenderUserLevelGranterAndExpiry(t *testing.T) {
	cases := []struct {
		name string
		// expires is the expiry sent and the expiry the event carries, empty when none is sent.
		expires string
	}{
		{"with an expiry", "2027-01-02T03:04:05.123456789Z"},
		{"without an expiry", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLifecycleGrantEnv(t, lifecycleGrantSetup{})
			user := uuid.New()
			extra := map[string]any{}
			if tc.expires != "" {
				extra["expires_at"] = tc.expires
			}

			e.grant(e.admin, e.tender, lifecycleGrantBody(user, "approve", extra), uuid.NewString()).ok(t, http.StatusCreated)

			var tender, grantee, level, grantedBy string
			var expires *string
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload::jsonb -> 'data' ->> 'tender_id', payload::jsonb -> 'data' ->> 'user_id',
				payload::jsonb -> 'data' ->> 'access_level', payload::jsonb -> 'data' ->> 'granted_by', payload::jsonb -> 'data' ->> 'expires_at'
				FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderAccessGranted'`, e.tender.String()).
				Scan(&tender, &grantee, &level, &grantedBy, &expires))
			assert.Equal(t, e.tender.String(), tender)
			assert.Equal(t, user.String(), grantee)
			assert.Equal(t, "approve", level)
			assert.Equal(t, e.admin.UserID.String(), grantedBy)
			if tc.expires == "" {
				assert.Nil(t, expires, "an absent expiry is omitted")
				return
			}
			require.NotNil(t, expires)
			assert.Equal(t, tc.expires, *expires)
		})
	}
}

func TestGrantRoute_Success_DropsTheGranteesDashboardKeyEvenWhenTheCacheFails(t *testing.T) {
	t.Run("a reachable cache", func(t *testing.T) {
		e := newLifecycleGrantEnv(t, lifecycleGrantSetup{})
		user, other := uuid.New(), uuid.New()
		dashboard, otherDashboard := svclc.DashboardKey(e.tenant, user), svclc.DashboardKey(e.tenant, other)
		e.cache.Set(context.Background(), dashboard, []byte("stale"), time.Minute)
		e.cache.Set(context.Background(), otherDashboard, []byte("fresh"), time.Minute)

		e.grant(e.admin, e.tender, lifecycleGrantBody(user, "view", nil), uuid.NewString()).ok(t, http.StatusCreated)

		_, found := e.cache.Get(context.Background(), dashboard)
		assert.False(t, found, "the grantee's dashboard is dropped")
		_, found = e.cache.Get(context.Background(), otherDashboard)
		assert.True(t, found, "another person's dashboard is kept")
		_, found = e.cache.Get(context.Background(), "tnd:dashx:"+e.tenant.String()+":"+e.tender.String())
		assert.False(t, found, "a grant sets no security epoch")
	})
	t.Run("a cache that cannot be reached", func(t *testing.T) {
		rdb := valkey.Dial("127.0.0.1:1", "")
		t.Cleanup(func() { _ = rdb.Close() })
		e := newLifecycleGrantEnv(t, lifecycleGrantSetup{cache: valkey.New(rdb, time.Second)})
		user := uuid.New()

		e.grant(e.admin, e.tender, lifecycleGrantBody(user, "view", nil), uuid.NewString()).ok(t, http.StatusCreated)

		assert.Contains(t, e.acl.grants, user)
		assert.Equal(t, 1, lifecycleGrantCount(t, `SELECT count(*) FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderAccessGranted'`, e.tender.String()))
	})
}

func TestGrantRoute_Success_AppendsGrantRequestedEntryBeforeTheACLCall(t *testing.T) {
	e := newLifecycleGrantEnv(t, lifecycleGrantSetup{})
	user := uuid.New()
	reason := "needs to price the works"
	var requestedAtCall int
	e.acl.onGrant = func() {
		requestedAtCall = lifecycleGrantCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'GrantRequested'`, e.tender)
	}

	e.grant(e.admin, e.tender, lifecycleGrantBody(user, "edit", map[string]any{"reason": reason, "expires_at": "2027-01-02T03:04:05.123456789Z"}),
		uuid.NewString()).ok(t, http.StatusCreated)

	assert.Equal(t, 1, requestedAtCall, "the entry is committed in the claim step, before the peer is called")
	var actor uuid.UUID
	var tender, grantee, level, expires, sha, protected string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT l.actor_subject_id, l.payload ->> 'tender_id', l.payload ->> 'user_id',
		l.payload ->> 'access_level', l.payload ->> 'expires_at', l.payload ->> 'text_sha256', t.protected
		FROM evidence_log l JOIN evidence_entry_text t ON t.entry_id = l.id AND t.text_sha256 = l.payload ->> 'text_sha256'
		WHERE l.chain_key = $1 AND l.entry_type = 'GrantRequested'`, e.tender).Scan(&actor, &tender, &grantee, &level, &expires, &sha, &protected))
	assert.Equal(t, e.admin.UserID, actor)
	assert.Equal(t, e.tender.String(), tender)
	assert.Equal(t, user.String(), grantee)
	assert.Equal(t, "edit", level)
	assert.Equal(t, "2027-01-02T03:04:05.123456Z", expires)
	assert.Len(t, sha, 64)
	assert.NotContains(t, protected, reason, "the reason is stored sealed")
	assert.Zero(t, lifecycleGrantCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND payload::text LIKE '%' || $2 || '%'`, e.tender, reason),
		"the reason is not in the entry's facts")
}
