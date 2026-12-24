package lifecycle

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

type retryFixture struct {
	job    *StageRetry
	store  *lifecyclemocks.MockEngineStore
	engine *lifecyclemocks.MockWorkflowEngine
	log    *mocks.MockEvidenceLog
	out    *mocks.MockOutbox
	logger *mocks.MockLogger
	stage  lifecycle.EngineStage
	now    time.Time
}

func newRetryFixture(t *testing.T) *retryFixture {
	t.Helper()
	ctrl := gomock.NewController(t)
	f := &retryFixture{
		store: lifecyclemocks.NewMockEngineStore(ctrl), engine: lifecyclemocks.NewMockWorkflowEngine(ctrl),
		log: mocks.NewMockEvidenceLog(ctrl), out: mocks.NewMockOutbox(ctrl), logger: mocks.NewMockLogger(ctrl),
		now: time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC),
	}
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	cfg := StageRetryConfig{
		Policy: lifecycle.RetryPolicy{Base: 15 * time.Second, Cap: 15 * time.Minute, MaxTries: 24}, Lease: 2 * time.Minute, Batch: 10,
	}
	f.job = NewStageRetry(cfg, tx, f.store, f.engine, f.log, f.out, f.logger)
	f.job.now = func() time.Time { return f.now }
	f.stage = lifecycle.EngineStage{
		ID: uuid.New(), TenantID: uuid.New(), TenderID: uuid.New(), Type: "bid_preparation", State: "in_progress",
		WorkflowVersionID: uuid.New(), Wanted: lifecycle.PostureRunning, StartedBySubjectID: uuid.New(),
	}
	return f
}

func (f *retryFixture) claims() {
	f.store.EXPECT().ClaimEngineCalls(gomock.Any(), 10, 2*time.Minute).
		Return([]portlc.StageRef{{TenantID: f.stage.TenantID, StageID: f.stage.ID}}, nil)
	f.store.EXPECT().EngineStage(gomock.Any(), f.stage.TenantID, f.stage.ID).Return(f.stage, nil)
	f.store.EXPECT().LockEngineStage(gomock.Any(), f.stage.TenantID, f.stage.TenderID, f.stage.ID).Return(f.stage, nil).AnyTimes()
}

func (f *retryFixture) run(t *testing.T) {
	t.Helper()
	n, err := f.job.RunOnce(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, n)
}

// results runs the job over its one claimed Stage and gives the items it reported as skipped, retry or terminal.
func (f *retryFixture) results(t *testing.T) map[string]int {
	t.Helper()
	ctx, items := port.WithItemResults(context.Background())
	n, err := f.job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	return items.Counts()
}

func (f *retryFixture) withInstance(status lifecycle.InstanceStatus) portlc.Instance {
	id := uuid.New()
	f.stage.InstanceID = &id
	running := lifecycle.PostureRunning
	f.stage.Applied = &running
	inst := portlc.Instance{ID: id, Status: status, RecordVersion: 3}
	f.engine.EXPECT().Instance(gomock.Any(), f.stage.TenantID, id).Return(inst, nil)
	return inst
}

func (f *retryFixture) entries(t *testing.T, types ...string) {
	t.Helper()
	for _, want := range types {
		f.log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
			assert.Equal(t, want, d.EntryType)
			assert.Equal(t, f.stage.TenderID, d.ChainKey)
			assert.Equal(t, evidence.JobActor("stage_retry"), d.Actor)
			return evidence.Entry{Draft: d, Seq: 1}, nil
		})
	}
}

func engineErr(kind portlc.EngineErrorKind, code string) error {
	return &portlc.EngineError{Kind: kind, Code: code}
}

func TestStageRetryStartAccepted(t *testing.T) {
	f := newRetryFixture(t)
	base := f.now.Add(72 * time.Hour)
	f.stage.BaseDate = &base
	inst := uuid.New()
	f.claims()
	f.engine.EXPECT().Start(gomock.Any(), f.stage.TenantID, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, req portlc.StartRequest) (portlc.Instance, error) {
			assert.Equal(t, f.stage.StartedBySubjectID, req.StartedBy, "the same caller on every retry (§7.1.20 step 6)")
			assert.Equal(t, f.stage.ID, req.StageID)
			assert.Equal(t, &base, req.BaseDate)
			return portlc.Instance{ID: inst}, nil
		})
	f.store.EXPECT().RecordStartAccepted(gomock.Any(), f.stage.TenantID, f.stage.ID, inst, &base).Return(nil)
	f.run(t)
}

func TestStageRetryDuplicateStartReadsTheInstance(t *testing.T) {
	f := newRetryFixture(t)
	inst := uuid.New()
	f.claims()
	f.engine.EXPECT().Start(gomock.Any(), gomock.Any(), gomock.Any()).Return(portlc.Instance{}, engineErr(portlc.EngineDuplicate, "DUPLICATE_BUSINESS_KEY"))
	f.engine.EXPECT().FindByBusinessKey(gomock.Any(), f.stage.TenantID, f.stage.TenderID, f.stage.ID).Return(portlc.Instance{ID: inst}, true, nil)
	f.store.EXPECT().RecordStartAccepted(gomock.Any(), f.stage.TenantID, f.stage.ID, inst, nil).Return(nil)
	f.run(t)
}

func TestStageRetryDuplicateStartRecordsTheBaseDateTheInstanceHolds(t *testing.T) {
	f := newRetryFixture(t)
	wanted := f.now.Add(72 * time.Hour)
	held := f.now.Add(24 * time.Hour)
	f.stage.BaseDate = &wanted
	inst := uuid.New()
	f.claims()
	f.engine.EXPECT().Start(gomock.Any(), gomock.Any(), gomock.Any()).Return(portlc.Instance{}, engineErr(portlc.EngineDuplicate, "DUPLICATE_BUSINESS_KEY"))
	f.engine.EXPECT().FindByBusinessKey(gomock.Any(), f.stage.TenantID, f.stage.TenderID, f.stage.ID).Return(portlc.Instance{ID: inst, BaseDate: &held}, true, nil)
	f.store.EXPECT().RecordStartAccepted(gomock.Any(), f.stage.TenantID, f.stage.ID, inst, &held).Return(nil)
	f.run(t)
}

func TestStageRetryTransientStartBacksOff(t *testing.T) {
	f := newRetryFixture(t)
	f.stage.Attempts = 2
	f.claims()
	f.engine.EXPECT().Start(gomock.Any(), gomock.Any(), gomock.Any()).Return(portlc.Instance{}, engineErr(portlc.EngineUnavailable, "UNAVAILABLE"))
	f.store.EXPECT().RecordAttemptFailed(gomock.Any(), f.stage.TenantID, f.stage.ID, gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, next time.Time) (int, error) {
			assert.InDelta(t, float64(60*time.Second), float64(next.Sub(f.now)), float64(13*time.Second), "15 s times 2^2 with jitter")
			return 3, nil
		})
	f.run(t)
}

func TestStageRetryStartAtBoundIsRecordedAndParked(t *testing.T) {
	f := newRetryFixture(t)
	f.stage.Attempts = 23
	f.claims()
	f.engine.EXPECT().Start(gomock.Any(), gomock.Any(), gomock.Any()).Return(portlc.Instance{}, engineErr(portlc.EngineUnavailable, "UNAVAILABLE"))
	f.store.EXPECT().RecordAttemptFailed(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(24, nil)
	f.store.EXPECT().InsertTerminalFailure(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, tf portlc.TerminalFailure) error {
		assert.Equal(t, OpStageStart, tf.Operation)
		assert.Equal(t, 24, tf.Attempts)
		assert.Equal(t, "UNAVAILABLE", tf.ErrorCode)
		return nil
	})
	f.entries(t, lifecycle.EntryFailureRecord)
	f.out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, evs ...port.Event) error {
		assert.Equal(t, "TenderStageStartFailed", evs[0].Type)
		assert.Equal(t, f.stage.TenderID, evs[0].OrderingKey)
		return nil
	})
	f.store.EXPECT().Park(gomock.Any(), f.stage.TenantID, f.stage.ID).Return(nil)
	f.run(t)
}

func TestStageRetryRefusedPersonStartEndsAtOnce(t *testing.T) {
	f := newRetryFixture(t)
	f.claims()
	f.engine.EXPECT().Start(gomock.Any(), gomock.Any(), gomock.Any()).Return(portlc.Instance{}, engineErr(portlc.EngineRefused, "ASSIGNEE_INELIGIBLE"))
	f.store.EXPECT().CancelStage(gomock.Any(), f.stage.TenantID, f.stage.ID, "in_progress").Return(nil)
	f.entries(t, lifecycle.EntryStageCancelled, lifecycle.EntryStartRefused, lifecycle.EntryFailureRecord)
	f.store.EXPECT().InsertTerminalFailure(gomock.Any(), gomock.Any()).Return(nil)
	f.out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(nil)
	f.store.EXPECT().RecordApplied(gomock.Any(), f.stage.TenantID, f.stage.ID, lifecycle.PostureCancelled).Return(nil)
	f.run(t)
}

func TestStageRetryRefusedStartKeepsTheOffendingNodes(t *testing.T) {
	f := newRetryFixture(t)
	f.claims()
	refusal := &portlc.EngineError{Kind: portlc.EngineRefused, Code: "ASSIGNEE_INELIGIBLE", NodeKeys: []string{"review", "approve"}}
	f.engine.EXPECT().Start(gomock.Any(), gomock.Any(), gomock.Any()).Return(portlc.Instance{}, refusal)
	f.store.EXPECT().CancelStage(gomock.Any(), f.stage.TenantID, f.stage.ID, "in_progress").Return(nil)
	f.entries(t, lifecycle.EntryStageCancelled, lifecycle.EntryStartRefused, lifecycle.EntryFailureRecord)
	f.store.EXPECT().InsertTerminalFailure(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, tf portlc.TerminalFailure) error {
		assert.Equal(t, []string{"review", "approve"}, tf.Inputs["node_keys"])
		return nil
	})
	f.out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(nil)
	f.store.EXPECT().RecordApplied(gomock.Any(), f.stage.TenantID, f.stage.ID, lifecycle.PostureCancelled).Return(nil)
	f.run(t)
}

func TestStageRetryRefusedServiceStartRetries(t *testing.T) {
	f := newRetryFixture(t)
	f.stage.StartedByService = true
	f.claims()
	f.engine.EXPECT().Start(gomock.Any(), gomock.Any(), gomock.Any()).Return(portlc.Instance{}, engineErr(portlc.EngineRefused, "VERSION_NOT_PUBLISHED"))
	f.store.EXPECT().RecordAttemptFailed(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(1, nil)
	f.run(t)
}

func TestStageRetryForbiddenParksAnyCall(t *testing.T) {
	f := newRetryFixture(t)
	f.stage.Wanted = lifecycle.PosturePaused
	inst := f.withInstance(lifecycle.InstanceRunning)
	f.claims()
	f.engine.EXPECT().Pause(gomock.Any(), f.stage.TenantID, inst).Return(engineErr(portlc.EngineForbidden, "FORBIDDEN"))
	f.store.EXPECT().RecordAttemptFailed(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(1, nil)
	f.store.EXPECT().InsertTerminalFailure(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, tf portlc.TerminalFailure) error {
		assert.Equal(t, OpStagePause, tf.Operation)
		return nil
	})
	f.entries(t, lifecycle.EntryFailureRecord)
	f.store.EXPECT().Park(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	f.run(t)
}

func TestStageRetryPauseAtBoundKeepsRetrying(t *testing.T) {
	f := newRetryFixture(t)
	f.stage.Wanted = lifecycle.PosturePaused
	f.stage.Attempts = 23
	f.withInstance(lifecycle.InstanceDegraded)
	f.claims()
	f.engine.EXPECT().Pause(gomock.Any(), gomock.Any(), gomock.Any()).Return(engineErr(portlc.EngineUnavailable, "UNAVAILABLE"))
	f.store.EXPECT().RecordAttemptFailed(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(24, nil)
	f.store.EXPECT().InsertTerminalFailure(gomock.Any(), gomock.Any()).Return(nil)
	f.entries(t, lifecycle.EntryFailureRecord)
	f.run(t)
}

// A hold, resume or cancel that committed during the call re-armed the Stage, so the failed call is not counted and the
// Stage is not parked: the job makes the new call (§7.1.0 terminal failure item 3).
func TestStageRetryFailureOfAnOutdatedCallRecordsNothing(t *testing.T) {
	f := newRetryFixture(t)
	f.stage.Wanted = lifecycle.PosturePaused
	inst := f.withInstance(lifecycle.InstanceRunning)
	locked := f.stage
	locked.Wanted = lifecycle.PostureCancelled
	f.store.EXPECT().ClaimEngineCalls(gomock.Any(), 10, 2*time.Minute).
		Return([]portlc.StageRef{{TenantID: f.stage.TenantID, StageID: f.stage.ID}}, nil)
	f.store.EXPECT().EngineStage(gomock.Any(), f.stage.TenantID, f.stage.ID).Return(f.stage, nil)
	f.store.EXPECT().LockEngineStage(gomock.Any(), f.stage.TenantID, f.stage.TenderID, f.stage.ID).Return(locked, nil)
	// A refusal of the service's own rights records and parks at the first attempt.
	f.engine.EXPECT().Pause(gomock.Any(), f.stage.TenantID, inst).Return(engineErr(portlc.EngineForbidden, "FORBIDDEN"))

	f.run(t)
}

func TestStageRetrySignals(t *testing.T) {
	tests := []struct {
		name   string
		wanted lifecycle.Posture
		status lifecycle.InstanceStatus
		call   func(f *retryFixture, inst portlc.Instance)
		apply  lifecycle.Posture
	}{
		{name: "pause", wanted: lifecycle.PosturePaused, status: lifecycle.InstanceRunning, apply: lifecycle.PosturePaused,
			call: func(f *retryFixture, inst portlc.Instance) {
				f.engine.EXPECT().Pause(gomock.Any(), gomock.Any(), inst).Return(nil)
			}},
		{name: "already paused", wanted: lifecycle.PosturePaused, status: lifecycle.InstancePaused, apply: lifecycle.PosturePaused,
			call: func(*retryFixture, portlc.Instance) {}},
		{name: "resume", wanted: lifecycle.PostureRunning, status: lifecycle.InstancePaused, apply: lifecycle.PostureRunning,
			call: func(f *retryFixture, inst portlc.Instance) {
				f.engine.EXPECT().Resume(gomock.Any(), gomock.Any(), inst).Return(nil)
			}},
		{name: "cancel", wanted: lifecycle.PostureCancelled, status: lifecycle.InstanceRunning, apply: lifecycle.PostureCancelled,
			call: func(f *retryFixture, inst portlc.Instance) {
				f.engine.EXPECT().Cancel(gomock.Any(), gomock.Any(), inst).Return(nil)
			}},
		{name: "cancel already terminal", wanted: lifecycle.PostureCancelled, status: lifecycle.InstanceRunning, apply: lifecycle.PostureCancelled,
			call: func(f *retryFixture, inst portlc.Instance) {
				f.engine.EXPECT().Cancel(gomock.Any(), gomock.Any(), inst).Return(engineErr(portlc.EngineAlreadyTerminal, "INSTANCE_ALREADY_TERMINAL"))
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newRetryFixture(t)
			f.stage.Wanted = tt.wanted
			inst := f.withInstance(tt.status)
			f.claims()
			tt.call(f, inst)
			f.store.EXPECT().RecordApplied(gomock.Any(), f.stage.TenantID, f.stage.ID, tt.apply).Return(nil)
			f.run(t)
		})
	}
}

// engineCallMetrics records the calls the stage engine metric was counted for, as operation/result.
type engineCallMetrics struct {
	port.NopMetrics
	calls []string
}

func (m *engineCallMetrics) StageEngineCall(call, result string) {
	m.calls = append(m.calls, call+"/"+result)
}

func TestStageRetryCountsEachEngineCallByItsResult(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, f *retryFixture)
		want  string
	}{
		{name: "an accepted start", want: "start/applied", setup: func(t *testing.T, f *retryFixture) {
			f.claims()
			f.engine.EXPECT().Start(gomock.Any(), gomock.Any(), gomock.Any()).Return(portlc.Instance{ID: uuid.New()}, nil)
			f.store.EXPECT().RecordStartAccepted(gomock.Any(), f.stage.TenantID, f.stage.ID, gomock.Any(), gomock.Any()).Return(nil)
		}},
		{name: "a start that fails and is retried", want: "start/retry", setup: func(t *testing.T, f *retryFixture) {
			f.claims()
			f.engine.EXPECT().Start(gomock.Any(), gomock.Any(), gomock.Any()).Return(portlc.Instance{}, engineErr(portlc.EngineUnavailable, "UNAVAILABLE"))
			f.store.EXPECT().RecordAttemptFailed(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(1, nil)
		}},
		{name: "a start the engine refuses", want: "start/refused", setup: func(t *testing.T, f *retryFixture) {
			f.claims()
			f.engine.EXPECT().Start(gomock.Any(), gomock.Any(), gomock.Any()).Return(portlc.Instance{}, engineErr(portlc.EngineRefused, "ASSIGNEE_INELIGIBLE"))
			f.store.EXPECT().CancelStage(gomock.Any(), f.stage.TenantID, f.stage.ID, "in_progress").Return(nil)
			f.entries(t, lifecycle.EntryStageCancelled, lifecycle.EntryStartRefused, lifecycle.EntryFailureRecord)
			f.store.EXPECT().InsertTerminalFailure(gomock.Any(), gomock.Any()).Return(nil)
			f.out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(nil)
			f.store.EXPECT().RecordApplied(gomock.Any(), f.stage.TenantID, f.stage.ID, lifecycle.PostureCancelled).Return(nil)
		}},
		{name: "an applied pause", want: "pause/applied", setup: func(t *testing.T, f *retryFixture) {
			f.stage.Wanted = lifecycle.PosturePaused
			inst := f.withInstance(lifecycle.InstanceRunning)
			f.claims()
			f.engine.EXPECT().Pause(gomock.Any(), gomock.Any(), inst).Return(nil)
			f.store.EXPECT().RecordApplied(gomock.Any(), f.stage.TenantID, f.stage.ID, lifecycle.PosturePaused).Return(nil)
		}},
		{name: "an applied resume", want: "resume/applied", setup: func(t *testing.T, f *retryFixture) {
			f.stage.Wanted = lifecycle.PostureRunning
			inst := f.withInstance(lifecycle.InstancePaused)
			f.claims()
			f.engine.EXPECT().Resume(gomock.Any(), gomock.Any(), inst).Return(nil)
			f.store.EXPECT().RecordApplied(gomock.Any(), f.stage.TenantID, f.stage.ID, lifecycle.PostureRunning).Return(nil)
		}},
		{name: "an applied cancel", want: "cancel/applied", setup: func(t *testing.T, f *retryFixture) {
			f.stage.Wanted = lifecycle.PostureCancelled
			inst := f.withInstance(lifecycle.InstanceRunning)
			f.claims()
			f.engine.EXPECT().Cancel(gomock.Any(), gomock.Any(), inst).Return(nil)
			f.store.EXPECT().RecordApplied(gomock.Any(), f.stage.TenantID, f.stage.ID, lifecycle.PostureCancelled).Return(nil)
		}},
		{name: "a pause that fails and is retried", want: "pause/retry", setup: func(t *testing.T, f *retryFixture) {
			f.stage.Wanted = lifecycle.PosturePaused
			inst := f.withInstance(lifecycle.InstanceRunning)
			f.claims()
			f.engine.EXPECT().Pause(gomock.Any(), gomock.Any(), inst).Return(engineErr(portlc.EngineUnavailable, "UNAVAILABLE"))
			f.store.EXPECT().RecordAttemptFailed(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(1, nil)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newRetryFixture(t)
			m := &engineCallMetrics{}
			f.job.WithMetrics(m)
			tt.setup(t, f)

			f.run(t)

			assert.Equal(t, []string{tt.want}, m.calls)
		})
	}
}

func TestStageRetryEndedInstance(t *testing.T) {
	f := newRetryFixture(t)
	f.stage.Wanted = lifecycle.PosturePaused
	f.withInstance(lifecycle.InstanceCompleted)
	f.claims()
	f.store.EXPECT().RecordEnded(gomock.Any(), f.stage.TenantID, f.stage.ID).Return(nil)
	f.run(t)
}

func TestStageRetryMovesTheBaseDate(t *testing.T) {
	f := newRetryFixture(t)
	base, old := f.now.Add(48*time.Hour), f.now.Add(24*time.Hour)
	f.stage.BaseDate, f.stage.BaseDateApplied = &base, &old
	inst := f.withInstance(lifecycle.InstanceRunning)
	f.claims()
	f.engine.EXPECT().MoveBaseDate(gomock.Any(), f.stage.TenantID, inst, base).Return(nil)
	f.store.EXPECT().RecordBaseDateApplied(gomock.Any(), f.stage.TenantID, f.stage.ID, base).Return(nil)
	f.run(t)
}

func TestStageRetryFailedReadOfInstance(t *testing.T) {
	f := newRetryFixture(t)
	id := uuid.New()
	f.stage.InstanceID = &id
	f.stage.Wanted = lifecycle.PostureCancelled
	f.claims()
	f.engine.EXPECT().Instance(gomock.Any(), gomock.Any(), id).Return(portlc.Instance{}, engineErr(portlc.EngineUnavailable, ""))
	f.store.EXPECT().RecordAttemptFailed(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(1, nil)
	f.run(t)
}

func TestStageRetryFailedBaseDateMoveIsRecordedAsSuch(t *testing.T) {
	for _, posture := range []lifecycle.Posture{lifecycle.PostureRunning, lifecycle.PosturePaused} {
		f := newRetryFixture(t)
		base, old := f.now.Add(48*time.Hour), f.now.Add(24*time.Hour)
		f.stage.BaseDate, f.stage.BaseDateApplied = &base, &old
		id, applied := uuid.New(), posture
		f.stage.InstanceID, f.stage.Wanted, f.stage.Applied = &id, posture, &applied
		f.stage.Attempts = 23
		f.claims()
		f.engine.EXPECT().Instance(gomock.Any(), gomock.Any(), id).Return(portlc.Instance{}, engineErr(portlc.EngineUnavailable, "UNAVAILABLE"))
		f.store.EXPECT().RecordAttemptFailed(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(24, nil)
		f.store.EXPECT().InsertTerminalFailure(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, rec portlc.TerminalFailure) error {
			assert.Equal(t, OpStageBaseDate, rec.Operation, posture)
			return nil
		})
		f.entries(t, lifecycle.EntryFailureRecord)
		f.run(t)
	}
}

func TestStageRetryLogsAFailedStageAndGoesOn(t *testing.T) {
	f := newRetryFixture(t)
	f.claims()
	f.engine.EXPECT().Start(gomock.Any(), gomock.Any(), gomock.Any()).Return(portlc.Instance{ID: uuid.New()}, nil)
	f.store.EXPECT().RecordStartAccepted(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(assert.AnError)
	f.logger.EXPECT().Error("stage engine call failed", gomock.Any())
	f.run(t)
}

func TestStageRetryMissingStage(t *testing.T) {
	f := newRetryFixture(t)
	f.store.EXPECT().ClaimEngineCalls(gomock.Any(), gomock.Any(), gomock.Any()).Return([]portlc.StageRef{{StageID: uuid.New()}}, nil)
	f.store.EXPECT().EngineStage(gomock.Any(), gomock.Any(), gomock.Any()).Return(lifecycle.EngineStage{}, lifecycle.ErrNotFound)
	f.run(t)
}

func TestStageRetryReportsItsItemResults(t *testing.T) {
	zero := map[string]int{port.ItemSkipped: 0, port.ItemRetry: 0, port.ItemTerminal: 0}
	with := func(result string) map[string]int {
		return map[string]int{port.ItemSkipped: 0, port.ItemRetry: 0, port.ItemTerminal: 0, result: 1}
	}

	t.Run("an applied start is done", func(t *testing.T) {
		f := newRetryFixture(t)
		f.claims()
		f.engine.EXPECT().Start(gomock.Any(), gomock.Any(), gomock.Any()).Return(portlc.Instance{ID: uuid.New()}, nil)
		f.store.EXPECT().RecordStartAccepted(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		assert.Equal(t, zero, f.results(t))
	})
	t.Run("a Stage that is gone is skipped", func(t *testing.T) {
		f := newRetryFixture(t)
		f.store.EXPECT().ClaimEngineCalls(gomock.Any(), gomock.Any(), gomock.Any()).Return([]portlc.StageRef{{StageID: uuid.New()}}, nil)
		f.store.EXPECT().EngineStage(gomock.Any(), gomock.Any(), gomock.Any()).Return(lifecycle.EngineStage{}, lifecycle.ErrNotFound)
		assert.Equal(t, with(port.ItemSkipped), f.results(t))
	})
	t.Run("a failed attempt under its bound is retry", func(t *testing.T) {
		f := newRetryFixture(t)
		f.stage.Attempts = 2
		f.claims()
		f.engine.EXPECT().Start(gomock.Any(), gomock.Any(), gomock.Any()).Return(portlc.Instance{}, engineErr(portlc.EngineUnavailable, "UNAVAILABLE"))
		f.store.EXPECT().RecordAttemptFailed(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(3, nil)
		assert.Equal(t, with(port.ItemRetry), f.results(t))
	})
	t.Run("a result that could not be written is retry", func(t *testing.T) {
		f := newRetryFixture(t)
		f.claims()
		f.engine.EXPECT().Start(gomock.Any(), gomock.Any(), gomock.Any()).Return(portlc.Instance{ID: uuid.New()}, nil)
		f.store.EXPECT().RecordStartAccepted(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(assert.AnError)
		f.logger.EXPECT().Error("stage engine call failed", gomock.Any())
		assert.Equal(t, with(port.ItemRetry), f.results(t))
	})
	t.Run("a failure that used its bound is terminal", func(t *testing.T) {
		f := newRetryFixture(t)
		f.stage.Attempts = 23
		f.claims()
		f.engine.EXPECT().Start(gomock.Any(), gomock.Any(), gomock.Any()).Return(portlc.Instance{}, engineErr(portlc.EngineUnavailable, "UNAVAILABLE"))
		f.store.EXPECT().RecordAttemptFailed(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(24, nil)
		f.store.EXPECT().InsertTerminalFailure(gomock.Any(), gomock.Any()).Return(nil)
		f.entries(t, lifecycle.EntryFailureRecord)
		f.out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(nil)
		f.store.EXPECT().Park(gomock.Any(), f.stage.TenantID, f.stage.ID).Return(nil)
		assert.Equal(t, with(port.ItemTerminal), f.results(t))
	})
	t.Run("a refused start is terminal", func(t *testing.T) {
		f := newRetryFixture(t)
		f.claims()
		f.engine.EXPECT().Start(gomock.Any(), gomock.Any(), gomock.Any()).Return(portlc.Instance{}, engineErr(portlc.EngineRefused, "ASSIGNEE_INELIGIBLE"))
		f.store.EXPECT().CancelStage(gomock.Any(), f.stage.TenantID, f.stage.ID, "in_progress").Return(nil)
		f.entries(t, lifecycle.EntryStageCancelled, lifecycle.EntryStartRefused, lifecycle.EntryFailureRecord)
		f.store.EXPECT().InsertTerminalFailure(gomock.Any(), gomock.Any()).Return(nil)
		f.out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(nil)
		f.store.EXPECT().RecordApplied(gomock.Any(), f.stage.TenantID, f.stage.ID, lifecycle.PostureCancelled).Return(nil)
		assert.Equal(t, with(port.ItemTerminal), f.results(t))
	})
}

func TestStageRetrySettlesATendersStagesInline(t *testing.T) {
	f := newRetryFixture(t)
	f.stage.Wanted = lifecycle.PosturePaused
	inst := f.withInstance(lifecycle.InstanceRunning)
	f.store.EXPECT().ClaimTenderEngineCalls(gomock.Any(), f.stage.TenantID, f.stage.TenderID, 2*time.Minute).Return([]uuid.UUID{f.stage.ID}, nil)
	f.store.EXPECT().EngineStage(gomock.Any(), f.stage.TenantID, f.stage.ID).Return(f.stage, nil)
	f.store.EXPECT().LockEngineStage(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(f.stage, nil)
	const each, budget = 2 * time.Second, 40 * time.Second
	started := time.Now()
	f.engine.EXPECT().Pause(gomock.Any(), f.stage.TenantID, inst).DoAndReturn(func(ctx context.Context, _ uuid.UUID, _ portlc.Instance) error {
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		granted := deadline.Sub(started)
		assert.GreaterOrEqual(t, granted, each, "the call's deadline is set from its own timeout")
		assert.Less(t, granted, 10*each, "the call's deadline is its own timeout, not the whole budget")
		return nil
	})
	f.store.EXPECT().RecordApplied(gomock.Any(), f.stage.TenantID, f.stage.ID, lifecycle.PosturePaused).Return(nil)
	f.job.Settle(context.Background(), f.stage.TenantID, f.stage.TenderID, each, budget)
}

func TestStageRetrySettleLeavesFailuresToTheJob(t *testing.T) {
	f := newRetryFixture(t)
	f.store.EXPECT().ClaimTenderEngineCalls(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, assert.AnError)
	f.logger.EXPECT().Warn("inline engine calls skipped", gomock.Any())
	f.job.Settle(context.Background(), f.stage.TenantID, f.stage.TenderID, time.Second, time.Second)

	f.store.EXPECT().ClaimTenderEngineCalls(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return([]uuid.UUID{f.stage.ID}, nil)
	f.store.EXPECT().EngineStage(gomock.Any(), gomock.Any(), gomock.Any()).Return(lifecycle.EngineStage{}, assert.AnError)
	f.logger.EXPECT().Warn("inline engine call left to the job", gomock.Any())
	f.job.Settle(context.Background(), f.stage.TenantID, f.stage.TenderID, time.Second, time.Second)
}

func TestStageRetrySettle_ResumedStageNeedingNoResumeCall_RecordsItsPosture(t *testing.T) {
	paused := lifecycle.PosturePaused
	cases := []struct {
		name   string
		status lifecycle.InstanceStatus
		base   bool
		record func(f *retryFixture, inst portlc.Instance)
	}{
		{name: "the instance already runs", status: lifecycle.InstanceRunning, record: func(f *retryFixture, _ portlc.Instance) {
			f.store.EXPECT().RecordApplied(gomock.Any(), f.stage.TenantID, f.stage.ID, lifecycle.PostureRunning).Return(nil)
		}},
		{name: "the instance already ended", status: lifecycle.InstanceCompleted, record: func(f *retryFixture, _ portlc.Instance) {
			f.store.EXPECT().RecordEnded(gomock.Any(), f.stage.TenantID, f.stage.ID).Return(nil)
		}},
		{name: "the instance runs and only the base date moved while held", status: lifecycle.InstanceRunning, base: true, record: func(f *retryFixture, inst portlc.Instance) {
			f.engine.EXPECT().MoveBaseDate(gomock.Any(), f.stage.TenantID, inst, *f.stage.BaseDate).Return(nil)
			f.store.EXPECT().RecordBaseDateApplied(gomock.Any(), f.stage.TenantID, f.stage.ID, *f.stage.BaseDate).Return(nil)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRetryFixture(t)
			inst := f.withInstance(tc.status)
			f.stage.Applied = &paused
			if tc.base {
				running, moved := lifecycle.PostureRunning, f.now.Add(48*time.Hour)
				f.stage.Applied, f.stage.BaseDate = &running, &moved
			}
			f.store.EXPECT().ClaimTenderEngineCalls(gomock.Any(), f.stage.TenantID, f.stage.TenderID, 2*time.Minute).Return([]uuid.UUID{f.stage.ID}, nil)
			f.store.EXPECT().EngineStage(gomock.Any(), f.stage.TenantID, f.stage.ID).Return(f.stage, nil)
			f.store.EXPECT().LockEngineStage(gomock.Any(), f.stage.TenantID, f.stage.TenderID, f.stage.ID).Return(f.stage, nil)
			tc.record(f, inst)
			f.job.Settle(context.Background(), f.stage.TenantID, f.stage.TenderID, time.Minute, time.Minute)
		})
	}
}

func TestStageRetrySettle_NothingToDo_CallsNoEngineAndLogsNothing(t *testing.T) {
	cases := []struct {
		name  string
		claim func(f *retryFixture)
	}{
		{name: "the claimed Stage has no engine row", claim: func(f *retryFixture) {
			f.store.EXPECT().ClaimTenderEngineCalls(gomock.Any(), f.stage.TenantID, f.stage.TenderID, 2*time.Minute).Return([]uuid.UUID{f.stage.ID}, nil)
			f.store.EXPECT().EngineStage(gomock.Any(), f.stage.TenantID, f.stage.ID).Return(lifecycle.EngineStage{}, lifecycle.ErrNotFound)
		}},
		{name: "no Stage has an instance to claim", claim: func(f *retryFixture) {
			f.store.EXPECT().ClaimTenderEngineCalls(gomock.Any(), f.stage.TenantID, f.stage.TenderID, 2*time.Minute).Return(nil, nil)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRetryFixture(t)
			tc.claim(f)
			f.job.Settle(context.Background(), f.stage.TenantID, f.stage.TenderID, time.Minute, time.Minute)
		})
	}
}

func TestStageRetryRefusedStartOfAnEndedStageKeepsItsState(t *testing.T) {
	f := newRetryFixture(t)
	f.store.EXPECT().ClaimEngineCalls(gomock.Any(), 10, 2*time.Minute).
		Return([]portlc.StageRef{{TenantID: f.stage.TenantID, StageID: f.stage.ID}}, nil)
	f.store.EXPECT().EngineStage(gomock.Any(), f.stage.TenantID, f.stage.ID).Return(f.stage, nil)
	ended := f.stage
	ended.State, ended.Ended = "lapsed", true
	f.store.EXPECT().LockEngineStage(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(ended, nil)
	f.engine.EXPECT().Start(gomock.Any(), gomock.Any(), gomock.Any()).Return(portlc.Instance{}, engineErr(portlc.EngineRefused, "VERSION_NOT_PUBLISHED"))
	f.store.EXPECT().CancelStage(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
	f.entries(t, lifecycle.EntryStartRefused, lifecycle.EntryFailureRecord)
	f.store.EXPECT().InsertTerminalFailure(gomock.Any(), gomock.Any()).Return(nil)
	f.out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(nil)
	f.store.EXPECT().RecordApplied(gomock.Any(), f.stage.TenantID, f.stage.ID, lifecycle.PostureCancelled).Return(nil)
	f.run(t)
}

func TestStageRetryReportsABacklogForAFullBatch(t *testing.T) {
	f := newRetryFixture(t)
	f.job.cfg.Batch = 1
	f.logger.EXPECT().Error(gomock.Any(), gomock.Any()).AnyTimes()
	raised := 0
	ctx := port.WithBacklog(context.Background(), func() { raised++ })
	ref := portlc.StageRef{TenantID: f.stage.TenantID, StageID: f.stage.ID}
	f.store.EXPECT().EngineStage(gomock.Any(), f.stage.TenantID, f.stage.ID).Return(lifecycle.EngineStage{}, assert.AnError).AnyTimes()

	f.store.EXPECT().ClaimEngineCalls(gomock.Any(), 1, 2*time.Minute).Return([]portlc.StageRef{ref}, nil)
	n, err := f.job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, 1, raised, "a claim that returned its whole batch may leave due Stages")

	f.store.EXPECT().ClaimEngineCalls(gomock.Any(), 1, 2*time.Minute).Return(nil, nil)
	_, err = f.job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, raised, "a short claim leaves none")
}
