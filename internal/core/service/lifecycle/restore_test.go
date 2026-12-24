package lifecycle

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svcevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/evidence"
)

type restoreRig struct {
	job    *Restore
	store  *lifecyclemocks.MockRestoreStore
	engine *lifecyclemocks.MockWorkflowEngine
	stages *lifecyclemocks.MockEngineStore
	log    *mocks.MockEvidenceLog
	point  time.Time
	tenant uuid.UUID
}

func newRestoreRig(t *testing.T, batch int) *restoreRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	logger := mocks.NewMockLogger(ctrl)
	logger.EXPECT().Info(gomock.Any(), gomock.Any()).AnyTimes()
	logger.EXPECT().Error(gomock.Any(), gomock.Any()).AnyTimes()
	r := &restoreRig{
		store: lifecyclemocks.NewMockRestoreStore(ctrl), engine: lifecyclemocks.NewMockWorkflowEngine(ctrl),
		stages: lifecyclemocks.NewMockEngineStore(ctrl), log: mocks.NewMockEvidenceLog(ctrl),
		point: time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC), tenant: uuid.New(),
	}
	r.job = NewRestore(tx, r.store, r.stages, r.engine, r.log, logger, batch)
	return r
}

// claims expects the claim to name the tenant on its first page and no one on the next.
func (r *restoreRig) claims(tenants ...uuid.UUID) {
	r.store.EXPECT().ClaimRestoreTenants(gomock.Any(), nil, gomock.Any()).Return(tenants, nil)
}

// noEngineGaps expects the engine to list no live instance of the tenant.
func (r *restoreRig) noEngineGaps() {
	r.engine.EXPECT().ListLiveInstances(gomock.Any(), r.tenant).Return(nil, nil)
}

func TestRestoreDefaultsItsBatch(t *testing.T) {
	r := newRestoreRig(t, 0)
	assert.Equal(t, restoreBatchSize, r.job.batch)
}

func TestRestoreRunStopsWhenTheClaimFails(t *testing.T) {
	r := newRestoreRig(t, 5)
	down := errors.New("database down")
	r.store.EXPECT().ClaimRestoreTenants(gomock.Any(), nil, 5).Return(nil, down)
	reports, err := r.job.RunOnce(context.Background(), r.point)
	assert.ErrorIs(t, err, down)
	assert.Empty(t, reports)
}

func TestRestoreRunPagesTheTenantsAndLeavesAFailedOneForAnotherRun(t *testing.T) {
	r := newRestoreRig(t, 1)
	failing, fine := uuid.New(), uuid.New()
	r.store.EXPECT().ClaimRestoreTenants(gomock.Any(), nil, 1).Return([]uuid.UUID{failing}, nil)
	r.store.EXPECT().ClaimRestoreTenants(gomock.Any(), &failing, 1).Return([]uuid.UUID{fine}, nil)
	r.store.EXPECT().ClaimRestoreTenants(gomock.Any(), &fine, 1).Return(nil, nil)
	r.store.EXPECT().LiveInstances(gomock.Any(), failing).Return(nil, errors.New("database down"))
	r.store.EXPECT().LiveInstances(gomock.Any(), fine).Return(nil, nil)
	r.engine.EXPECT().ListLiveInstances(gomock.Any(), fine).Return(nil, nil)
	r.store.EXPECT().RestoreAppliedRecorded(gomock.Any(), fine, gomock.Any()).Return(true, nil)

	reports, err := r.job.RunOnce(context.Background(), r.point)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "1 tenants left for another run")
	require.Len(t, reports, 2, "every claimed tenant is reported, the failed one with what it had done")
	assert.Equal(t, failing, reports[0].TenantID)
	assert.Equal(t, fine, reports[1].TenantID)
	assert.False(t, reports[1].RestoreApplied, "a tenant whose RestoreApplied entry exists is left as it is")
}

func TestRestoreReadsInstancesAndRecordsWhatTheEngineSays(t *testing.T) {
	r := newRestoreRig(t, 5)
	finished, unreadable := portlc.LiveInstance{StageID: uuid.New(), InstanceID: uuid.New()}, portlc.LiveInstance{StageID: uuid.New(), InstanceID: uuid.New()}
	r.claims(r.tenant)
	r.store.EXPECT().ClaimRestoreTenants(gomock.Any(), &r.tenant, 5).Return(nil, nil).AnyTimes()
	r.noEngineGaps()
	r.store.EXPECT().LiveInstances(gomock.Any(), r.tenant).Return([]portlc.LiveInstance{finished, unreadable}, nil)
	r.engine.EXPECT().Instance(gomock.Any(), r.tenant, finished.InstanceID).Return(portlc.Instance{Status: lifecycle.InstanceCompleted}, nil)
	r.engine.EXPECT().Instance(gomock.Any(), r.tenant, unreadable.InstanceID).Return(portlc.Instance{}, errors.New("engine down"))
	r.stages.EXPECT().RecordEnded(gomock.Any(), r.tenant, finished.StageID).Return(nil)
	r.store.EXPECT().RestoreAppliedRecorded(gomock.Any(), r.tenant, gomock.Any()).Return(false, nil)
	r.store.EXPECT().SupersededAnchors(gomock.Any(), r.tenant, r.point).Return([]string{"serial-1"}, nil)
	r.log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		assert.Equal(t, lifecycle.EntryRestoreApplied, d.EntryType)
		return evidence.Entry{Draft: d}, nil
	})
	r.store.EXPECT().RequestCopyResync(gomock.Any(), r.tenant).Return(true, nil)

	reports, err := r.job.RunOnce(context.Background(), r.point)
	require.NoError(t, err)
	require.Len(t, reports, 1)
	got := reports[0]
	assert.Equal(t, 2, got.InstancesChecked)
	assert.Equal(t, 1, got.InstancesEnded)
	assert.Equal(t, 1, got.InstancesUnreadable)
	assert.Equal(t, []uuid.UUID{unreadable.StageID}, got.UnreadableStages, "an instance the engine does not answer for is listed and left")
	assert.True(t, got.RestoreApplied)
	assert.True(t, got.CopyResyncRequested)
	assert.Equal(t, 1, got.SupersededAnchors)
}

func TestRestoreOfATenantStopsAtTheFirstStoreFailure(t *testing.T) {
	down := errors.New("database down")
	instance := portlc.LiveInstance{StageID: uuid.New(), InstanceID: uuid.New()}
	steps := []struct {
		name  string
		setup func(r *restoreRig)
	}{
		{"the status of a running instance cannot be recorded", func(r *restoreRig) {
			r.store.EXPECT().LiveInstances(gomock.Any(), r.tenant).Return([]portlc.LiveInstance{instance}, nil)
			r.engine.EXPECT().Instance(gomock.Any(), r.tenant, instance.InstanceID).Return(portlc.Instance{Status: lifecycle.InstancePaused}, nil)
			r.stages.EXPECT().SetStatus(gomock.Any(), r.tenant, instance.StageID, gomock.Any(), gomock.Any()).Return(down)
		}},
		{"the RestoreApplied entry cannot be looked up", func(r *restoreRig) {
			r.store.EXPECT().LiveInstances(gomock.Any(), r.tenant).Return(nil, nil)
			r.store.EXPECT().RestoreAppliedRecorded(gomock.Any(), r.tenant, gomock.Any()).Return(false, down)
		}},
		{"the superseded anchors cannot be listed", func(r *restoreRig) {
			r.store.EXPECT().LiveInstances(gomock.Any(), r.tenant).Return(nil, nil)
			r.store.EXPECT().RestoreAppliedRecorded(gomock.Any(), r.tenant, gomock.Any()).Return(false, nil)
			r.store.EXPECT().SupersededAnchors(gomock.Any(), r.tenant, r.point).Return(nil, down)
		}},
		{"the entry cannot be appended", func(r *restoreRig) {
			r.store.EXPECT().LiveInstances(gomock.Any(), r.tenant).Return(nil, nil)
			r.store.EXPECT().RestoreAppliedRecorded(gomock.Any(), r.tenant, gomock.Any()).Return(false, nil)
			r.store.EXPECT().SupersededAnchors(gomock.Any(), r.tenant, r.point).Return(nil, nil)
			r.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, down)
		}},
		{"the copy resync cannot be requested", func(r *restoreRig) {
			r.store.EXPECT().LiveInstances(gomock.Any(), r.tenant).Return(nil, nil)
			r.store.EXPECT().RestoreAppliedRecorded(gomock.Any(), r.tenant, gomock.Any()).Return(false, nil)
			r.store.EXPECT().SupersededAnchors(gomock.Any(), r.tenant, r.point).Return(nil, nil)
			r.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, nil)
			r.store.EXPECT().RequestCopyResync(gomock.Any(), r.tenant).Return(false, down)
		}},
	}
	for _, s := range steps {
		t.Run(s.name, func(t *testing.T) {
			r := newRestoreRig(t, 5)
			r.claims(r.tenant)
			r.store.EXPECT().ClaimRestoreTenants(gomock.Any(), &r.tenant, 5).Return(nil, nil).AnyTimes()
			s.setup(r)
			r.engine.EXPECT().ListLiveInstances(gomock.Any(), r.tenant).Return(nil, nil).MaxTimes(1)
			reports, err := r.job.RunOnce(context.Background(), r.point)
			require.Error(t, err, "a tenant that fails is left for another run and the run says so")
			require.Len(t, reports, 1)
			assert.False(t, reports[0].RestoreApplied, "nothing is reported as applied")
		})
	}
}

// chainsOf is a ChainVerifier that answers each tenant a fixed report and records the order of its calls.
type chainsOf struct {
	report svcevidence.Report
	err    error
	calls  *[]string
}

func (c chainsOf) Tenant(context.Context, uuid.UUID) (svcevidence.Report, error) {
	*c.calls = append(*c.calls, "chains")
	return c.report, c.err
}

// repaired expects a tenant whose RestoreApplied entry is already recorded and that has no live instance, so a run
// reaches only the steps after the repairs.
func (r *restoreRig) repaired() {
	r.reconciled()
	r.noEngineGaps()
}

// reconciled is repaired without the engine's listing, which a test sets.
func (r *restoreRig) reconciled() {
	r.claims(r.tenant)
	r.store.EXPECT().ClaimRestoreTenants(gomock.Any(), &r.tenant, gomock.Any()).Return(nil, nil).AnyTimes()
	r.store.EXPECT().LiveInstances(gomock.Any(), r.tenant).Return(nil, nil)
	r.store.EXPECT().RestoreAppliedRecorded(gomock.Any(), r.tenant, gomock.Any()).Return(true, nil)
}

func nodeKey(s string) *string { return &s }

// engineInstance is a live instance as the engine's list returns it.
func engineInstance(businessKey string, nodes ...string) portlc.Instance {
	return portlc.Instance{
		ID: uuid.New(), SubjectID: uuid.NewString(), BusinessKey: businessKey, Status: lifecycle.InstanceRunning, LiveNodes: nodes,
	}
}

// underWay is a Deliverable of the Stage with the nodes Eng/Prep, Eng/Review and Eng/Approve.
func underWay(stage uuid.UUID, state string) portlc.DeliverableStep {
	return portlc.DeliverableStep{
		DeliverableID: uuid.New(), StageID: stage, State: state,
		Prepare: nodeKey("Eng/Prep"), Review: nodeKey("Eng/Review"), Approve: nodeKey("Eng/Approve"),
	}
}

func TestRestoreListsInstancesWithNoStageAndDeliverablesBehindTheirStep(t *testing.T) {
	r := newRestoreRig(t, 5)
	r.reconciled()
	behindStage, alignedStage, noNodeStage, goneStage := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	behind, aligned, noNode := engineInstance(behindStage.String(), "Eng/Review"), engineInstance(alignedStage.String(), "Eng/Review"),
		engineInstance(noNodeStage.String(), "Other")
	gone, notAKey := engineInstance(goneStage.String(), "Eng/Review"), engineInstance("manual-run")
	r.engine.EXPECT().ListLiveInstances(gomock.Any(), r.tenant).Return([]portlc.Instance{behind, aligned, noNode, gone, notAKey}, nil)
	r.store.EXPECT().StagesAmong(gomock.Any(), r.tenant, []uuid.UUID{behindStage, alignedStage, noNodeStage, goneStage}).
		Return([]uuid.UUID{alignedStage, noNodeStage, behindStage}, nil)
	lagging := underWay(behindStage, "in_preparation")
	r.store.EXPECT().OpenDeliverablesOfStages(gomock.Any(), r.tenant, []uuid.UUID{behindStage, alignedStage, noNodeStage}).Return([]portlc.DeliverableStep{
		lagging, underWay(behindStage, "awaiting_approval"), underWay(alignedStage, "in_review"), underWay(noNodeStage, "in_preparation"),
	}, nil)

	reports, err := r.job.RunOnce(context.Background(), r.point)
	require.NoError(t, err)
	require.Len(t, reports, 1)
	got := reports[0]
	assert.Equal(t, 5, got.EngineInstances)
	assert.Equal(t, 2, got.StrayInstances, "an instance whose key names no Stage, or no Stage at all, is listed")
	assert.Equal(t, []StrayInstance{
		{InstanceID: gone.ID, SubjectID: gone.SubjectID, BusinessKey: gone.BusinessKey, Status: lifecycle.InstanceRunning},
		{InstanceID: notAKey.ID, SubjectID: notAKey.SubjectID, BusinessKey: "manual-run", Status: lifecycle.InstanceRunning},
	}, got.StrayListed, "in the order the engine listed them")
	assert.Equal(t, 1, got.DeliverablesBehind, "only a Deliverable in an earlier state than its instance's step is listed")
	assert.Equal(t, []BehindDeliverable{{
		DeliverableID: lagging.DeliverableID, StageID: behindStage, InstanceID: behind.ID,
		State: authoring.DeliverableInPreparation, EngineState: authoring.DeliverableInReview,
	}}, got.BehindListed)
	for _, line := range got.NotCovered {
		assert.NotContains(t, line, "engine instances", "the engine rows are covered")
	}
}

func TestRestoreCapsTheInstancesAndDeliverablesItNames(t *testing.T) {
	const total = engineListed + 10
	r := newRestoreRig(t, 5)
	r.reconciled()
	strays := make([]portlc.Instance, 0, total)
	for range total {
		strays = append(strays, engineInstance("manual"))
	}
	stages := make([]uuid.UUID, 0, total)
	var instances []portlc.Instance
	var steps []portlc.DeliverableStep
	for range total {
		stage := uuid.New()
		stages = append(stages, stage)
		instances = append(instances, engineInstance(stage.String(), "Eng/Approve"))
		steps = append(steps, underWay(stage, "in_review"))
	}
	r.engine.EXPECT().ListLiveInstances(gomock.Any(), r.tenant).Return(append(strays, instances...), nil)
	r.store.EXPECT().StagesAmong(gomock.Any(), r.tenant, stages).Return(stages, nil)
	r.store.EXPECT().OpenDeliverablesOfStages(gomock.Any(), r.tenant, stages).Return(steps, nil)

	reports, err := r.job.RunOnce(context.Background(), r.point)
	require.NoError(t, err)
	got := reports[0]
	assert.Equal(t, total, got.StrayInstances, "the count is complete")
	require.Len(t, got.StrayListed, engineListed)
	assert.Equal(t, strays[0].ID, got.StrayListed[0].InstanceID)
	assert.Equal(t, strays[engineListed-1].ID, got.StrayListed[engineListed-1].InstanceID, "the first instances are named")
	assert.Equal(t, total, got.DeliverablesBehind)
	require.Len(t, got.BehindListed, engineListed)
	assert.Equal(t, steps[0].DeliverableID, got.BehindListed[0].DeliverableID)
}

func TestRestoreLooksUpStagesInBatches(t *testing.T) {
	r := newRestoreRig(t, 5)
	r.reconciled()
	total := 2*stageLookupBatch + 1
	var instances []portlc.Instance
	for range total {
		instances = append(instances, engineInstance(uuid.NewString(), "Eng/Review"))
	}
	r.engine.EXPECT().ListLiveInstances(gomock.Any(), r.tenant).Return(instances, nil)
	var stageCalls, deliverableCalls []int
	r.store.EXPECT().StagesAmong(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, ids []uuid.UUID) ([]uuid.UUID, error) {
			stageCalls = append(stageCalls, len(ids))
			return ids, nil
		}).Times(3)
	r.store.EXPECT().OpenDeliverablesOfStages(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, ids []uuid.UUID) ([]portlc.DeliverableStep, error) {
			deliverableCalls = append(deliverableCalls, len(ids))
			return nil, nil
		}).Times(3)

	reports, err := r.job.RunOnce(context.Background(), r.point)
	require.NoError(t, err)
	assert.Zero(t, reports[0].StrayInstances)
	assert.Equal(t, []int{stageLookupBatch, stageLookupBatch, 1}, stageCalls)
	assert.Equal(t, []int{stageLookupBatch, stageLookupBatch, 1}, deliverableCalls)
}

func TestRestoreReportsAnUnreadableEngineAndStillAppendsRestoreApplied(t *testing.T) {
	r := newRestoreRig(t, 5)
	r.claims(r.tenant)
	r.store.EXPECT().ClaimRestoreTenants(gomock.Any(), &r.tenant, 5).Return(nil, nil).AnyTimes()
	r.store.EXPECT().LiveInstances(gomock.Any(), r.tenant).Return(nil, nil)
	r.engine.EXPECT().ListLiveInstances(gomock.Any(), r.tenant).Return(nil,
		&portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "TOO_MANY_INSTANCES"})
	r.store.EXPECT().RestoreAppliedRecorded(gomock.Any(), r.tenant, gomock.Any()).Return(false, nil)
	r.store.EXPECT().SupersededAnchors(gomock.Any(), r.tenant, r.point).Return(nil, nil)
	r.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, nil)
	r.store.EXPECT().RequestCopyResync(gomock.Any(), r.tenant).Return(true, nil)

	reports, err := r.job.RunOnce(context.Background(), r.point)
	require.NoError(t, err, "a failed engine read is a finding, not a failure of the run")
	require.Len(t, reports, 1)
	got := reports[0]
	assert.True(t, got.EngineUnreadable)
	assert.Contains(t, got.EngineUnreadableReason, "TOO_MANY_INSTANCES")
	assert.True(t, got.RestoreApplied, "the evidence step ran")
	assert.True(t, got.CopyResyncRequested, "the recovery step ran")
	assert.Zero(t, got.EngineInstances+got.StrayInstances+got.DeliverablesBehind)
}

func TestRestoreLeavesATenantWhoseStageReadsFail(t *testing.T) {
	down := errors.New("engine down")
	stage := uuid.New()
	live := []portlc.Instance{engineInstance(stage.String(), "Eng/Review")}
	steps := []struct {
		name  string
		setup func(r *restoreRig)
	}{
		{"the Stages cannot be looked up", func(r *restoreRig) {
			r.engine.EXPECT().ListLiveInstances(gomock.Any(), r.tenant).Return(live, nil)
			r.store.EXPECT().StagesAmong(gomock.Any(), r.tenant, []uuid.UUID{stage}).Return(nil, down)
		}},
		{"the Deliverables cannot be read", func(r *restoreRig) {
			r.engine.EXPECT().ListLiveInstances(gomock.Any(), r.tenant).Return(live, nil)
			r.store.EXPECT().StagesAmong(gomock.Any(), r.tenant, []uuid.UUID{stage}).Return([]uuid.UUID{stage}, nil)
			r.store.EXPECT().OpenDeliverablesOfStages(gomock.Any(), r.tenant, []uuid.UUID{stage}).Return(nil, down)
		}},
	}
	for _, s := range steps {
		t.Run(s.name, func(t *testing.T) {
			r := newRestoreRig(t, 5)
			r.claims(r.tenant)
			r.store.EXPECT().ClaimRestoreTenants(gomock.Any(), &r.tenant, 5).Return(nil, nil).AnyTimes()
			r.store.EXPECT().LiveInstances(gomock.Any(), r.tenant).Return(nil, nil)
			s.setup(r)
			reports, err := r.job.RunOnce(context.Background(), r.point)
			require.Error(t, err, "the tenant is left for another run, with nothing appended")
			require.Len(t, reports, 1)
			assert.False(t, reports[0].RestoreApplied)
		})
	}
}

func TestRestoreRecomputesTheChainsAfterTheSealedRepairsAndReportsBrokenOnes(t *testing.T) {
	r := newRestoreRig(t, 5)
	r.repaired()
	var order []string
	sealed := lifecyclemocks.NewMockSealedRecoverer(gomock.NewController(t))
	sealed.EXPECT().RecoverSealed(gomock.Any(), r.tenant, r.point).DoAndReturn(func(context.Context, uuid.UUID, time.Time) (portlc.SealedRecovery, error) {
		order = append(order, "sealed")
		return portlc.SealedRecovery{Recreated: 1, NotRecreated: 2, Listed: []portlc.UnrecreatedObject{{Key: "tenants/t/artifacts/a/sealed.pdf", Reason: "no deliverable"}}}, nil
	})
	r.job.WithSealed(sealed).WithChains(chainsOf{report: svcevidence.Report{Chains: 4, Broken: 1}, calls: &order})

	reports, err := r.job.RunOnce(context.Background(), r.point)
	require.NoError(t, err)
	require.Len(t, reports, 1)
	got := reports[0]
	assert.Equal(t, []string{"sealed", "chains"}, order, "the chains are recomputed after the rows the run recreated")
	assert.Equal(t, 4, got.ChainsVerified)
	assert.Equal(t, 1, got.ChainsBroken, "a broken chain is in the report")
	assert.Equal(t, 1, got.SealedRecreated)
	assert.Equal(t, 2, got.SealedNotRecreated)
	assert.Equal(t, []portlc.UnrecreatedObject{{Key: "tenants/t/artifacts/a/sealed.pdf", Reason: "no deliverable"}}, got.SealedListed)
}

// §20.6 rows Scan states and blocked files under object lock.
func TestRestoreRecoversScanStatesBeforeTheChainsAreRecomputed(t *testing.T) {
	r := newRestoreRig(t, 5)
	r.repaired()
	var order []string
	found := portlc.ScanRecovery{Asked: 1, Restored: 2, Unproven: 3, Missing: 4, Listed: []portlc.UnrecreatedObject{{Key: "k", Reason: "object_missing"}},
		Blocked: 1, BlockedList: []portlc.UnrecreatedObject{{Key: "sealed/a", Reason: "blocked_file_under_object_lock"}}}
	scans := lifecyclemocks.NewMockScanRecoverer(gomock.NewController(t))
	scans.EXPECT().RecoverScans(gomock.Any(), r.tenant).DoAndReturn(func(context.Context, uuid.UUID) (portlc.ScanRecovery, error) {
		order = append(order, "scans")
		return found, nil
	})
	r.job.WithScans(scans).WithChains(chainsOf{calls: &order})

	reports, err := r.job.RunOnce(context.Background(), r.point)
	require.NoError(t, err)
	require.Len(t, reports, 1)
	assert.Equal(t, []string{"scans", "chains"}, order, "the chains are recomputed after what the recovery appended")
	assert.Equal(t, found, reports[0].Scans)
}

func TestRestoreFailsATenantWhoseScanStatesCannotBeRecovered(t *testing.T) {
	r := newRestoreRig(t, 5)
	r.repaired()
	scans := lifecyclemocks.NewMockScanRecoverer(gomock.NewController(t))
	scans.EXPECT().RecoverScans(gomock.Any(), r.tenant).Return(portlc.ScanRecovery{}, errors.New("object store down"))
	var calls []string
	r.job.WithScans(scans).WithChains(chainsOf{calls: &calls})

	reports, err := r.job.RunOnce(context.Background(), r.point)

	require.Error(t, err, "the tenant is left for another run")
	require.Len(t, reports, 1)
	assert.Empty(t, calls)
}

func TestRestoreFailsATenantWhoseSealedOrChainStepFails(t *testing.T) {
	down := errors.New("object store down")
	t.Run("the sealed objects cannot be reconciled", func(t *testing.T) {
		r := newRestoreRig(t, 5)
		r.repaired()
		sealed := lifecyclemocks.NewMockSealedRecoverer(gomock.NewController(t))
		sealed.EXPECT().RecoverSealed(gomock.Any(), r.tenant, r.point).Return(portlc.SealedRecovery{}, down)
		var calls []string
		r.job.WithSealed(sealed).WithChains(chainsOf{calls: &calls})
		reports, err := r.job.RunOnce(context.Background(), r.point)
		require.Error(t, err, "the tenant is left for another run")
		require.Len(t, reports, 1)
		assert.Empty(t, calls, "the chains are not recomputed over rows that were not recreated")
	})
	t.Run("the chains cannot be recomputed", func(t *testing.T) {
		r := newRestoreRig(t, 5)
		r.repaired()
		var calls []string
		r.job.WithChains(chainsOf{report: svcevidence.Report{Chains: 1}, err: down, calls: &calls})
		reports, err := r.job.RunOnce(context.Background(), r.point)
		require.Error(t, err)
		require.Len(t, reports, 1)
		assert.Equal(t, 1, reports[0].ChainsVerified, "what the run did verify is reported")
	})
}

func TestRestoreWithoutTheOptionalStepsReportsTheRest(t *testing.T) {
	r := newRestoreRig(t, 5)
	r.repaired()
	reports, err := r.job.RunOnce(context.Background(), r.point)
	require.NoError(t, err)
	assert.Zero(t, reports[0].ChainsVerified+reports[0].SealedRecreated)
}

func TestRestoreRunKeepsTheReportsOfEarlierPagesWhenAClaimFails(t *testing.T) {
	r := newRestoreRig(t, 1)
	down := errors.New("database down")
	r.claims(r.tenant)
	r.store.EXPECT().ClaimRestoreTenants(gomock.Any(), &r.tenant, 1).Return(nil, down)
	r.store.EXPECT().LiveInstances(gomock.Any(), r.tenant).Return(nil, nil)
	r.store.EXPECT().RestoreAppliedRecorded(gomock.Any(), r.tenant, gomock.Any()).Return(true, nil)
	r.noEngineGaps()

	reports, err := r.job.RunOnce(context.Background(), r.point)

	require.ErrorIs(t, err, down)
	require.Len(t, reports, 1)
	assert.Equal(t, r.tenant, reports[0].TenantID)
}

func TestRestoreNamesAtMostSoManyUnreadableStages(t *testing.T) {
	r := newRestoreRig(t, 5)
	r.claims(r.tenant)
	r.store.EXPECT().ClaimRestoreTenants(gomock.Any(), &r.tenant, 5).Return(nil, nil).AnyTimes()
	live := make([]portlc.LiveInstance, unreadableListed+3)
	for i := range live {
		live[i] = portlc.LiveInstance{StageID: uuid.New(), InstanceID: uuid.New()}
	}
	r.store.EXPECT().LiveInstances(gomock.Any(), r.tenant).Return(live, nil)
	r.engine.EXPECT().Instance(gomock.Any(), r.tenant, gomock.Any()).Return(portlc.Instance{}, errors.New("engine down")).Times(len(live))
	r.store.EXPECT().RestoreAppliedRecorded(gomock.Any(), r.tenant, gomock.Any()).Return(true, nil)
	r.noEngineGaps()

	reports, err := r.job.RunOnce(context.Background(), r.point)

	require.NoError(t, err)
	assert.Equal(t, len(live), reports[0].InstancesUnreadable, "every instance is still read")
	assert.Len(t, reports[0].UnreadableStages, unreadableListed)
}
