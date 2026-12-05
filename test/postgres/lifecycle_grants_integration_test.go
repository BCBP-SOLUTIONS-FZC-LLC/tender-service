//go:build integration

package postgres_test

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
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

	_, _, err = svc.Grant(ctx, id, &write.Key{Value: "g2", Fingerprint: "g2"}, tender, grant)
	require.NoError(t, err, "a duplicate of the same level is success")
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
