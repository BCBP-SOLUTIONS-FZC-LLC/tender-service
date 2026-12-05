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
	r.store.EXPECT().ClaimRestoreTenants(gomock.Any(), r.point, nil, gomock.Any()).Return(tenants, nil)
}

func TestRestoreDefaultsItsBatch(t *testing.T) {
	r := newRestoreRig(t, 0)
	assert.Equal(t, restoreBatchSize, r.job.batch)
}

func TestRestoreRunStopsWhenTheClaimFails(t *testing.T) {
	r := newRestoreRig(t, 5)
	down := errors.New("database down")
	r.store.EXPECT().ClaimRestoreTenants(gomock.Any(), r.point, nil, 5).Return(nil, down)
	reports, err := r.job.RunOnce(context.Background(), r.point)
	assert.ErrorIs(t, err, down)
	assert.Empty(t, reports)
}

func TestRestoreRunPagesTheTenantsAndLeavesAFailedOneForAnotherRun(t *testing.T) {
	r := newRestoreRig(t, 1)
	failing, fine := uuid.New(), uuid.New()
	r.store.EXPECT().ClaimRestoreTenants(gomock.Any(), r.point, nil, 1).Return([]uuid.UUID{failing}, nil)
	r.store.EXPECT().ClaimRestoreTenants(gomock.Any(), r.point, &failing, 1).Return([]uuid.UUID{fine}, nil)
	r.store.EXPECT().ClaimRestoreTenants(gomock.Any(), r.point, &fine, 1).Return(nil, nil)
	r.store.EXPECT().LiveInstances(gomock.Any(), failing).Return(nil, errors.New("database down"))
	r.store.EXPECT().LiveInstances(gomock.Any(), fine).Return(nil, nil)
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
	r.store.EXPECT().ClaimRestoreTenants(gomock.Any(), r.point, &r.tenant, 5).Return(nil, nil).AnyTimes()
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
			r.store.EXPECT().ClaimRestoreTenants(gomock.Any(), r.point, &r.tenant, 5).Return(nil, nil).AnyTimes()
			s.setup(r)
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
	r.claims(r.tenant)
	r.store.EXPECT().ClaimRestoreTenants(gomock.Any(), r.point, &r.tenant, gomock.Any()).Return(nil, nil).AnyTimes()
	r.store.EXPECT().LiveInstances(gomock.Any(), r.tenant).Return(nil, nil)
	r.store.EXPECT().RestoreAppliedRecorded(gomock.Any(), r.tenant, gomock.Any()).Return(true, nil)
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

func TestRestoreFailsATenantWhoseSealedOrChainStepFails(t *testing.T) {
	down := errors.New("object store down")
	t.Run("the sealed objects cannot be reconciled", func(t *testing.T) {
		r := newRestoreRig(t, 5)
		r.repaired()
		sealed := lifecyclemocks.NewMockSealedRecoverer(gomock.NewController(t))
		sealed.EXPECT().RecoverSealed(gomock.Any(), r.tenant, r.point).Return(portlc.SealedRecovery{}, down)
		r.job.WithSealed(sealed)
		reports, err := r.job.RunOnce(context.Background(), r.point)
		require.Error(t, err, "the tenant is left for another run")
		require.Len(t, reports, 1)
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
