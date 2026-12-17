//go:build integration

package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
)

// offerRace is a vendor offer whose checks ran and whose recording transaction has not started yet.
type offerRace struct {
	e          *pdlEnv
	pkg        uuid.UUID
	invitation uuid.UUID
	record     func() error
}

// prepareOffer runs the offer's checks while the Package is issued, and keeps the recording step for the caller to run
// after whatever the test interleaves.
func prepareOffer(t *testing.T) offerRace {
	t.Helper()
	e := newPdlEnv(t)
	pkg := e.pkg(t, "issued", e.now.Add(-time.Minute))
	inv := e.invitation(t, pkg, "invited")
	var vendor uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT vendor_id FROM invitation WHERE id = $1`, inv).Scan(&vendor))
	id := identity.Identity{TenantID: e.tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}, RequestID: "req-offer"}
	state, _ := pdlState(t, pkg)
	require.Equal(t, "issued", state, "the checks see the Package issued")
	step, err := e.packages.PrepareOffer(asTenant(e.tenant), id, e.tender, pkg, vendor)
	require.NoError(t, err)
	return offerRace{e: e, pkg: pkg, invitation: inv, record: func() error {
		return e.tx.RunInTenantTx(context.Background(), e.tenant, func(ctx context.Context) error { return step(ctx, e.now) })
	}}
}

func TestOfferRecordedAfterTheCloseStartsTheEvaluationOnce(t *testing.T) {
	r := prepareOffer(t)
	_, _ = r.e.job.CloseDue(context.Background())
	state, _ := pdlState(t, r.pkg)
	require.Equal(t, "offers_received", state, "the close committed between the checks and the recording, and found no offer")
	require.Empty(t, r.e.stages.insertedFor(r.pkg), "the close started no evaluation Stage")

	require.NoError(t, r.record())

	assert.Equal(t, "late", pdlStatus(t, r.invitation), "the invitation records the offer as late (§7.5.7)")
	state, _ = pdlState(t, r.pkg)
	assert.Equal(t, "under_evaluation", state)
	assert.Len(t, r.e.stages.insertedFor(r.pkg), 1, "the recording transaction starts the Stage the close did not")
	_, _ = r.e.job.CloseDue(context.Background())
	assert.Len(t, r.e.stages.insertedFor(r.pkg), 1, "a later run of the close job starts no second Stage")
}

func TestOfferRecordedBeforeTheCloseLeavesTheEvaluationToTheClose(t *testing.T) {
	r := prepareOffer(t)

	require.NoError(t, r.record())

	assert.Equal(t, "late", pdlStatus(t, r.invitation), "an offer after the due date is late whichever commits first")
	state, _ := pdlState(t, r.pkg)
	require.Equal(t, "issued", state, "the offer commits before the close")
	assert.Empty(t, r.e.stages.insertedFor(r.pkg), "the Package is not closed, so the offer starts no Stage")

	_, _ = r.e.job.CloseDue(context.Background())

	state, _ = pdlState(t, r.pkg)
	assert.Equal(t, "under_evaluation", state)
	assert.Len(t, r.e.stages.insertedFor(r.pkg), 1, "the close starts the one evaluation Stage of the round")
	assert.Equal(t, "late", pdlStatus(t, r.invitation), "the close counts a late offer as an offer (§7.5.3 step 7)")
}
