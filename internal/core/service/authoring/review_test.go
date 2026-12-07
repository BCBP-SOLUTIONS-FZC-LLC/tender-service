package authoring

import (
	"context"
	"errors"
	"testing"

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

func TestUnappliedStepIsRecorded(t *testing.T) {
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	failures := lifecyclemocks.NewMockFailureRecorder(ctrl)
	a := New(Deps{Tx: tx, Failures: failures})
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	d := authoring.Deliverable{ID: uuid.New(), TenderID: uuid.New()}
	step := portlc.Step{ID: uuid.New(), NodeKey: "Eng/Prep"}

	failures.EXPECT().Record(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, f portlc.TerminalFailure) error {
		assert.Equal(t, OpStepCompletionUnapplied, f.Operation)
		assert.Equal(t, d.ID, *f.SubjectID)
		return nil
	}).Times(2)
	for name, cause := range map[string]error{
		"a refusal of the transaction's own checks": errcode.New(errcode.OptimisticLockConflict, ""),
		"a failure of the database":                 errors.New("connection reset"),
	} {
		err := a.unapplied(context.Background(), id, OpStepCompletionUnapplied, d, step, cause)

		e, ok := errcode.As(err)
		require.True(t, ok, name)
		assert.Equal(t, errcode.InternalError, e.Code, "%s after the engine moved answers INTERNAL_ERROR and records the failure (§7.3.1 rule 11)", name)
		assert.ErrorIs(t, err, cause, name)
	}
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
		map[uuid.UUID]authoring.ContentVersion{versionID: {ID: versionID, FileName: &fileName}}, nil)

	src, err := a.renderSource(context.Background(), tenant, d)
	require.NoError(t, err)
	require.NotNil(t, src.File, "a Section past the first page is part of the artifact")
	assert.Equal(t, []uuid.UUID{versionID}, src.Versions)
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
