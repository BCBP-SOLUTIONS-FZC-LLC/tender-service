//go:build integration

package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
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
func prepareOffer(t *testing.T) offerRace { return prepareOfferPlanning(t, nil) }

// prepareOfferPlanning is prepareOffer with the evaluation Stage's planning failing with planErr.
func prepareOfferPlanning(t *testing.T, planErr error) offerRace {
	t.Helper()
	e := newPdlEnv(t)
	e.stages.planErr = planErr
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

func TestOfferRecordedBeforeTheDueDateIsReceivedByThePerson(t *testing.T) {
	e := newPdlEnv(t)
	pkg := e.pkg(t, "issued", e.now.Add(time.Hour))
	inv := e.invitation(t, pkg, "invited")
	var vendor uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT vendor_id FROM invitation WHERE id = $1`, inv).Scan(&vendor))
	id := identity.Identity{TenantID: e.tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}, RequestID: "req-offer"}
	_, err := e.packages.PrepareOffer(asTenant(e.tenant), id, uuid.New(), pkg, vendor)
	assert.ErrorIs(t, err, errcode.New(errcode.PackageNotFound, ""), "the Package is read within the Tender named")
	step, err := e.packages.PrepareOffer(asTenant(e.tenant), id, e.tender, pkg, vendor)
	require.NoError(t, err)

	require.NoError(t, e.tx.RunInTenantTx(context.Background(), e.tenant, func(ctx context.Context) error { return step(ctx, e.now) }))

	assert.Equal(t, "offer_received", pdlStatus(t, inv))
	var moves []pdlEntry
	for _, entry := range pdlEntries(t, e.tender) {
		if entry.Type == "InvitationMoved" {
			moves = append(moves, entry)
		}
	}
	require.Len(t, moves, 1)
	assert.Equal(t, "person", moves[0].Kind)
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

func TestOfferRecordedAfterTheCloseWithAFailedPlanKeepsTheOfferAndRecordsTheStageFault(t *testing.T) {
	r := prepareOfferPlanning(t, errcode.New(errcode.WorkflowNotFound, ""))
	_, _ = r.e.job.CloseDue(context.Background())
	state, _ := pdlState(t, r.pkg)
	require.Equal(t, "offers_received", state, "the close committed between the checks and the recording")

	require.NoError(t, r.record(), "§7.5.7 a failed plan does not fail the offer of an issued Package")

	assert.Equal(t, "late", pdlStatus(t, r.invitation), "the offer is recorded as late")
	state, _ = pdlState(t, r.pkg)
	assert.Equal(t, "offers_received", state, "no Stage started")
	inserted := r.e.stages.insertedFor(r.pkg)
	require.Len(t, inserted, 1, "the recording transaction writes the stage_start record naming the Package")
	assert.Equal(t, errcode.WorkflowNotFound.Name(), inserted[0].Fault)
}

func TestOfferRecordedBeforeTheCloseWithAFailedPlanWritesNoFault(t *testing.T) {
	r := prepareOfferPlanning(t, errcode.New(errcode.WorkflowNotFound, ""))

	require.NoError(t, r.record())

	assert.Equal(t, "late", pdlStatus(t, r.invitation))
	assert.Empty(t, r.e.stages.insertedFor(r.pkg), "the Package is still issued, so the close job decides")
}
