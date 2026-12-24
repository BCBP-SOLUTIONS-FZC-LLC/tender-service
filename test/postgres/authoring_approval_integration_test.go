//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// awaitingApproval is an environment whose Deliverable the review has sent to the approver.
func awaitingApproval(t *testing.T) (*reviewEnv, authoring.Deliverable) {
	t.Helper()
	e := newApproveNodeEnv(t)
	scope, version := e.prepared(t)
	e.engine.afterComplete = []portlc.Step{e.step("Eng/Approve", e.approver.UserID)}
	_, _, err := e.outcome(e.reviewer, "approve-review", scope, version, authoring.TierReview, true)
	require.NoError(t, err)
	d, err := e.reads.Deliverable(e.ctx, e.id, e.tender, e.deliverable)
	require.NoError(t, err)
	require.Equal(t, authoring.DeliverableAwaitingApproval, d.State)
	return e, d.Deliverable
}

func TestApproval_OptionalSectionNobodySubmitted_DoesNotBlockIt(t *testing.T) {
	e, d := awaitingApproval(t)
	leaveOptional(t, e.deliverable, "{1,3}")

	var moved []uuid.UUID
	err := e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error {
		var err error
		moved, err = e.svc.Approved(ctx, e.approver, d)
		return err
	})

	require.NoError(t, err, "an optional Section never holds the Deliverable back (§7.3.8)")
	assert.Len(t, moved, 1, "only the submitted Section moves")
}

func TestApprovalHooksFailWholeOnAnyDependencyFailure(t *testing.T) {
	e, d := awaitingApproval(t)
	tenant := e.id.TenantID
	f := newArmedFaults(t)
	svc := e.failing(f)

	// The approver who also reviewed the Section breaks the two-person rule; one who did not does not.
	var violated bool
	failed := sweepInSubtest(t, "rule-kept", f, tenant, func(int) error {
		var err error
		violated, err = svc.TwoPersonViolation(e.ctx, tenant, d, e.approver.UserID)
		return err
	})
	for _, call := range []string{"Reads.TwoPersonRule", "Reads.Sections", "Reads.EarlierActors"} {
		assert.Contains(t, failed, call)
	}
	assert.False(t, violated)
	violated, err := e.svc.TwoPersonViolation(e.ctx, tenant, d, e.reviewer.UserID)
	require.NoError(t, err)
	assert.True(t, violated, "a person who reviewed the Section may not approve it")

	var moved int
	failed = sweepInSubtest(t, "approved", f, tenant, func(int) error {
		return e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error {
			ids, err := svc.Approved(ctx, e.approver, d)
			moved = len(ids)
			return err
		})
	})
	for _, call := range []string{"Store.LockDeliverable", "Store.LockSections", "Store.InsertOutcome", "Store.MoveSection", "Evidence.Append", "Store.MoveDeliverable"} {
		assert.Contains(t, failed, call)
	}
	assert.Equal(t, 1, moved, "the Section that declares tier 3 is approved with its Deliverable")
	got, err := e.reads.Deliverable(e.ctx, e.id, e.tender, e.deliverable)
	require.NoError(t, err)
	assert.Equal(t, authoring.DeliverableApproved, got.State)

	err = e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error {
		_, err := e.svc.Approved(ctx, e.approver, d)
		return err
	})
	assert.Equal(t, "DELIVERABLE_NOT_AWAITING_APPROVAL", codeName(t, err), "a Deliverable no longer awaiting approval takes no second approval")
}
