//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

// failingStages builds the Stages hooks of an environment on dependencies that fail at the armed call.
func (e *reviewEnv) failingStages(f *armedFaults) *svcauth.Stages {
	c := f.ctrl
	return svcauth.NewStages(
		faulty[portauth.Store](f, "Store", authoringmocks.NewMockStore(c), portauth.Store(e.store)),
		faulty[portlc.TenderAccess](f, "Tenders", lifecyclemocks.NewMockTenderAccess(c), svclc.NewGate(e.tenders)),
		faulty[port.EvidenceLog](f, "Evidence", mocks.NewMockEvidenceLog(c), e.deps.Evidence),
		faulty[port.Outbox](f, "Outbox", mocks.NewMockOutbox(c), e.deps.Outbox),
	).WithArtifacts(faulty[portauth.Artifacts](f, "Artifacts", authoringmocks.NewMockArtifacts(c), e.deps.Artifacts))
}

func TestStageEndFailsWholeOnAnyDependencyFailure(t *testing.T) {
	e := newReviewEnv(t)
	scope, _ := e.prepared(t)
	f := newArmedFaults(t)
	stages := e.failingStages(f)
	end := portauth.StageEnd{
		TenantID: e.id.TenantID, TenderID: e.tender, StageID: e.stage, Cause: "The Stage was cancelled.",
		Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: e.id.UserID}, TraceID: "stage-end",
	}

	failed := sweepInSubtest(t, "end", f, e.id.TenantID, func(int) error {
		return e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error { return stages.Ended(ctx, end) })
	})
	for _, call := range []string{"Store.LockOpenDeliverablesOfStage", "Store.LockSections", "Store.MoveSection", "Store.DeleteDrafts", "Store.MoveDeliverable",
		"Artifacts.Void", "Evidence.Append", "Outbox.Enqueue", "Tenders.DepartmentsChanged"} {
		assert.Contains(t, failed, call)
	}
	d, err := e.reads.Deliverable(e.ctx, e.id, e.tender, e.deliverable)
	require.NoError(t, err)
	assert.Equal(t, authoring.DeliverableAbandoned, d.State, "the Deliverables of an ended Stage are abandoned")
	s, err := e.reads.Section(e.ctx, e.id, e.tender, scope)
	require.NoError(t, err)
	assert.Equal(t, authoring.SectionAbandoned, s.State)

	before := tenantRows(t, e.id.TenantID)
	require.NoError(t, e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error { return stages.Ended(ctx, end) }))
	assert.Equal(t, before, tenantRows(t, e.id.TenantID), "a Stage with no open Deliverable changes nothing")
}

func TestTenderClosureEndsStartingRunsWholeOrNotAtAll(t *testing.T) {
	e := newAutomationEnv(t, nil)
	e.gen.startErr = errcode.Wrap(errcode.LlmUnavailable, "", errors.New("timeout"))
	run, _, err := e.start(e.preparator, "starting")
	require.NoError(t, err)
	require.Equal(t, authoring.RunStarting, run.State())
	tender, err := svclc.NewGate(e.tenders).Load(e.ctx, e.id, e.tender, 0, false)
	require.NoError(t, err)
	f := newArmedFaults(t)
	stages := e.failingStages(f)

	failed := sweepInSubtest(t, "closure", f, e.id.TenantID, func(int) error {
		return e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error { return stages.OnTenderClosed(ctx, tender) })
	})
	assert.Contains(t, failed, "Store.EndStartingRuns")
	assert.Contains(t, failed, "Evidence.Append")
	ended, err := e.store.Run(e.ctx, e.id.TenantID, run.ID)
	require.NoError(t, err)
	assert.Equal(t, authoring.EndCancelled, *ended.EndReason)
}
