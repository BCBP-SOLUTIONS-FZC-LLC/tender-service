//go:build integration

package postgres_test

import (
	"context"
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

// fakeACL keeps one Tender's grants in memory and answers as the Tender ACL Service does.
type fakeACL struct {
	grants map[uuid.UUID]lifecycle.AccessGrant
	calls  int
}

func (a *fakeACL) Grants(context.Context, uuid.UUID, uuid.UUID, int, int) ([]lifecycle.AccessGrant, bool, error) {
	var out []lifecycle.AccessGrant
	for _, g := range a.grants {
		out = append(out, g)
	}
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
