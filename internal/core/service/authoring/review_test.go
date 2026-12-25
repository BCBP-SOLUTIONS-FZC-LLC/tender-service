package authoring

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"testing/iotest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func TestStepErrorAnswersTheEngineAnswers(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want errcode.Code
	}{
		{name: "an answer the table does not name", err: &portlc.EngineError{Kind: portlc.EngineUnmapped, Code: "BAD_QUERY"}, want: errcode.InternalError},
		{name: "the service's rights", err: &portlc.EngineError{Kind: portlc.EngineForbidden, Code: "FORBIDDEN"}, want: errcode.InternalError},
		{name: "a step that moved", err: &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "INVALID_TASK_STATE"}, want: errcode.WorkflowStepConflict},
		{name: "a force-back with no step to return to", err: &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "FORCE_BACK_NO_SAVED_BRANCH"}, want: errcode.WorkflowStepConflict},
		{name: "a force target the workflow cannot run", err: &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "TARGET_NODE_NOT_FOUND"}, want: errcode.WorkflowStepConflict},
		{name: "a key the engine still runs", err: &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "IDEMPOTENCY_KEY_REPLAY"}, want: errcode.IdempotencyKeyInFlight},
		{name: "an outage", err: &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}, want: errcode.WorkflowEngineUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, ok := errcode.As(stepError(tt.err))
			require.True(t, ok)
			assert.Equal(t, tt.want, e.Code)
		})
	}
}

// noWait is a Runner whose read-back pauses are counted and never slept.
func noWait(t *testing.T, waits *[]time.Duration) *write.Runner {
	t.Helper()
	ctrl := gomock.NewController(t)
	return write.NewRunner(mocks.NewMockTransactor(ctrl), mocks.NewMockIdempotencyStore(ctrl)).WithWaiter(
		func(_ context.Context, d time.Duration) error { *waits = append(*waits, d); return nil })
}

func TestCompleteStepReadsBackUntilTheEngineAppliesTheCompletion(t *testing.T) {
	ctrl := gomock.NewController(t)
	steps := lifecyclemocks.NewMockStepActions(ctrl)
	var waits []time.Duration
	a := New(Deps{Steps: steps, Writes: noWait(t, &waits)})
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	step := portlc.Step{ID: uuid.New(), RecordVersion: 2}
	done := time.Now()
	open := portlc.Task{ID: step.ID, Status: "READY", Assignments: []portlc.Assignment{{UserID: id.UserID, Active: true}}}
	completed := portlc.Task{ID: step.ID, Status: "COMPLETED", Assignments: []portlc.Assignment{{UserID: id.UserID, CompletedAt: &done}}}
	steps.EXPECT().CompleteTask(gomock.Any(), id, gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	gomock.InOrder(
		steps.EXPECT().Task(gomock.Any(), id, step.ID).Return(open, nil).Times(2),
		steps.EXPECT().Task(gomock.Any(), id, step.ID).Return(completed, nil),
	)

	require.NoError(t, a.completeStep(context.Background(), id, step, "prepared", false), "a 202 the engine applies later is not a conflict (§16.2.1)")
	assert.Equal(t, []time.Duration{50 * time.Millisecond, 100 * time.Millisecond}, waits)
}

func TestCompleteStepStillOpenAtTheBoundAnswersEngineUnavailable(t *testing.T) {
	ctrl := gomock.NewController(t)
	steps := lifecyclemocks.NewMockStepActions(ctrl)
	var waits []time.Duration
	a := New(Deps{Steps: steps, Writes: noWait(t, &waits)})
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	step := portlc.Step{ID: uuid.New()}
	held := portlc.Task{ID: step.ID, Status: "IN_PROGRESS", RecordVersion: 3, Assignments: []portlc.Assignment{{UserID: id.UserID, Active: true}}}
	steps.EXPECT().Task(gomock.Any(), id, step.ID).Return(held, nil).AnyTimes()
	steps.EXPECT().CompleteTask(gomock.Any(), id, portlc.Task{ID: step.ID, RecordVersion: 3}, gomock.Any(),
		"step-"+step.ID.String()+"-"+id.UserID.String()).Return(nil)

	err := a.completeStep(context.Background(), id, step, "prepared", true)

	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.WorkflowEngineUnavailable, e.Code, "the retry with the key reads it back again (§7.3.1 rule 9)")
	var total time.Duration
	for _, w := range waits {
		total += w
	}
	assert.Equal(t, 3*time.Second, total)
}

func TestCompleteStepEndedByAnotherAnswersConflictWithoutWaiting(t *testing.T) {
	ctrl := gomock.NewController(t)
	steps := lifecyclemocks.NewMockStepActions(ctrl)
	var waits []time.Duration
	a := New(Deps{Steps: steps, Writes: noWait(t, &waits)})
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	step := portlc.Step{ID: uuid.New()}
	done := time.Now()
	steps.EXPECT().Task(gomock.Any(), id, step.ID).Return(portlc.Task{ID: step.ID, Status: "COMPLETED",
		Assignments: []portlc.Assignment{{UserID: uuid.New(), CompletedAt: &done}}}, nil)

	err := a.completeStep(context.Background(), id, step, "prepared", true)

	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.WorkflowStepConflict, e.Code)
	assert.Empty(t, waits)
}

func TestUnappliedStepIsRecorded(t *testing.T) {
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	failures := lifecyclemocks.NewMockFailureRecorder(ctrl)
	a := New(Deps{Tx: tx, Failures: failures})
	dept := uuid.New()
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{"reviewer_role"}, Departments: map[uuid.UUID]identity.Level{dept: identity.LevelReviewer}}
	d := authoring.Deliverable{ID: uuid.New(), TenderID: uuid.New()}
	step := portlc.Step{ID: uuid.New(), NodeKey: "Eng/Prep"}
	key := &write.Key{Value: "step-key", Fingerprint: "step-fingerprint"}
	section, version, comment := uuid.New(), uuid.New(), uuid.New()
	plan := planOf("Eng/Review", []map[string]any{{"kind": "user", "id": "u1"}},
		reviewed{section: authoring.Section{ID: section}, version: version, comments: []sealedComment{{id: comment, protected: "vault:v1:sealed"}}})

	var recorded []portlc.TerminalFailure
	failures.EXPECT().Record(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, f portlc.TerminalFailure) error {
		recorded = append(recorded, f)
		return nil
	}).Times(2)
	for name, cause := range map[string]error{
		"a refusal of the transaction's own checks": errcode.New(errcode.OptimisticLockConflict, ""),
		"a failure of the database":                 errors.New("connection reset"),
	} {
		err := a.unapplied(context.Background(), id, OpStepCompletionUnapplied, key, d, step, plan, cause)

		e, ok := errcode.As(err)
		require.True(t, ok, name)
		assert.Equal(t, errcode.InternalError, e.Code, "%s after the engine moved answers INTERNAL_ERROR and records the failure (§7.3.1 rule 11)", name)
		assert.ErrorIs(t, err, cause, name)
	}

	require.Len(t, recorded, 2)
	for _, f := range recorded {
		assert.Equal(t, OpStepCompletionUnapplied, f.Operation)
		assert.Equal(t, d.ID, *f.SubjectID)
		raw, err := json.Marshal(f.Inputs)
		require.NoError(t, err)
		var rec stepRecord
		require.NoError(t, json.Unmarshal(raw, &rec))
		assert.Equal(t, stepRecord{
			DeliverableID: d.ID, TaskID: step.ID, NodeKey: "Eng/Prep", TargetNodeKey: "Eng/Review", ActorID: id.UserID, ActorRoles: []string{"reviewer_role"},
			ActorDepartments: dept.String() + ":reviewer", Key: "step-key", Fingerprint: "step-fingerprint",
			Sections:       []stepSection{{SectionID: section, ContentVersionID: version}},
			SealedComments: []stepComment{{SectionID: section, ID: comment, Protected: "vault:v1:sealed"}},
			Recipients:     []map[string]any{{"kind": "user", "id": "u1"}},
		}, rec, "the record holds what the job needs to run the transaction again (§7.3.26 item 8)")
		assert.Contains(t, f.Inputs, lifecycle.InputSealedComments, "the sealed comments sit under the key the failure answer leaves out")
	}
}

func TestUnappliedStepIsRecordedAfterTheRequestsDeadline(t *testing.T) {
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	// The transaction refuses an ended context, as the database library does.
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			_, bounded := ctx.Deadline()
			assert.True(t, bounded, "the record is written under a bound of its own")
			return fn(ctx)
		})
	failures := lifecyclemocks.NewMockFailureRecorder(ctrl)
	var recorded []portlc.TerminalFailure
	failures.EXPECT().Record(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, f portlc.TerminalFailure) error {
		recorded = append(recorded, f)
		return nil
	}).AnyTimes()
	a := New(Deps{Tx: tx, Failures: failures})
	ended, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancel()

	err := a.unapplied(ended, identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}, OpStepCompletionUnapplied, nil,
		authoring.Deliverable{ID: uuid.New(), TenderID: uuid.New()}, portlc.Step{ID: uuid.New()}, stepPlan{}, context.DeadlineExceeded)

	assertCode(t, err, errcode.InternalError)
	assert.Len(t, recorded, 1, "the deadline that failed the transaction does not stop its record (§8.6)")
}

func TestRenderSource_MoreSectionsThanOnePage_ReadsEveryPage(t *testing.T) {
	ctrl := gomock.NewController(t)
	reads := authoringmocks.NewMockReadStore(ctrl)
	a := New(Deps{Reads: reads})
	tenant := uuid.New()
	d := authoring.Deliverable{ID: uuid.New(), Title: "Offer", NativeFile: true}

	first := make([]authoring.Section, sectionReadLimit)
	for i := range first {
		first[i] = authoring.Section{ID: uuid.New(), Position: i + 1, State: authoring.SectionAbandoned}
	}
	versionID := uuid.New()
	fileName := "offer.pdf"
	late := authoring.Section{ID: uuid.New(), Position: sectionReadLimit + 1, CurrentContentVersionID: &versionID}

	gomock.InOrder(
		reads.EXPECT().Sections(gomock.Any(), tenant, d.ID, 0, sectionReadLimit).Return(first, nil),
		reads.EXPECT().Sections(gomock.Any(), tenant, d.ID, sectionReadLimit, sectionReadLimit).Return([]authoring.Section{late}, nil),
	)
	reads.EXPECT().ContentVersionsByID(gomock.Any(), tenant, []uuid.UUID{versionID}).Return(
		map[uuid.UUID]authoring.ContentVersion{versionID: {ID: versionID, FileName: &fileName, ScanState: authoring.ScanClean}}, nil)

	src, err := a.renderSource(context.Background(), tenant, d)
	require.NoError(t, err)
	require.NotNil(t, src.File, "a Section past the first page is part of the artifact")
	assert.Equal(t, []uuid.UUID{versionID}, src.Versions)
}

func TestRenderSource_SectionContentThatCannotBeRead_AnswersObjectStoreUnavailable(t *testing.T) {
	for name, get := range map[string]struct {
		body io.ReadCloser
		err  error
	}{
		"the store does not answer": {err: errors.New("store down")},
		"the body breaks off":       {body: io.NopCloser(iotest.ErrReader(errors.New("connection reset")))},
	} {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			reads, objects := authoringmocks.NewMockReadStore(ctrl), mocks.NewMockObjectStore(ctrl)
			a := New(Deps{Reads: reads, Objects: objects})
			tenant, version := uuid.New(), uuid.New()
			d := authoring.Deliverable{ID: uuid.New()}
			reads.EXPECT().Sections(gomock.Any(), tenant, d.ID, 0, sectionReadLimit).
				Return([]authoring.Section{{ID: uuid.New(), CurrentContentVersionID: &version}}, nil)
			reads.EXPECT().ContentVersionsByID(gomock.Any(), tenant, []uuid.UUID{version}).
				Return(map[uuid.UUID]authoring.ContentVersion{version: {ID: version, ObjectKey: "content/1"}}, nil)
			objects.EXPECT().Get(gomock.Any(), "content/1", "").Return(get.body, get.err)

			_, err := a.renderSource(context.Background(), tenant, d)

			e, ok := errcode.As(err)
			require.True(t, ok, "want a coded error, got %v", err)
			assert.Equal(t, errcode.ObjectStoreUnavailable, e.Code)
		})
	}
}

// numberedSections is count Sections at positions from, from+1 and so on.
func numberedSections(from, count int) []authoring.Section {
	out := make([]authoring.Section, count)
	for i := range out {
		out[i] = authoring.Section{ID: uuid.New(), Position: from + i}
	}
	return out
}

func TestSubmitForReview_UnsubmittedSectionOnASecondPage_RefusesTheSubmission(t *testing.T) {
	ctrl := gomock.NewController(t)
	reads, tenders, engine := authoringmocks.NewMockReadStore(ctrl), lifecyclemocks.NewMockTenderAccess(ctrl), lifecyclemocks.NewMockWorkflowEngine(ctrl)
	a := New(Deps{Reads: reads, Tenders: tenders, Engine: engine})
	tenant, instance := uuid.New(), uuid.New()
	prepare := "Eng/Prep"
	owning := uuid.New()
	caller := identity.Identity{TenantID: tenant, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{owning: identity.LevelPreparator}}
	tender := lifecycle.Tender{ID: uuid.New(), State: lifecycle.StateActive}
	d := authoring.Deliverable{
		ID: uuid.New(), TenderID: tender.ID, StageID: uuid.New(), OwningDepartmentID: owning, RecordVersion: 3,
		State: authoring.DeliverableInPreparation, Nodes: authoring.NodeKeys{Prepare: &prepare},
	}
	late := authoring.Section{ID: uuid.New(), Position: sectionReadLimit + 1, Mandatory: true, State: authoring.SectionNotStarted}

	tenders.EXPECT().Load(gomock.Any(), caller, tender.ID, access.LevelEdit, true).Return(tender, nil)
	reads.EXPECT().Deliverable(gomock.Any(), tenant, tender.ID, d.ID).Return(d, nil)
	reads.EXPECT().StageInstance(gomock.Any(), tenant, d.StageID).Return(&instance, nil)
	engine.EXPECT().OpenSteps(gomock.Any(), caller, &instance, (*uuid.UUID)(nil)).Return(
		[]portlc.Step{{ID: uuid.New(), InstanceID: instance, NodeKey: prepare, Status: "READY", Holders: []uuid.UUID{caller.UserID}}}, nil)
	gomock.InOrder(
		reads.EXPECT().Sections(gomock.Any(), tenant, d.ID, 0, sectionReadLimit).Return(numberedSections(1, sectionReadLimit), nil),
		reads.EXPECT().Sections(gomock.Any(), tenant, d.ID, sectionReadLimit, sectionReadLimit).Return([]authoring.Section{late}, nil),
	)

	_, _, err := a.SubmitForReview(context.Background(), caller, nil, tender.ID, d.ID, d.RecordVersion+1)

	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.MandatorySectionsNotSubmitted, e.Code, "a Section past the first page holds the Deliverable back")
}
