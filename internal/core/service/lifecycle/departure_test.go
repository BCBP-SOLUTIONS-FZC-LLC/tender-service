package lifecycle

import (
	"context"
	"errors"
	"slices"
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

type djBuilder struct {
	parts []lifecycle.ExportPart
	err   error
	calls int
}

func (b *djBuilder) Build(context.Context, uuid.UUID, uuid.UUID) ([]lifecycle.ExportPart, string, error) {
	b.calls++
	return b.parts, "manifest-sha", b.err
}

type djRig struct {
	job      *Departure
	store    *lifecyclemocks.MockDepartureStore
	destr    *lifecyclemocks.MockDestructionStore
	contacts *lifecyclemocks.MockOwnerContacts
	crypto   *mocks.MockEncrypter
	keys     *lifecyclemocks.MockErasureKeys
	cache    *mocks.MockTenantCache
	objects  *mocks.MockTenantObjects
	replica  *mocks.MockTenantObjects
	builder  *djBuilder
	deleters []*lifecyclemocks.MockTenantDeleter
	tenant   uuid.UUID
	calls    []string
	events   []port.Event
	entries  []evidence.Draft
	steps    []int
	pending  int
	failAt   string
	tt       *testing.T
}

// call records a step and fails it when the rig is told to.
func (r *djRig) call(name string) error {
	r.calls = append(r.calls, name)
	if r.failAt == name {
		return errors.New(name + " failed")
	}
	return nil
}

func newDJRig(t *testing.T) *djRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	r := &djRig{
		store: lifecyclemocks.NewMockDepartureStore(ctrl), destr: lifecyclemocks.NewMockDestructionStore(ctrl), contacts: lifecyclemocks.NewMockOwnerContacts(ctrl),
		crypto: mocks.NewMockEncrypter(ctrl), keys: lifecyclemocks.NewMockErasureKeys(ctrl), cache: mocks.NewMockTenantCache(ctrl),
		objects: mocks.NewMockTenantObjects(ctrl), replica: mocks.NewMockTenantObjects(ctrl), builder: &djBuilder{}, tenant: uuid.New(), tt: t,
	}
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error {
		return fn(ctx)
	}).AnyTimes()
	log := mocks.NewMockEvidenceLog(ctrl)
	log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		r.entries = append(r.entries, d)
		return evidence.Entry{Draft: d}, nil
	}).AnyTimes()
	outbox := mocks.NewMockOutbox(ctrl)
	outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, ev ...port.Event) error {
		r.events = append(r.events, ev...)
		for _, e := range ev {
			r.calls = append(r.calls, "enqueue "+e.Type)
		}
		return nil
	}).AnyTimes()
	logger, _ := recordingLog(ctrl)
	metrics := lifecyclemocks.NewMockDepartureMetrics(ctrl)
	metrics.EXPECT().DepartureStepAge(gomock.Any(), gomock.Any()).AnyTimes()
	r.store.EXPECT().WorkAges(gomock.Any()).Return(map[string]time.Duration{}, nil).AnyTimes()
	r.keys.EXPECT().KeyName(r.tenant).Return("erasure-key").AnyTimes()
	for range 3 {
		r.deleters = append(r.deleters, lifecyclemocks.NewMockTenantDeleter(ctrl))
	}
	var deleters []portlc.TenantDeleter
	for i, d := range r.deleters {
		name := []string{"domain profile", "company records", "reporting"}[i]
		d.EXPECT().DeleteTenantData(gomock.Any(), r.tenant).DoAndReturn(func(context.Context, uuid.UUID) error { return r.call("delete " + name) }).AnyTimes()
		deleters = append(deleters, d)
	}
	r.job = NewDeparture(DepartureDeps{
		Tx: tx, Store: r.store, Destruction: r.destr, Contacts: r.contacts, Crypto: r.crypto, Builder: r.builder,
		Objects: r.objects, Replica: r.replica, Deleters: deleters, Keys: r.keys, Cache: r.cache, Evidence: log, Outbox: outbox,
		Log: logger, Metrics: metrics, Window: 48 * time.Hour,
	})
	r.job.now = func() time.Time { return time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC) }
	r.job.newID = uuid.New
	return r
}

// destruction wires the stores of a destruction that runs every step, recording each call in order.
func (r *djRig) destruction() {
	r.destr.EXPECT().KeyDestruction(gomock.Any(), r.tenant, "erasure-key").DoAndReturn(func(context.Context, uuid.UUID, string) (lifecycle.KeyDestruction, bool, error) {
		return lifecycle.KeyDestruction{ID: uuid.New(), TenantID: r.tenant}, slices.Contains(r.calls, "insert register"), nil
	}).AnyTimes()
	r.destr.EXPECT().LastOutboxEvent(gomock.Any(), r.tenant, lifecycle.EventTenantKeyDestroyed).Return(uuid.New(), nil).AnyTimes()
	r.destr.EXPECT().InsertKeyDestruction(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, row lifecycle.KeyDestruction) error {
		assert.Equal(r.tt, lifecycle.ReasonTenantDeparture, row.Reason)
		assert.Equal(r.tt, "erasure-key", row.KeyName)
		return r.call("insert register")
	}).AnyTimes()
	listed := 0
	r.destr.EXPECT().TendersWithoutPurgeEvent(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(func(context.Context, uuid.UUID, int) ([]uuid.UUID, error) {
		listed++
		if listed == 1 {
			return []uuid.UUID{uuid.New(), uuid.New()}, nil
		}
		return nil, nil
	}).AnyTimes()
	r.destr.EXPECT().UnpublishedPurgeEvents(gomock.Any(), r.tenant).DoAndReturn(func(context.Context, uuid.UUID) (int, error) { return r.pending, nil }).AnyTimes()
	r.keys.EXPECT().Delete(gomock.Any(), r.tenant).DoAndReturn(func(context.Context, uuid.UUID) error { return r.call("delete key") }).AnyTimes()
	r.destr.EXPECT().MarkKeyDestroyed(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, uuid.UUID, time.Time) (bool, error) {
		return true, r.call("mark key destroyed")
	}).AnyTimes()
	for _, o := range []*mocks.MockTenantObjects{r.objects, r.replica} {
		name := map[*mocks.MockTenantObjects]string{r.objects: "primary", r.replica: "replica"}[o]
		o.EXPECT().DeleteDocumentPrefix(gomock.Any(), lifecycle.TenantPrefix(r.tenant)).DoAndReturn(func(context.Context, string) error { return r.call("documents " + name) }).AnyTimes()
		o.EXPECT().DeleteSealedPrefix(gomock.Any(), lifecycle.TenantPrefix(r.tenant)).DoAndReturn(func(context.Context, string) (bool, error) {
			return true, r.call("sealed " + name)
		}).AnyTimes()
	}
	r.destr.EXPECT().TenderIDs(gomock.Any(), r.tenant, uuid.Nil, gomock.Any()).Return([]uuid.UUID{uuid.New()}, nil).AnyTimes()
	r.destr.EXPECT().PurgeTender(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(func(context.Context, uuid.UUID, uuid.UUID) (map[string]int64, bool, error) {
		return nil, true, r.call("purge tender")
	}).AnyTimes()
	r.destr.EXPECT().PurgeTenantRows(gomock.Any(), r.tenant).DoAndReturn(func(context.Context, uuid.UUID) (map[string]int64, error) {
		return nil, r.call("purge tenant rows")
	}).AnyTimes()
	r.cache.EXPECT().DeleteTenant(gomock.Any(), r.tenant).DoAndReturn(func(context.Context, uuid.UUID) error { return r.call("cache") }).AnyTimes()
	r.store.EXPECT().SetDestructionStep(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(func(_ context.Context, _ uuid.UUID, step int) (bool, error) {
		r.steps = append(r.steps, step)
		r.calls = append(r.calls, "step done")
		return true, nil
	}).AnyTimes()
	r.store.EXPECT().MarkDestroyed(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(func(context.Context, uuid.UUID, time.Time) (bool, error) {
		return true, r.call("destroyed")
	}).AnyTimes()
}

func destroying(tenant uuid.UUID, step int) lifecycle.Departure {
	return lifecycle.Departure{TenantID: tenant, State: lifecycle.DepartureDestroying, DestructionStep: step}
}

func TestDepartureDestroysATenantInTheStepOrderOfTheLLD(t *testing.T) {
	r := newDJRig(t)
	r.destruction()
	require.NoError(t, r.job.destroy(context.Background(), destroying(r.tenant, 0)))

	want := []string{
		"enqueue TenderTenantKeyDestroyed", "insert register", "step done",
		"delete domain profile", "delete company records", "delete reporting", "step done",
		"enqueue TenderPurged", "enqueue TenderPurged", "step done",
		"delete key", "mark key destroyed", "step done",
		"documents primary", "sealed primary", "documents replica", "sealed replica", "step done",
		"purge tender", "purge tenant rows", "step done",
		"cache", "step done",
		"destroyed",
	}
	assert.Equal(t, want, r.calls)
	assert.Equal(t, []int{1, 2, 3, 4, 5, 6, 7}, r.steps)
}

func TestDepartureEnqueuesTheKeyEventBeforeAnythingIsDestroyed(t *testing.T) {
	r := newDJRig(t)
	r.destruction()
	require.NoError(t, r.job.destroy(context.Background(), destroying(r.tenant, 0)))
	assert.Less(t, slices.Index(r.calls, "insert register"), slices.Index(r.calls, "delete key"), "LLD §19.6 destruction step 1")
	require.NotEmpty(t, r.events)
	assert.Equal(t, lifecycle.EventTenantKeyDestroyed, r.events[0].Type)
	assert.Equal(t, lifecycle.KeyDestroyedEvent("erasure-key", lifecycle.ReasonTenantDeparture, r.job.now()), r.events[0].Payload)
}

func TestDepartureResumesAfterTheLastCompletedStep(t *testing.T) {
	r := newDJRig(t)
	r.destruction()
	require.NoError(t, r.job.destroy(context.Background(), destroying(r.tenant, 5)))
	assert.Equal(t, []string{"purge tender", "purge tenant rows", "step done", "cache", "step done", "destroyed"}, r.calls)
}

func TestDepartureStopsAtStepThreeWhilePurgeEventsAreUnpublished(t *testing.T) {
	r := newDJRig(t)
	r.destruction()
	r.pending = 2
	require.NoError(t, r.job.destroy(context.Background(), destroying(r.tenant, 2)), "waiting is not a failure")
	assert.Equal(t, []string{"enqueue TenderPurged", "enqueue TenderPurged"}, r.calls, "the key is not touched while events wait")
	assert.Empty(t, r.steps, "step 3 is not recorded, so the next run resumes at it")
}

func TestDepartureDoesNotEnqueueAPurgeEventTwice(t *testing.T) {
	r := newDJRig(t)
	r.destr.EXPECT().TendersWithoutPurgeEvent(gomock.Any(), r.tenant, gomock.Any()).Return(nil, nil)
	r.destr.EXPECT().UnpublishedPurgeEvents(gomock.Any(), r.tenant).Return(0, nil)
	wait, err := r.job.step(context.Background(), r.tenant, 3)
	require.NoError(t, err)
	assert.False(t, wait)
	assert.Empty(t, r.events, "Tenders that already have an event get no second one")
}

func TestDepartureLeavesAFailedStepForTheNextRun(t *testing.T) {
	for _, failAt := range []string{"delete reporting", "delete key", "sealed replica", "purge tenant rows", "cache"} {
		r := newDJRig(t)
		r.destruction()
		r.failAt = failAt
		err := r.job.destroy(context.Background(), destroying(r.tenant, 0))
		require.Error(t, err, failAt)
		assert.Contains(t, err.Error(), "destruction step")
		assert.NotContains(t, r.calls, "destroyed", failAt)
		assert.Equal(t, failAt, r.calls[len(r.calls)-1], "the run stops at the failed call")
		next := map[string]int{"delete reporting": 1, "delete key": 3, "sealed replica": 4, "purge tenant rows": 5, "cache": 6}[failAt]
		assert.Equal(t, next, len(r.steps), "%s: only the steps before it are recorded", failAt)
	}
}

func TestDepartureSkipsTheRegisterRowItAlreadyWrote(t *testing.T) {
	r := newDJRig(t)
	r.destr.EXPECT().KeyDestruction(gomock.Any(), r.tenant, "erasure-key").Return(lifecycle.KeyDestruction{}, true, nil)
	wait, err := r.job.step(context.Background(), r.tenant, 1)
	require.NoError(t, err)
	assert.False(t, wait)
	assert.Empty(t, r.events, "a repeated step writes no second event")
}

func windowOpen(tenant uuid.UUID) lifecycle.Departure {
	opened := time.Date(2027, 1, 30, 0, 0, 0, 0, time.UTC)
	return lifecycle.Departure{TenantID: tenant, State: lifecycle.DepartureWindowOpen, WindowOpenedAt: &opened}
}

func TestDepartureBuildsTheExportAndOffersIt(t *testing.T) {
	r := newDJRig(t)
	r.builder.parts = []lifecycle.ExportPart{{PartName: "part-0001.zip", SizeBytes: 5, SHA256: "x"}}
	r.contacts.EXPECT().OwnerEmail(gomock.Any(), r.tenant).Return("owner@example.com", nil)
	r.crypto.EXPECT().Encrypt(gomock.Any(), r.tenant, lifecycle.DepartureTable, r.tenant, []byte("owner@example.com")).Return("cipher", nil)
	r.store.EXPECT().SetContact(gomock.Any(), r.tenant, "cipher").Return(true, nil)
	var exportID uuid.UUID
	r.store.EXPECT().StartExport(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(func(_ context.Context, _, id uuid.UUID) (bool, error) { exportID = id; return true, nil })
	r.store.EXPECT().MarkExportReady(gomock.Any(), r.tenant, gomock.Any(), gomock.Any(), r.builder.parts, "manifest-sha").DoAndReturn(
		func(_ context.Context, _, id uuid.UUID, _ time.Time, _ []lifecycle.ExportPart, _ string) (bool, error) {
			assert.Equal(t, exportID, id)
			return true, nil
		})

	require.NoError(t, r.job.export(context.Background(), windowOpen(r.tenant)))

	require.Len(t, r.events, 1)
	assert.Equal(t, lifecycle.EventTenantExportReady, r.events[0].Type)
	assert.Equal(t, lifecycle.ExportReadyEvent(exportID, time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC), 1), r.events[0].Payload, "the link lasts the window from its opening")
	require.Len(t, r.entries, 1)
	assert.Equal(t, lifecycle.DepartureMovedFacts(lifecycle.DepartureWindowOpen, lifecycle.DepartureExportReady, lifecycle.CauseExportBuilt), r.entries[0].Payload)
}

func TestDepartureKeepsTheContactItAlreadyRecordedAndTheExportItAlreadyStarted(t *testing.T) {
	r := newDJRig(t)
	d := windowOpen(r.tenant)
	d.Protected = "cipher"
	id := uuid.New()
	d.ExportID = &id
	r.store.EXPECT().MarkExportReady(gomock.Any(), r.tenant, id, gomock.Any(), gomock.Any(), gomock.Any()).Return(true, nil)
	require.NoError(t, r.job.export(context.Background(), d), "no contact read, no second export id")
	assert.Equal(t, 1, r.builder.calls)
}

func TestDepartureStopsBeforeTheBuildWhenTheOwnerAddressCannotBeRead(t *testing.T) {
	r := newDJRig(t)
	r.contacts.EXPECT().OwnerEmail(gomock.Any(), r.tenant).Return("", errors.New("IAM down"))
	require.Error(t, r.job.export(context.Background(), windowOpen(r.tenant)))
	assert.Zero(t, r.builder.calls)
}

func TestDepartureOffersNothingWhenTheWindowClosedDuringTheBuild(t *testing.T) {
	r := newDJRig(t)
	d := windowOpen(r.tenant)
	d.Protected = "cipher"
	id := uuid.New()
	d.ExportID = &id
	r.store.EXPECT().MarkExportReady(gomock.Any(), r.tenant, id, gomock.Any(), gomock.Any(), gomock.Any()).Return(false, nil)
	require.NoError(t, r.job.export(context.Background(), d))
	assert.Empty(t, r.events)
	assert.Empty(t, r.entries)
}

func TestDepartureReportsAFailedBuild(t *testing.T) {
	r := newDJRig(t)
	r.builder.err = errors.New("object store down")
	d := windowOpen(r.tenant)
	d.Protected = "cipher"
	id := uuid.New()
	d.ExportID = &id
	err := r.job.export(context.Background(), d)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "build export")
	assert.Empty(t, r.events)
}

func TestDepartureDeletesTheExportOfAClosedWindow(t *testing.T) {
	r := newDJRig(t)
	id := uuid.New()
	d := lifecycle.Departure{TenantID: r.tenant, State: lifecycle.DepartureClosed, ExportID: &id}
	prefix := lifecycle.ExportPrefix(r.tenant)
	r.objects.EXPECT().DeleteDocumentPrefix(gomock.Any(), prefix).Return(nil)
	r.replica.EXPECT().DeleteDocumentPrefix(gomock.Any(), prefix).Return(nil)
	r.store.EXPECT().ClearExport(gomock.Any(), r.tenant).Return(true, nil)
	require.NoError(t, r.job.cleanup(context.Background(), d))
}

func TestDepartureKeepsTheExportRecordWhenTheObjectsStay(t *testing.T) {
	r := newDJRig(t)
	id := uuid.New()
	d := lifecycle.Departure{TenantID: r.tenant, State: lifecycle.DepartureClosed, ExportID: &id}
	r.objects.EXPECT().DeleteDocumentPrefix(gomock.Any(), gomock.Any()).Return(errors.New("store down"))
	require.Error(t, r.job.cleanup(context.Background(), d))
}

func TestDepartureRunWorksEveryTenantAndReportsTheFailures(t *testing.T) {
	r := newDJRig(t)
	other := uuid.New()
	good := windowOpen(other)
	good.State = lifecycle.DepartureClosed // a closed window with no export has nothing to do
	r.store.EXPECT().WithWork(gomock.Any(), gomock.Any()).Return([]lifecycle.Departure{windowOpen(r.tenant), good}, nil)
	r.contacts.EXPECT().OwnerEmail(gomock.Any(), r.tenant).Return("", errors.New("IAM down"))

	n, err := r.job.Run(context.Background())
	require.Error(t, err)
	assert.Equal(t, 1, n, "the other tenant was still worked")
	assert.Contains(t, err.Error(), r.tenant.String())
}

func TestDepartureRunFailsWhenTheWorkListCannotBeRead(t *testing.T) {
	r := newDJRig(t)
	r.store.EXPECT().WithWork(gomock.Any(), gomock.Any()).Return(nil, errors.New("db down"))
	_, err := r.job.Run(context.Background())
	assert.Error(t, err)
}

func TestDepartureIgnoresAStateItHasNoWorkIn(t *testing.T) {
	r := newDJRig(t)
	for _, state := range []string{lifecycle.DepartureExportReady, lifecycle.DepartureDestroyed} {
		require.NoError(t, r.job.process(context.Background(), lifecycle.Departure{TenantID: r.tenant, State: state}))
	}
}
