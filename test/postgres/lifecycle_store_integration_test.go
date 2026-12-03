//go:build integration

package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

func strp(s string) *string { return &s }

func TestLifecycleStoreTenderRecord(t *testing.T) {
	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	store := pglc.NewStore(pool)
	tenant := uuid.New()
	ctx := asTenant(tenant)
	id := uuid.New()
	pct := 40
	in := lifecycle.NewTender{Title: "Bridge works", ClientReference: strp("RFQ-1"), EstimatedValue: strp("1250000.50"),
		EstimatedValueCurrency: strp("AED"), WinProbabilityPct: &pct, ExpectedIssueDate: strp("2026-12-20"), Sector: strp("roads")}

	var created lifecycle.Tender
	require.NoError(t, tx.RunInTx(ctx, func(ctx context.Context) error {
		var err error
		created, err = store.Insert(ctx, id, tenant, in, time.Now())
		return err
	}))
	assert.Equal(t, lifecycle.StateReceived, created.State)
	assert.Equal(t, "1250000.50", *created.EstimatedValue, "money keeps its decimal places")
	assert.Equal(t, "2026-12-20", *created.ExpectedIssueDate)
	assert.Equal(t, int64(1), created.RecordVersion)

	got, err := store.Get(ctx, tenant, id)
	require.NoError(t, err)
	assert.Equal(t, created.Title, got.Title)
	_, err = store.Get(asTenant(uuid.New()), uuid.New(), id)
	assert.ErrorIs(t, err, lifecycle.ErrNotFound)

	edited, err := store.UpdateMetadata(ctx, tenant, id, lifecycle.Patch{RecordVersion: 1, Title: strp("Bridge works II"),
		Sector: lifecycle.Field[string]{Set: true}})
	require.NoError(t, err)
	assert.Equal(t, "Bridge works II", edited.Title)
	assert.Nil(t, edited.Sector, "a field set to null is cleared")
	assert.Equal(t, int64(2), edited.RecordVersion)

	_, err = store.UpdateMetadata(ctx, tenant, id, lifecycle.Patch{RecordVersion: 1, Title: strp("stale")})
	assert.ErrorIs(t, err, lifecycle.ErrVersionConflict)

	costed, err := store.UpdateBidCost(ctx, tenant, id, lifecycle.BidCost{RecordVersion: 2, Hours: strp("12.5"), Amount: strp("300"), Currency: strp("AED")})
	require.NoError(t, err)
	assert.Equal(t, "12.50", *costed.BidCostHours)

	require.NoError(t, tx.RunInTx(ctx, func(ctx context.Context) error {
		if _, err := store.GetForUpdate(ctx, tenant, id); err != nil {
			return err
		}
		moved, err := store.Move(ctx, tenant, id, lifecycle.StateReceived, lifecycle.StateAssessing)
		assert.Equal(t, lifecycle.StateAssessing, moved.State)
		return err
	}))
	_, err = store.Move(ctx, tenant, id, lifecycle.StateReceived, lifecycle.StateAssessing)
	assert.ErrorIs(t, err, lifecycle.ErrStateChanged, "a move from a state the row has left")
}

func TestLifecycleStoreListAppliesStanding(t *testing.T) {
	pool := tenantPool(t, postgres.RoleApp)
	store := pglc.NewStore(pool)
	tenant := uuid.New()
	ctx := asTenant(tenant)
	shared := uuid.New()
	ordinary, restricted, sharedTender := uuid.New(), uuid.New(), uuid.New()
	base := time.Now().Add(-time.Hour)
	for i, tid := range []uuid.UUID{ordinary, restricted, sharedTender} {
		_, err := store.Insert(ctx, tid, tenant, lifecycle.NewTender{Title: "T"}, base.Add(time.Duration(i)*time.Minute))
		require.NoError(t, err)
	}
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, restricted)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET shared_department_ids = ARRAY[$2::uuid] WHERE id = $1`, sharedTender, shared)
	require.NoError(t, err)

	ids := func(f portlc.ListFilter) []uuid.UUID {
		f.TenantID = tenant
		if f.Limit == 0 {
			f.Limit = 10
		}
		rows, err := store.List(ctx, f)
		require.NoError(t, err)
		var out []uuid.UUID
		for _, r := range rows {
			out = append(out, r.ID)
		}
		return out
	}
	assert.Equal(t, []uuid.UUID{sharedTender, restricted, ordinary}, ids(portlc.ListFilter{BroadStanding: true}), "newest received first")
	assert.Equal(t, []uuid.UUID{sharedTender, restricted}, ids(portlc.ListFilter{CallerDepartment: []uuid.UUID{shared}}),
		"a member sees shared Tenders; restricted ones come back for the grant check")
	assert.Equal(t, []uuid.UUID{restricted}, ids(portlc.ListFilter{}))

	page := ids(portlc.ListFilter{BroadStanding: true, Limit: 1})
	first, err := store.Get(ctx, tenant, page[0])
	require.NoError(t, err)
	next := ids(portlc.ListFilter{BroadStanding: true, Limit: 5, AfterReceivedAt: &first.ReceivedAt, AfterID: &first.ID})
	assert.Equal(t, []uuid.UUID{restricted, ordinary}, next, "keyset paging resumes after the cursor")
	assert.Len(t, ids(portlc.ListFilter{BroadStanding: true, States: []lifecycle.State{lifecycle.StateReceived}, TitleContains: strp("t")}), 3)
	assert.Empty(t, ids(portlc.ListFilter{BroadStanding: true, States: []lifecycle.State{lifecycle.StateAssessing, lifecycle.StateActive}}))
	assert.Empty(t, ids(portlc.ListFilter{BroadStanding: true, TitleContains: strp("zzz")}))

	_, err = store.Client(ctx, tenant, uuid.New())
	assert.ErrorIs(t, err, lifecycle.ErrNotFound)
	deps, err := store.WorkingDepartments(ctx, tenant, ordinary)
	require.NoError(t, err)
	assert.Empty(t, deps)
	live, err := store.LiveStages(ctx, tenant, []uuid.UUID{ordinary})
	require.NoError(t, err)
	assert.Empty(t, live[ordinary])
}

func TestTenderExistsAndRepublishReads(t *testing.T) {
	tenant, tender := acceptedTender(t)
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	ctx := asTenant(tenant)

	exists, live, err := store.Exists(ctx, tenant, tender)
	require.NoError(t, err)
	assert.True(t, exists)
	assert.True(t, live)
	exists, _, err = store.Exists(asTenant(uuid.New()), uuid.New(), tender)
	require.NoError(t, err)
	assert.False(t, exists, "a Tender of another tenant does not exist")

	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, tender)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `INSERT INTO chain_head (tenant_id, chain_key, last_seq, last_hash)
		VALUES ($1, $2, 3, 'x') ON CONFLICT (chain_key) DO UPDATE SET last_seq = 3`, tenant, tender)
	require.NoError(t, err)
	got, err := store.RestrictedForRepublish(ctx, tenant)
	require.NoError(t, err)
	assert.Equal(t, map[uuid.UUID]int64{tender: 3}, got)
}
