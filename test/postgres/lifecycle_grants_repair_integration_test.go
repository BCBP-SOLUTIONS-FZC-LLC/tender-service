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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// crashingACL stores a grant or removes it, then answers the error a test sets, as a peer that accepted the call and
// whose answer never reached the service.
type crashingACL struct {
	*fakeACL
	grantErr, revokeErr error
	// beforeErr refuses a grant or a revoke before the peer takes it.
	beforeErr error
}

func (c *crashingACL) Grant(ctx context.Context, caller identity.Identity, tender uuid.UUID, g lifecycle.AccessGrant) (lifecycle.AccessGrant, error) {
	if c.beforeErr != nil {
		return lifecycle.AccessGrant{}, c.beforeErr
	}
	out, err := c.fakeACL.Grant(ctx, caller, tender, g)
	if err == nil && c.grantErr != nil {
		return out, c.grantErr
	}
	return out, err
}

func (c *crashingACL) Revoke(ctx context.Context, caller identity.Identity, tender, user uuid.UUID, version int64) error {
	if c.beforeErr != nil {
		return c.beforeErr
	}
	err := c.fakeACL.Revoke(ctx, caller, tender, user, version)
	if err == nil && c.revokeErr != nil {
		return c.revokeErr
	}
	return err
}

type grantRepairEnv struct {
	tenant, tender, user uuid.UUID
	acl                  *crashingACL
	request              *svclc.Grants
	repair               *svclc.Grants
	id                   identity.Identity
	ctx                  context.Context
	sweep                *write.Sweep
}

func newGrantRepairEnv(t *testing.T) *grantRepairEnv {
	t.Helper()
	tenant, tender := acceptedTender(t)
	stage := insertStage(t, tenant, tender, "bid_preparation", true)
	var instance uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT workflow_instance_id FROM stage WHERE id = $1`, stage).Scan(&instance))
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, tender)
	require.NoError(t, err)
	user := uuid.New()
	unavailable := errcode.New(errcode.TenderAclUnavailable, "")
	e := &grantRepairEnv{tenant: tenant, tender: tender, user: user, ctx: asTenant(tenant),
		acl: &crashingACL{fakeACL: &fakeACL{grants: map[uuid.UUID]lifecycle.AccessGrant{}}, grantErr: unavailable, revokeErr: unavailable},
		id:  identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}}
	engine := &fakeEngine{steps: []portlc.Step{{ID: uuid.New(), InstanceID: instance, NodeKey: "prep", Holders: []uuid.UUID{user}}}}
	ctrl := gomock.NewController(t)
	cache := mocks.NewMockCache(ctrl)
	cache.EXPECT().Delete(gomock.Any(), gomock.Any()).AnyTimes()
	cache.EXPECT().Set(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	build := func(role string) *svclc.Grants {
		pool := tenantPool(t, role)
		tx := postgres.NewTransactor(pool)
		store := pglc.NewStore(pool)
		writes := write.NewRunner(tx, pgidem.NewStore())
		return svclc.NewGrants(svclc.GrantDeps{
			Store: store, ACL: e.acl, Engine: engine, Writes: writes, Tx: tx, Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(),
			Cache: cache, Crypto: openCrypto{}, Log: mocks.NewMockLogger(ctrl), Lease: 30 * time.Second,
		})
	}
	e.request, e.repair = build(postgres.RoleApp), build(postgres.RoleLoop)
	e.sweep = write.NewSweep(pgidem.NewClaims(tenantPool(t, postgres.RoleLoop))).Repair(e.repair, svclc.ResultAccessGrant, svclc.ResultAccessRevoke)
	return e
}

func (e *grantRepairEnv) outbox(t *testing.T, eventType string) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM outbox_events WHERE ordering_key = $1 AND event_type = $2`,
		e.tender.String(), eventType).Scan(&n))
	return n
}

func TestStaleGrantIsFinishedWhenTheGrantIsHeld(t *testing.T) {
	e := newGrantRepairEnv(t)
	key := &write.Key{Value: "stale-grant", Fingerprint: "g"}
	expires := time.Now().Add(time.Hour)
	grant := lifecycle.AccessGrant{UserID: e.user, Level: access.LevelEdit, ExpiresAt: &expires}
	_, _, err := e.request.Grant(e.ctx, e.id, key, e.tender, grant)
	require.Equal(t, "TENDER_ACL_UNAVAILABLE", codeName(t, err))
	require.Contains(t, e.acl.grants, e.user, "the peer took the grant")
	require.Zero(t, e.outbox(t, "TenderAccessGranted"))
	makeStale(t, e.tenant, key.Value)

	res, err := e.sweep.Run(context.Background(), 100, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Repaired, "the second transaction of the grant runs (§8.6)")
	assert.Equal(t, 1, e.outbox(t, "TenderAccessGranted"))
	status, _ := keyRow(t, e.tenant, key.Value)
	require.NotNil(t, status)
	assert.Equal(t, 201, *status)

	e.acl.grantErr = nil
	got, replayed, err := e.request.Grant(e.ctx, e.id, key, e.tender, grant)
	require.NoError(t, err)
	assert.True(t, replayed, "the repeated key answers the repaired grant")
	assert.Equal(t, access.LevelEdit, got.Level)
	assert.Equal(t, 1, e.outbox(t, "TenderAccessGranted"), "the event is published once")
}

func TestStaleGrantIsReleasedWhenTheGrantWasNeverTaken(t *testing.T) {
	e := newGrantRepairEnv(t)
	key := &write.Key{Value: "never-taken", Fingerprint: "n"}
	// The first call failed before the peer took the grant: the row is pending and the list holds nothing.
	e.acl.beforeErr = errcode.New(errcode.TenderAclUnavailable, "")
	_, _, err := e.request.Grant(e.ctx, e.id, key, e.tender, lifecycle.AccessGrant{UserID: e.user, Level: access.LevelEdit})
	require.Error(t, err)
	require.Empty(t, e.acl.grants)
	makeStale(t, e.tenant, key.Value)

	res, err := e.sweep.Run(context.Background(), 100, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Released, "the peer shows no effect: the row goes so a retry runs from the start")
	_, found := keyRow(t, e.tenant, key.Value)
	assert.False(t, found)
	assert.Zero(t, e.outbox(t, "TenderAccessGranted"))
}

func (e *grantRepairEnv) held(level access.Level) {
	e.acl.grants[e.user] = lifecycle.AccessGrant{UserID: e.user, Level: level, RecordVersion: 1}
}

func TestStaleRevokeIsFinishedWhenTheGrantIsGone(t *testing.T) {
	e := newGrantRepairEnv(t)
	e.held(access.LevelEdit)
	key := &write.Key{Value: "stale-revoke", Fingerprint: "r"}
	_, err := e.request.Revoke(e.ctx, e.id, key, e.tender, e.user)
	require.Equal(t, "TENDER_ACL_UNAVAILABLE", codeName(t, err))
	require.Empty(t, e.acl.grants, "the peer took the revoke")
	require.Zero(t, e.outbox(t, "TenderAccessRevoked"))
	makeStale(t, e.tenant, key.Value)

	res, err := e.sweep.Run(context.Background(), 100, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Repaired, "the second transaction of the revoke runs (§8.6)")
	assert.Equal(t, 1, e.outbox(t, "TenderAccessRevoked"))
	assert.Equal(t, 1, e.outbox(t, "TenderGrantRequired"), "the revoked user holds an open step (§7.1.29 step 9)")
	var entries int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'GrantRevoked'`,
		e.tender).Scan(&entries))
	assert.Equal(t, 1, entries)
	status, _ := keyRow(t, e.tenant, key.Value)
	require.NotNil(t, status)
	assert.Equal(t, 204, *status)

	e.acl.revokeErr = nil
	replayed, err := e.request.Revoke(e.ctx, e.id, key, e.tender, e.user)
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, 1, e.outbox(t, "TenderAccessRevoked"), "the event is published once")
}

func TestStaleRevokeIsReleasedWhenTheGrantIsStillHeld(t *testing.T) {
	e := newGrantRepairEnv(t)
	e.held(access.LevelEdit)
	e.acl.beforeErr = errcode.New(errcode.TenderAclUnavailable, "")
	key := &write.Key{Value: "never-revoked", Fingerprint: "n"}
	_, err := e.request.Revoke(e.ctx, e.id, key, e.tender, e.user)
	require.Error(t, err)
	makeStale(t, e.tenant, key.Value)

	res, err := e.sweep.Run(context.Background(), 100, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Released, "the peer shows no effect: the row goes so a retry runs from the start")
	_, found := keyRow(t, e.tenant, key.Value)
	assert.False(t, found)
	assert.Zero(t, e.outbox(t, "TenderAccessRevoked"))
}
