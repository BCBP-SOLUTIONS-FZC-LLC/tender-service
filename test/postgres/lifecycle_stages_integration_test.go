//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func codeName(t *testing.T, err error) string {
	t.Helper()
	e, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	return e.Code.Name()
}

func TestStageListAndCancel(t *testing.T) {
	svc := tenderService(t)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(id.TenantID)
	d, _, err := svc.Create(ctx, id, &write.Key{Value: "create", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	tid := d.ID
	_, _, err = svc.Accept(ctx, id, &write.Key{Value: "accept", Fingerprint: "a"}, tid, nil)
	require.NoError(t, err)
	first := insertStage(t, id.TenantID, tid, "bid_preparation", true)
	second := insertStage(t, id.TenantID, tid, "expression_of_interest", false)

	page, err := svc.Stages(ctx, id, tid, false, nil, 1)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.NotNil(t, page.Next)
	rest, err := svc.Stages(ctx, id, tid, false, page.Next, 1)
	require.NoError(t, err)
	require.Len(t, rest.Items, 1)
	assert.Nil(t, rest.Next)
	assert.ElementsMatch(t, []uuid.UUID{first, second}, []uuid.UUID{page.Items[0].ID, rest.Items[0].ID})

	st, _, err := svc.CancelStage(ctx, id, &write.Key{Value: "cancel", Fingerprint: "x"}, tid, first, "assigned in error")
	require.NoError(t, err)
	assert.Equal(t, "cancelled", st.State)
	assert.Equal(t, lifecycle.PostureCancelled, st.Wanted, "the trigger sets the wanted posture")
	assert.NotNil(t, st.EndedAt)

	_, replayed, err := svc.CancelStage(ctx, id, &write.Key{Value: "cancel", Fingerprint: "x"}, tid, first, "assigned in error")
	require.NoError(t, err)
	assert.True(t, replayed)

	_, _, err = svc.CancelStage(ctx, id, &write.Key{Value: "again", Fingerprint: "y"}, tid, first, "again")
	assert.Equal(t, "STAGE_ENDED", codeName(t, err))
	_, _, err = svc.CancelStage(ctx, id, &write.Key{Value: "other", Fingerprint: "z"}, uuid.New(), first, "x")
	assert.Equal(t, "TENDER_NOT_FOUND", codeName(t, err))
	_, _, err = svc.CancelStage(ctx, id, &write.Key{Value: "missing", Fingerprint: "m"}, tid, uuid.New(), "x")
	assert.Equal(t, "STAGE_NOT_FOUND", codeName(t, err))

	live, err := svc.Stages(ctx, id, tid, true, nil, 10)
	require.NoError(t, err)
	require.Len(t, live.Items, 1, "live only leaves out the cancelled Stage")
	assert.Equal(t, second, live.Items[0].ID)

	_, _, err = svc.Hold(ctx, id, &write.Key{Value: "hold", Fingerprint: "h"}, tid, svclc.Hold{Reason: "client asked"})
	require.NoError(t, err)
	_, _, err = svc.CancelStage(ctx, id, &write.Key{Value: "held", Fingerprint: "hh"}, tid, second, "x")
	assert.Equal(t, "TENDER_ON_HOLD", codeName(t, err))

	var entryType string
	var text bool
	require.NoError(t, admin(t).QueryRow(context.Background(), `
		SELECT l.entry_type, EXISTS (SELECT 1 FROM evidence_entry_text x WHERE x.entry_id = l.id)
		FROM evidence_log l WHERE l.chain_key = $1 AND l.entry_type = 'StageCancelled'`, tid).Scan(&entryType, &text))
	assert.True(t, text, "the reason is kept in the entry-text row")
}

func TestStageStoreScopesLocksToTheirTender(t *testing.T) {
	tenant, tender := acceptedTender(t)
	stage := insertStage(t, tenant, tender, "bid_preparation", false)
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	ctx := asTenant(tenant)

	got, err := store.LockStage(ctx, tenant, tender, stage)
	require.NoError(t, err)
	assert.Equal(t, stage, got.ID)
	_, err = store.LockStage(ctx, tenant, uuid.New(), stage)
	assert.ErrorIs(t, err, lifecycle.ErrNotFound, "a Stage is not locked through another Tender's id")
	_, err = store.Stage(ctx, tenant, tender, uuid.New())
	assert.ErrorIs(t, err, lifecycle.ErrNotFound)

	code, err := store.StartRefusalCode(ctx, tenant, stage)
	require.NoError(t, err)
	assert.Empty(t, code, "a Stage whose start was never refused has no refusal code")
	empty, err := store.StagesOfInstances(ctx, tenant, nil)
	require.NoError(t, err)
	assert.Empty(t, empty)
}

func TestStageStoreInsertsAStageWithNoOverrides(t *testing.T) {
	tenant, tender := acceptedTender(t)
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	ctx := asTenant(tenant)
	n := lifecycle.NewStage{ID: uuid.New(), TenantID: tenant, TenderID: tender, Type: "bid_preparation", WorkflowID: uuid.New(),
		WorkflowVersionID: uuid.New(), StartedBy: uuid.New()}

	got, err := store.InsertStage(ctx, n)
	require.NoError(t, err)
	assert.Equal(t, n.ID, got.ID)
	assert.Equal(t, "bid_preparation", got.Type)
	var overrides string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT assignee_overrides::text FROM stage WHERE id = $1`, n.ID).Scan(&overrides))
	assert.JSONEq(t, `{}`, overrides, "a Stage with no overrides stores an empty map, never null")

	_, err = store.InsertStage(ctx, n)
	assert.Error(t, err, "a Stage id is used once")

	byService := n
	byService.ID, byService.StartedByService = uuid.New(), true
	_, err = store.InsertStage(ctx, byService)
	require.NoError(t, err)
	loop := pglc.NewStore(tenantPool(t, postgres.RoleLoop))
	for id, want := range map[uuid.UUID]bool{n.ID: false, byService.ID: true} {
		st, err := loop.EngineStage(asTenant(tenant), tenant, id)
		require.NoError(t, err)
		assert.Equal(t, want, st.StartedByService, "the marker is stored as inserted and read back")
	}
}

func TestStageCancellationReturnsEveryStoreAndPeerFailure(t *testing.T) {
	sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
		svc, id := tenderServiceWith(t, f), tenderAdmin()
		tender := movedTender(t, svc, id, "assessing")
		stage := insertStage(t, id.TenantID, tender, "bid_preparation", true)
		return failureScenario{writes: tenderWrites(t, tender), run: func() error {
			ctx := asTenant(id.TenantID)
			if _, err := svc.Stage(ctx, id, tender, stage); err != nil {
				return err
			}
			_, _, err := svc.CancelStage(ctx, id, &write.Key{Value: "cancel", Fingerprint: "x"}, tender, stage, "assigned in error")
			return err
		}}
	}, nil, nil)
}

func TestStageCancellationOfAClosedTenderIsRefused(t *testing.T) {
	svc, id := tenderService(t), tenderAdmin()
	ctx := asTenant(id.TenantID)
	tender := movedTender(t, svc, id, "assessing")
	stage := insertStage(t, id.TenantID, tender, "bid_preparation", true)
	closeTender(t, tender)
	_, _, err := svc.CancelStage(ctx, id, &write.Key{Value: "closed", Fingerprint: "c"}, tender, stage, "x")
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err), "a closed Tender's Stages are not cancelled")
}
