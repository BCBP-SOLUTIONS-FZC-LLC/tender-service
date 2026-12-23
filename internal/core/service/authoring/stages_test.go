package authoring

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

// authoringStageEndEnv wires Stages.Ended over strict fakes for one open Deliverable with no Sections.
type authoringStageEndEnv struct {
	stages   *Stages
	store    *authoringmocks.MockStore
	end      portauth.StageEnd
	open     authoring.Deliverable
	appended []evidence.Draft
}

// newAuthoringStageEndEnv expects the abandonment of the open Deliverable, which answers liveRun as its run, and
// appends an entry for the move and one more when the run ends.
func newAuthoringStageEndEnv(t *testing.T, liveRun authoring.Run, runEnds bool) *authoringStageEndEnv {
	t.Helper()
	ctrl := gomock.NewController(t)
	tenders, log, outbox := lifecyclemocks.NewMockTenderAccess(ctrl), mocks.NewMockEvidenceLog(ctrl), mocks.NewMockOutbox(ctrl)
	e := &authoringStageEndEnv{store: authoringmocks.NewMockStore(ctrl)}
	e.end = portauth.StageEnd{TenantID: uuid.New(), TenderID: uuid.New(), StageID: uuid.New(), Cause: "stage ended", Actor: evidence.JobActor("stage_end"), TraceID: "trace"}
	e.open = authoring.Deliverable{ID: uuid.New(), TenantID: e.end.TenantID, TenderID: e.end.TenderID, StageID: e.end.StageID, State: authoring.DeliverableInPreparation}
	e.stages = NewStages(e.store, tenders, log, outbox)
	e.stages.now = func() time.Time { return time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC) }
	e.stages.newID = uuid.New
	liveRun.TenantID, liveRun.DeliverableID = e.end.TenantID, e.open.ID

	ctx := gomock.Any()
	e.store.EXPECT().LockOpenDeliverablesOfStage(ctx, e.end.TenantID, e.end.StageID).Return([]authoring.Deliverable{e.open}, nil)
	e.store.EXPECT().LockSections(ctx, e.end.TenantID, e.open.ID).Return(nil, nil)
	e.store.EXPECT().DeleteDrafts(ctx, e.end.TenantID, e.open.ID).Return(nil)
	abandoned := e.open
	abandoned.State = authoring.DeliverableAbandoned
	e.store.EXPECT().MoveDeliverable(ctx, e.open, authoring.DeliverableAbandoned).Return(abandoned, nil)
	e.store.EXPECT().LiveRun(ctx, e.end.TenantID, e.open.ID).Return(liveRun, nil)
	entries := 1
	switch {
	case runEnds:
		entries = 2
		e.store.EXPECT().EndStartingRun(ctx, liveRun, e.stages.now(), authoring.EndCancelled).Return(liveRun, nil)
	case liveRun.GenerationID == nil:
		e.store.EXPECT().EndStartingRun(ctx, liveRun, e.stages.now(), authoring.EndCancelled).Return(authoring.Run{}, authoring.ErrNotFound)
	}
	log.EXPECT().Append(ctx, gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		e.appended = append(e.appended, d)
		return evidence.Entry{Draft: d, Seq: int64(len(e.appended))}, nil
	}).Times(entries)
	outbox.EXPECT().Enqueue(ctx, gomock.Any()).Return(nil).Times(3)
	tenders.EXPECT().DepartmentsChanged(ctx, e.end.TenantID, e.end.TenderID, gomock.Any()).Return(map[string]any{}, nil)
	return e
}

func TestStagesEnded_RunThatStartsBeforeItIsEnded_IsLeftToTheJob(t *testing.T) {
	t.Parallel()
	e := newAuthoringStageEndEnv(t, authoring.Run{ID: uuid.New()}, false)

	require.NoError(t, e.stages.Ended(context.Background(), e.end))
	assert.Len(t, e.appended, 1, "only the Deliverable's move; the started run is the job's to cancel (§2.15.6)")
}

func TestStagesEnded_DeliverableWithARunInStarting_EndsTheRunAsCancelledWithoutACall(t *testing.T) {
	t.Parallel()
	run := authoring.Run{ID: uuid.New()}
	e := newAuthoringStageEndEnv(t, run, true)

	require.NoError(t, e.stages.Ended(context.Background(), e.end))

	var ended []evidence.Draft
	for _, d := range e.appended {
		if d.EntryType == entryRunEnded {
			ended = append(ended, d)
		}
	}
	require.Len(t, ended, 1, "one AutomationRunEnded entry beside the move")
	assert.Equal(t, map[string]any{"run_id": run.ID, "end_reason": authoring.EndCancelled, "source": sourcePerson}, ended[0].Payload)
	assert.Equal(t, e.end.TenderID, ended[0].ChainKey)
	assert.Equal(t, e.end.Actor, ended[0].Actor)
}

func TestStagesEnded_DeliverableWithAStartedRun_LeavesTheRunToTheReconciliationJob(t *testing.T) {
	t.Parallel()
	e := newAuthoringStageEndEnv(t, authoring.Run{ID: uuid.New(), GenerationID: new("generation-1")}, false)

	require.NoError(t, e.stages.Ended(context.Background(), e.end))

	require.Len(t, e.appended, 1)
	assert.Equal(t, authoring.EntryDeliverableMoved, e.appended[0].EntryType)
}
