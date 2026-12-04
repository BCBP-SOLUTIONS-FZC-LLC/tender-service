//go:build integration

package postgres_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func TestAbandonFailsWholeOnAnyDependencyFailure(t *testing.T) {
	e := newReviewEnv(t)
	e.withCatalog(t, "Eng/Prep", "Eng/Review", "Ops/Next")
	e.prepared(t)
	e.engine.afterForce = []portlc.Step{e.step("Ops/Next", e.reviewer.UserID)}
	tenant := e.id.TenantID
	f := newArmedFaults(t)
	svc := e.failing(f)

	var got svcauth.Forced
	failed := sweepInSubtest(t, "abandon", f, tenant, func(attempt int) error {
		var err error
		got, _, err = svc.Abandon(e.ctx, e.id, &write.Key{Value: fmt.Sprintf("ab-%d", attempt), Fingerprint: "a"}, e.tender, e.deliverable, "Not needed.", e.recordVersion(t))
		return err
	})
	for _, call := range []string{"Store.StageWorkflow", "Steps.InstanceView", "Catalog.Nodes", "Crypto.Encrypt", "Steps.ForceForward", "Store.DeleteDrafts", "Store.MoveDeliverable",
		"Store.MoveSection", "Store.LiveRun", "Artifacts.Void", "Evidence.Append", "Outbox.Enqueue", "Tenders.DepartmentsChanged"} {
		assert.Contains(t, failed, call)
	}
	assert.Equal(t, authoring.DeliverableAbandoned, got.State)

	// A repeat of the key answers from the stored move.
	fr := newArmedFaults(t)
	svcR := e.failing(fr)
	failed = sweepInSubtest(t, "replay", fr, tenant, func(int) error {
		_, replayed, err := svcR.Abandon(e.ctx, e.id, &write.Key{Value: fmt.Sprintf("ab-%d", len(failed)+1), Fingerprint: "a"}, e.tender, e.deliverable, "Not needed.", 1)
		assert.True(t, replayed || err != nil)
		return err
	})
	assert.Contains(t, failed, "Reads.Deliverable")
}

func TestAbandonOfADeliverableWithNoLiveNodeForcesNothing(t *testing.T) {
	e := newReviewEnv(t)
	e.withCatalog(t, "Eng/Prep", "Eng/Review")
	e.prepared(t)
	e.engine.steps = nil
	forced := e.engine.state()

	_, _, err := e.svc.Abandon(e.ctx, e.id, &write.Key{Value: "ab-none", Fingerprint: "a"}, e.tender, e.deliverable, "No live step.", e.recordVersion(t))
	require.NoError(t, err)
	assert.Equal(t, forced, e.engine.state(), "no node of the Deliverable is live, so the workflow is not moved")
	d, err := e.reads.Deliverable(e.ctx, e.id, e.tender, e.deliverable)
	require.NoError(t, err)
	assert.Equal(t, authoring.DeliverableAbandoned, d.State)
}

func TestAbandonRefusals(t *testing.T) {
	e := newReviewEnv(t)
	e.withCatalog(t, "Eng/Prep", "Eng/Review")
	e.prepared(t)
	tenant := e.id.TenantID
	before := tenantRows(t, tenant)

	_, _, err := e.svc.Abandon(e.ctx, e.id, &write.Key{Value: "ab-last", Fingerprint: "a"}, e.tender, e.deliverable, "Nothing follows.", e.recordVersion(t))
	assert.Equal(t, "WORKFLOW_STEP_CONFLICT", codeName(t, err), "a Deliverable whose node is the last of the workflow has no node to force to")
	_, _, err = e.svc.Abandon(e.ctx, e.preparator, &write.Key{Value: "ab-role", Fingerprint: "r"}, e.tender, e.deliverable, "Not an admin.", e.recordVersion(t))
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err))
	after := tenantRows(t, tenant)
	assert.Equal(t, before["deliverable"], after["deliverable"])
	assert.Equal(t, before["section"], after["section"])
}
