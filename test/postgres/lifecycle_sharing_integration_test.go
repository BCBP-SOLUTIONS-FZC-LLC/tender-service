//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

type directory map[uuid.UUID]string

func (d directory) Active(context.Context, uuid.UUID) (map[uuid.UUID]string, error) { return d, nil }
func (d directory) Names(context.Context, uuid.UUID) map[uuid.UUID]string           { return d }

func TestDepartmentSharing(t *testing.T) {
	tenant, tender := acceptedTender(t)
	roads := uuid.New()
	pool := tenantPool(t, postgres.RoleApp)
	store := pglc.NewStore(pool)
	ctrl := gomock.NewController(t)
	cache := mocks.NewMockCache(ctrl)
	epochs := 0
	cache.EXPECT().Set(gomock.Any(), "tnd:dashx:"+tenant.String()+":"+tender.String(), gomock.Any(), 180*time.Second).
		Do(func(context.Context, string, []byte, time.Duration) { epochs++ }).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().Check(gomock.Any(), tenant, tender, gomock.Any(), true).Return(access.Grant{Level: access.LevelEdit}, nil).AnyTimes()
	standing := svclc.NewAccess(mocks.NewMockSystemDepartments(ctrl), grants, store)
	svc := svclc.NewSharing(standing, postgres.NewTransactor(pool), store, directory{roads: "Roads"}, pgevidence.NewLog(),
		postgres.NewOutbox(), cache)
	id := identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(tenant)

	l, err := svc.Share(ctx, id, tender, roads)
	require.NoError(t, err)
	require.Len(t, l.Items, 1)
	assert.Equal(t, lifecycle.RelationShared, l.Items[0].Relation)
	assert.Equal(t, "Roads", *l.Items[0].Name)
	version := l.Version

	again, err := svc.Share(ctx, id, tender, roads)
	require.NoError(t, err)
	assert.Equal(t, version, again.Version, "an existing share changes nothing")

	_, err = svc.Share(ctx, id, tender, uuid.New())
	assert.Equal(t, "DEPARTMENT_NOT_ACTIVE", codeName(t, err))

	l, err = svc.Unshare(ctx, id, tender, roads)
	require.NoError(t, err)
	assert.Empty(t, l.Items)
	assert.Equal(t, version+1, l.Version)
	assert.Equal(t, 2, epochs, "each change sets the security epoch, the repeat does not")

	var payload []byte
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload FROM outbox_events
		WHERE event_type = 'TenderDepartmentsChanged' AND ordering_key = $1 ORDER BY ordering_seq DESC LIMIT 1`, tender.String()).Scan(&payload))
	var ev struct {
		Data map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(payload, &ev))
	data := ev.Data
	if data == nil {
		require.NoError(t, json.Unmarshal(payload, &data))
	}
	assert.Equal(t, float64(version+1), data["version"])

	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, tender)
	require.NoError(t, err)
	_, err = svc.Share(ctx, id, tender, roads)
	assert.Equal(t, "SHARE_REFUSED_RESTRICTED", codeName(t, err))
}

func TestDepartmentShareLimit(t *testing.T) {
	tenant, tender := acceptedTender(t)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET shared_department_ids =
		ARRAY(SELECT gen_random_uuid() FROM generate_series(1, 64)) WHERE id = $1`, tender)
	require.NoError(t, err)
	pool := tenantPool(t, postgres.RoleApp)
	store := pglc.NewStore(pool)
	extra := uuid.New()
	err = postgres.NewTransactor(pool).RunInTx(asTenant(tenant), func(ctx context.Context) error {
		_, _, err := store.ShareDepartment(ctx, tenant, tender, extra)
		return err
	})
	assert.ErrorIs(t, err, lifecycle.ErrShareLimit, "a 65th share fails the check")
}

func TestDepartmentSharingReturnsEveryStoreAndPeerFailure(t *testing.T) {
	sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
		tenant, tender := acceptedTender(t)
		roads := uuid.New()
		pool := tenantPool(t, postgres.RoleApp)
		store := wrapped[portlc.Store](t, f, "Store", lifecyclemocks.NewMockStore, portlc.Store(pglc.NewStore(pool)))
		ctrl := gomock.NewController(t)
		cache := mocks.NewMockCache(ctrl)
		cache.EXPECT().Set(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
		grants := mocks.NewMockGrants(ctrl)
		grants.EXPECT().Check(gomock.Any(), tenant, tender, gomock.Any(), true).Return(access.Grant{Level: access.LevelEdit}, nil).AnyTimes()
		standing := svclc.NewAccess(mocks.NewMockSystemDepartments(ctrl), wrapped[port.Grants](t, f, "Grants", mocks.NewMockGrants, port.Grants(grants)), store)
		svc := svclc.NewSharing(standing, wrapped[port.Transactor](t, f, "Tx", mocks.NewMockTransactor, port.Transactor(postgres.NewTransactor(pool))), store,
			wrapped[port.DepartmentDirectory](t, f, "Directory", mocks.NewMockDepartmentDirectory, port.DepartmentDirectory(directory{roads: "Roads"})),
			wrapped[port.EvidenceLog](t, f, "Evidence", mocks.NewMockEvidenceLog, pgevidence.NewLog()),
			wrapped[port.Outbox](t, f, "Outbox", mocks.NewMockOutbox, postgres.NewOutbox()), cache)
		id := identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
		// The run shares, lists and unshares, so a failed later change leaves what the earlier one committed.
		return failureScenario{writes: tenderWrites(t, tender), steps: true, run: func() error {
			ctx := asTenant(tenant)
			if _, err := svc.Share(ctx, id, tender, roads); err != nil {
				return err
			}
			if _, err := svc.List(ctx, id, tender); err != nil {
				return err
			}
			_, err := svc.Unshare(ctx, id, tender, roads)
			return err
		}}
	}, nil, nil)
}
