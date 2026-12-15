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

// departureWork reads one tenant's departure through the purge role the job runs under.
func departureWork(t *testing.T, store *pglc.Store, tenant uuid.UUID) lifecycle.Departure {
	t.Helper()
	d, err := store.Departure(context.Background(), tenant)
	require.NoError(t, err)
	return d
}

func TestDepartureStateMachine(t *testing.T) {
	ctx := context.Background()
	store := pglc.NewStore(tenantPool(t, postgres.RolePurge))
	tenant, exportID := uuid.New(), uuid.New()
	at := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	times := portlc.DepartureTimes{ChangedAt: &at, WindowOpenedAt: &at}

	require.NoError(t, store.InsertDeparture(ctx, tenant, lifecycle.DepartureWindowOpen, times))
	assert.Equal(t, lifecycle.DepartureWindowOpen, departureWork(t, store, tenant).State)

	work, err := store.WithWork(ctx, 1000)
	require.NoError(t, err)
	found := false
	for _, w := range work {
		found = found || w.TenantID == tenant
	}
	assert.True(t, found, "an open window has work for the job")

	ok, err := store.SetContact(ctx, tenant, "cipher")
	require.NoError(t, err)
	assert.True(t, ok)
	ok, err = store.StartExport(ctx, tenant, exportID)
	require.NoError(t, err)
	assert.True(t, ok)
	ok, err = store.StartExport(ctx, tenant, uuid.New())
	require.NoError(t, err)
	assert.False(t, ok, "a second export id does not replace the first")

	parts := []lifecycle.ExportPart{{PartName: "part-0001.zip", SizeBytes: 3, SHA256: "ab"}}
	ready := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	ok, err = store.MarkExportReady(ctx, tenant, exportID, ready, parts, "manifest")
	require.NoError(t, err)
	assert.True(t, ok)
	d := departureWork(t, store, tenant)
	assert.Equal(t, lifecycle.DepartureExportReady, d.State)
	require.NotNil(t, d.ExportID)
	assert.Equal(t, exportID, *d.ExportID)
	assert.Equal(t, parts, d.ExportParts)

	by, err := store.DepartureByExport(ctx, exportID)
	require.NoError(t, err)
	assert.Equal(t, tenant, by.TenantID)

	ok, err = store.SetExportToken(ctx, tenant, exportID, "token-sha")
	require.NoError(t, err)
	assert.True(t, ok)

	ok, err = store.MoveDeparture(ctx, tenant, lifecycle.DepartureExportReady, lifecycle.DepartureClosed, times)
	require.NoError(t, err)
	assert.True(t, ok)
	ok, err = store.MoveDeparture(ctx, tenant, lifecycle.DepartureExportReady, lifecycle.DepartureClosed, times)
	require.NoError(t, err)
	assert.False(t, ok, "a move from a state the row has left changes nothing")

	ok, err = store.ClearExport(ctx, tenant)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Nil(t, departureWork(t, store, tenant).ExportID)

	ok, err = store.MoveDeparture(ctx, tenant, lifecycle.DepartureClosed, lifecycle.DepartureDestroying, portlc.DepartureTimes{ChangedAt: &at, DestructionStartedAt: &at})
	require.NoError(t, err, "closed to destroying is a listed transition")
	assert.True(t, ok)
	for step := 1; step <= 7; step++ {
		ok, err = store.SetDestructionStep(ctx, tenant, step)
		require.NoError(t, err)
		assert.True(t, ok, "step %d", step)
	}
	ok, err = store.MarkDestroyed(ctx, tenant, at)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, lifecycle.DepartureDestroyed, departureWork(t, store, tenant).State)
}
