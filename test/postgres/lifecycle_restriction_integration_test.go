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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func TestRestriction(t *testing.T) {
	tenant, tender := acceptedTender(t)
	shared := uuid.New()
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET shared_department_ids = ARRAY[$2::uuid] WHERE id = $1`, tender, shared)
	require.NoError(t, err)
	stage := insertStage(t, tenant, tender, "bid_preparation", true)
	var instance uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT workflow_instance_id FROM stage WHERE id = $1`, stage).Scan(&instance))
	kept, left := uuid.New(), uuid.New()
	acl := &fakeACL{grants: map[uuid.UUID]lifecycle.AccessGrant{}}
	engine := &fakeEngine{steps: []portlc.Step{{ID: uuid.New(), InstanceID: instance, NodeKey: "prep", Holders: []uuid.UUID{kept, left}}}}

	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	store := pglc.NewStore(pool)
	ctrl := gomock.NewController(t)
	cache := mocks.NewMockCache(ctrl)
	cache.EXPECT().Delete(gomock.Any(), gomock.Any()).AnyTimes()
	cache.EXPECT().Set(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().BatchCheck(gomock.Any(), tenant, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, pairs []port.GrantPair) ([]access.Grant, error) {
			out := make([]access.Grant, len(pairs))
			for i, p := range pairs {
				if g, ok := acl.grants[p.UserID]; ok {
					out[i] = access.Grant{Level: g.Level}
				}
			}
			return out, nil
		}).AnyTimes()
	standing := svclc.NewAccess(mocks.NewMockSystemDepartments(ctrl), grants, store)
	keys := pgidem.NewStore()
	writes := write.NewRunner(tx, keys)
	log := pgevidence.NewLog()
	crypto := mocks.NewMockEncrypter(ctrl)
	crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("vault:v1:request", nil).AnyTimes()
	tenders := svclc.NewTenders(standing, store, log, postgres.NewOutbox(), writes, crypto)
	grantSvc := svclc.NewGrants(svclc.GrantDeps{
		Store: store, ACL: acl, Engine: engine, Writes: writes, Tx: tx, Evidence: log, Outbox: postgres.NewOutbox(),
		Cache: cache, Crypto: crypto, Log: mocks.NewMockLogger(ctrl), Lease: 30 * time.Second,
	})
	sharing := svclc.NewSharing(standing, tx, store, directory{}, log, postgres.NewOutbox(), cache)
	svc := svclc.NewRestriction(tenders, grantSvc, sharing, standing, keys)
	id := identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(tenant)

	before, err := svc.State(ctx, id, tender)
	require.NoError(t, err)
	assert.False(t, before.Restricted)
	assert.Len(t, before.Shared, 1)
	assert.Len(t, before.Holders, 2)
	assert.True(t, before.Complete)

	retained := []lifecycle.AccessGrant{{UserID: kept, Level: access.LevelEdit}}
	key := &write.Key{Value: "restrict", Fingerprint: "r"}
	res, replayed, err := svc.Restrict(ctx, id, key, tender, retained)
	require.NoError(t, err)
	assert.False(t, replayed)
	assert.True(t, res.Tender.Restricted)
	assert.Empty(t, res.Tender.SharedDepartmentIDs, "the restriction clears the shares")
	assert.Equal(t, []svclc.GrantOutcome{{UserID: kept, Granted: true}}, res.Grants)
	assert.Equal(t, []uuid.UUID{left}, res.HoldersWithoutGrant)

	again, replayed, err := svc.Restrict(ctx, id, key, tender, retained)
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, res.Grants, again.Grants, "a replay reads the outcomes from the grant list")

	after, err := svc.State(ctx, id, tender)
	require.NoError(t, err)
	has := map[uuid.UUID]bool{}
	for _, h := range after.Holders {
		has[h.UserID] = h.HasGrant
	}
	assert.Equal(t, map[uuid.UUID]bool{kept: true, left: false}, has)

	entries := map[string]int{}
	rows, err := admin(t).Query(context.Background(), `SELECT entry_type FROM evidence_log WHERE chain_key = $1`, tender)
	require.NoError(t, err)
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		entries[s]++
	}
	assert.Equal(t, 1, entries["RestrictionApplied"])
	assert.Equal(t, 1, entries["DepartmentsUnshared"], "one per department that held a share")
	assert.Equal(t, 1, entries["GrantRequested"])

	events := map[string]int{}
	rows, err = admin(t).Query(context.Background(), `SELECT event_type FROM outbox_events WHERE ordering_key = $1`, tender.String())
	require.NoError(t, err)
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		events[s]++
	}
	for _, e := range []string{"TenderRestricted", "TenderDepartmentsChanged", "TenderAccessGranted", "TenderGrantRequired"} {
		assert.Equal(t, 1, events[e], e)
	}

	var completed bool
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT response_status IS NOT NULL FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = $2`, tenant, "restrict:"+kept.String()).Scan(&completed))
	assert.True(t, completed, "each retained grant completes its own key row")
}
