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
	keys     *lifecyclemocks.MockKeyDestroyer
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
	// rows is the destruction register the store mock keeps, records first; outboxIDs holds the envelope ids
	// LastOutboxEvent answered per event type, in order; keyAttempts is what RecordKeyAttempt saw.
	rows        []lifecycle.KeyDestruction
	outboxIDs   map[string][]uuid.UUID
	keyAttempts []keyAttempt
	// destroyFn, when set, answers Keys.Destroy in place of two confirmed keys.
	destroyFn func(rows []lifecycle.KeyDestruction) ([]lifecycle.KeyOutcome, error)
	attempts  []uuid.UUID
}

// keyAttempt is one RecordKeyAttempt call.
type keyAttempt struct {
	id       uuid.UUID
	at       time.Time
	result   string
	errClass string
}

// djConfirmedAt is the time the key store confirmed a key absent in these tests; it differs from the job's clock.
var djConfirmedAt = time.Date(2027, 2, 1, 0, 0, 7, 0, time.UTC)

// djKeyNames are the key names the destroyer answers for the tenant.
var djKeyNames = map[string]string{lifecycle.KeyPurposeRecords: "erasure-key", lifecycle.KeyPurposeDocuments: "document-key"}

// djRow is a register row of the tenant's departure for the purpose.
func djRow(tenant uuid.UUID, purpose string) lifecycle.KeyDestruction {
	return lifecycle.KeyDestruction{
		ID: uuid.New(), TenantID: tenant, Purpose: purpose, KeyName: djKeyNames[purpose], Reason: lifecycle.ReasonTenantDeparture,
		AuthorizedBy: djPurgedEvent, ApprovedAt: time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC), RecordedAt: time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC),
	}
}

// djConfirmedRows is the two rows of the tenant with both keys confirmed absent.
func djConfirmedRows(tenant uuid.UUID) []lifecycle.KeyDestruction {
	rows := []lifecycle.KeyDestruction{djRow(tenant, lifecycle.KeyPurposeRecords), djRow(tenant, lifecycle.KeyPurposeDocuments)}
	for i := range rows {
		at := djConfirmedAt
		rows[i].DestroyedAt = &at
	}
	return rows
}

// djOutcomes answers one confirmed outcome per row.
func djOutcomes(rows []lifecycle.KeyDestruction) []lifecycle.KeyOutcome {
	out := make([]lifecycle.KeyOutcome, len(rows))
	for i, r := range rows {
		out[i] = lifecycle.KeyOutcome{RowID: r.ID, ConfirmedAt: djConfirmedAt}
	}
	return out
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
		crypto: mocks.NewMockEncrypter(ctrl), keys: lifecyclemocks.NewMockKeyDestroyer(ctrl), cache: mocks.NewMockTenantCache(ctrl),
		objects: mocks.NewMockTenantObjects(ctrl), replica: mocks.NewMockTenantObjects(ctrl), builder: &djBuilder{}, tenant: uuid.New(), tt: t,
		outboxIDs: map[string][]uuid.UUID{},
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
	r.store.EXPECT().NoteAttempt(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, id uuid.UUID, at time.Time) error {
		assert.True(t, at.Equal(r.job.now()))
		r.attempts = append(r.attempts, id)
		return nil
	}).AnyTimes()
	r.store.EXPECT().LockDeparture(gomock.Any(), r.tenant).DoAndReturn(func(context.Context, uuid.UUID) (lifecycle.Departure, error) {
		r.calls = append(r.calls, "lock departure")
		return destroying(r.tenant, 2), nil
	}).AnyTimes()
	r.keys.EXPECT().KeyNames(r.tenant).Return(djKeyNames).AnyTimes()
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

// rowOf is the index of the purpose's register row, or -1.
func (r *djRig) rowOf(purpose string) int {
	return slices.IndexFunc(r.rows, func(x lifecycle.KeyDestruction) bool { return x.Purpose == purpose })
}

// rowByID is the index of the register row, or -1.
func (r *djRig) rowByID(id uuid.UUID) int {
	return slices.IndexFunc(r.rows, func(x lifecycle.KeyDestruction) bool { return x.ID == id })
}

// destruction wires the stores of a destruction that runs every step, recording each call in order.
func (r *djRig) destruction() {
	r.destr.EXPECT().LastOutboxEvent(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(func(_ context.Context, _ uuid.UUID, typ string) (uuid.UUID, error) {
		id := uuid.New()
		r.outboxIDs[typ] = append(r.outboxIDs[typ], id)
		return id, nil
	}).AnyTimes()
	r.destr.EXPECT().InsertKeyDestruction(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, row lifecycle.KeyDestruction) (bool, error) {
		assert.Equal(r.tt, lifecycle.ReasonTenantDeparture, row.Reason)
		assert.Equal(r.tt, djKeyNames[row.Purpose], row.KeyName)
		if r.rowOf(row.Purpose) >= 0 {
			return false, nil
		}
		r.rows = append(r.rows, row)
		return true, r.call("insert register " + row.Purpose)
	}).AnyTimes()
	r.destr.EXPECT().SetKeyDestructionAudit(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, id, audit uuid.UUID) error {
		i := r.rowByID(id)
		require.GreaterOrEqual(r.tt, i, 0)
		r.rows[i].AuditEvent = audit
		return r.call("set audit " + r.rows[i].Purpose)
	}).AnyTimes()
	r.destr.EXPECT().TenantKeyDestructions(gomock.Any(), r.tenant).DoAndReturn(func(context.Context, uuid.UUID) ([]lifecycle.KeyDestruction, error) {
		return slices.Clone(r.rows), nil
	}).AnyTimes()
	r.destr.EXPECT().RecordKeyAttempt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, id uuid.UUID, at time.Time, result, errClass string) error {
			i := r.rowByID(id)
			require.GreaterOrEqual(r.tt, i, 0)
			r.keyAttempts = append(r.keyAttempts, keyAttempt{id, at, result, errClass})
			if (result == lifecycle.KeyResultConfirmed || result == lifecycle.KeyResultAlreadyAbsent) && r.rows[i].DestroyedAt == nil {
				r.rows[i].DestroyedAt = &at
			}
			return r.call("record attempt " + r.rows[i].Purpose)
		}).AnyTimes()
	r.destr.EXPECT().SetKeyDestroyedEvent(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, id, eventID uuid.UUID) (bool, error) {
		i := r.rowByID(id)
		require.GreaterOrEqual(r.tt, i, 0)
		set := r.rows[i].DestroyedEvent == nil
		if set {
			r.rows[i].DestroyedEvent = &eventID
		}
		return set, r.call("set destroyed event " + r.rows[i].Purpose)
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
	r.keys.EXPECT().Destroy(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(func(_ context.Context, _ uuid.UUID, rows []lifecycle.KeyDestruction) ([]lifecycle.KeyOutcome, error) {
		if err := r.call("destroy keys"); err != nil {
			return nil, err
		}
		if r.destroyFn != nil {
			return r.destroyFn(rows)
		}
		out := djOutcomes(rows)
		out[1].AlreadyAbsent = true
		return out, nil
	}).AnyTimes()
	for _, o := range []*mocks.MockTenantObjects{r.objects, r.replica} {
		name := map[*mocks.MockTenantObjects]string{r.objects: "primary", r.replica: "replica"}[o]
		o.EXPECT().DeleteDocumentPrefix(gomock.Any(), lifecycle.TenantPrefix(r.tenant)).DoAndReturn(func(context.Context, string) error { return r.call("documents " + name) }).AnyTimes()
		o.EXPECT().DeleteDocumentPrefix(gomock.Any(), "staging/tenants/"+r.tenant.String()+"/").DoAndReturn(func(context.Context, string) error { return r.call("staging " + name) }).AnyTimes()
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

// djPurgedEvent is the envelope id of the TenantMembershipsPurged that started each destruction of these tests.
var djPurgedEvent = uuid.MustParse("01900000-0000-7000-8000-000000000031")

func destroying(tenant uuid.UUID, step int) lifecycle.Departure {
	purged := djPurgedEvent
	return lifecycle.Departure{TenantID: tenant, State: lifecycle.DepartureDestroying, DestructionStep: step, PurgedEventID: &purged}
}

func TestDepartureRegisterWritesBothKeysRecordsFirstWithTheirNamesAuthorisingEventAndApproval(t *testing.T) {
	r := newDJRig(t)
	r.destruction()
	_, err := r.job.step(context.Background(), destroying(r.tenant, 0), 1)
	require.NoError(t, err)
	require.Len(t, r.rows, 2, "one row per key (§19.6 step 1)")
	assert.Equal(t, lifecycle.KeyPurposeRecords, r.rows[0].Purpose, "the erasure key's row first")
	assert.Equal(t, lifecycle.KeyPurposeDocuments, r.rows[1].Purpose)
	for _, row := range r.rows {
		assert.Equal(t, djKeyNames[row.Purpose], row.KeyName, "the name the destroyer answers for the purpose")
		assert.Equal(t, r.tenant, row.TenantID)
		assert.Equal(t, djPurgedEvent, row.AuthorizedBy, "the TenantMembershipsPurged that started the destruction authorises it")
		assert.True(t, row.ApprovedAt.Equal(r.job.now()), "approved when the job writes the row")
	}
}

func TestDepartureRegisterEnqueuesOneAuthorizedEventPerInsertedRowAndNamesItOnTheRow(t *testing.T) {
	r := newDJRig(t)
	r.destruction()
	_, err := r.job.step(context.Background(), destroying(r.tenant, 0), 1)
	require.NoError(t, err)
	require.Len(t, r.events, 2)
	ids := r.outboxIDs[lifecycle.EventTenantKeyDestructionAuthorized]
	require.Len(t, ids, 2)
	for i, row := range r.rows {
		assert.Equal(t, lifecycle.EventTenantKeyDestructionAuthorized, r.events[i].Type)
		assert.Equal(t, row.KeyName, r.events[i].Subject)
		assert.Equal(t, lifecycle.KeyDestructionAuthorizedEvent(row), r.events[i].Payload)
		assert.Equal(t, ids[i], row.AuditEvent, "each row names the envelope of its own event (§20.4 rule 4)")
	}
	assert.NotEqual(t, r.rows[0].AuditEvent, r.rows[1].AuditEvent)
	assert.Equal(t, []string{
		"insert register records", "enqueue TenderTenantKeyDestructionAuthorized", "set audit records",
		"insert register documents", "enqueue TenderTenantKeyDestructionAuthorized", "set audit documents",
	}, r.calls)
}

func TestDepartureRegisterCompletesARegisterThatHoldsOnlyOneRow(t *testing.T) {
	r := newDJRig(t)
	r.destruction()
	r.rows = []lifecycle.KeyDestruction{djRow(r.tenant, lifecycle.KeyPurposeRecords)}
	_, err := r.job.step(context.Background(), destroying(r.tenant, 0), 1)
	require.NoError(t, err)
	require.Len(t, r.rows, 2)
	require.Len(t, r.events, 1, "only the row this run inserted is announced")
	assert.Equal(t, lifecycle.KeyDestructionAuthorizedEvent(r.rows[1]), r.events[0].Payload)
	assert.Equal(t, []string{"insert register documents", "enqueue TenderTenantKeyDestructionAuthorized", "set audit documents"}, r.calls)
}

func TestDepartureWithNoAuthorisingEventDestroysNothing(t *testing.T) {
	r := newDJRig(t)
	d := destroying(r.tenant, 0)
	d.PurgedEventID = nil
	// The register mock has no expectation, so a write fails the test.
	_, err := r.job.step(context.Background(), d, 1)
	assert.ErrorIs(t, err, errNoAuthorisingEvent, "no register row is written without the event that authorises it")
}

func TestDepartureDestroysATenantInTheStepOrderOfTheLLD(t *testing.T) {
	r := newDJRig(t)
	r.destruction()
	require.NoError(t, r.job.destroy(context.Background(), destroying(r.tenant, 0)))

	want := []string{
		"insert register records", "enqueue TenderTenantKeyDestructionAuthorized", "set audit records",
		"insert register documents", "enqueue TenderTenantKeyDestructionAuthorized", "set audit documents", "step done",
		"delete domain profile", "delete company records", "delete reporting", "step done",
		"lock departure", "enqueue TenderPurged", "enqueue TenderPurged", "lock departure", "step done",
		"destroy keys", "record attempt records", "record attempt documents",
		"enqueue TenderTenantKeyDestroyed", "set destroyed event records", "enqueue TenderTenantKeyDestroyed", "set destroyed event documents", "step done",
		"documents primary", "staging primary", "sealed primary", "documents replica", "staging replica", "sealed replica", "step done",
		"purge tender", "purge tenant rows", "step done",
		"cache", "step done",
		"destroyed",
	}
	assert.Equal(t, want, r.calls)
	assert.Equal(t, []int{1, 2, 3, 4, 5, 6, 7}, r.steps)
}

func TestDepartureAuthorisesBothKeysBeforeAnythingIsDestroyed(t *testing.T) {
	r := newDJRig(t)
	r.destruction()
	require.NoError(t, r.job.destroy(context.Background(), destroying(r.tenant, 0)))
	destroy := slices.Index(r.calls, "destroy keys")
	assert.Less(t, slices.Index(r.calls, "set audit records"), destroy, "LLD §19.6 destruction step 1")
	assert.Less(t, slices.Index(r.calls, "set audit documents"), destroy, "LLD §19.6 destruction step 1")
	require.GreaterOrEqual(t, len(r.events), 2)
	assert.Equal(t, lifecycle.EventTenantKeyDestructionAuthorized, r.events[0].Type)
	assert.Equal(t, lifecycle.EventTenantKeyDestructionAuthorized, r.events[1].Type)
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
	assert.Equal(t, []string{"lock departure", "enqueue TenderPurged", "enqueue TenderPurged", "lock departure"}, r.calls, "the key is not touched while events wait")
	assert.Empty(t, r.steps, "step 3 is not recorded, so the next run resumes at it")
}

func TestDepartureDoesNotEnqueueAPurgeEventTwice(t *testing.T) {
	r := newDJRig(t)
	r.destr.EXPECT().TendersWithoutPurgeEvent(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(func(context.Context, uuid.UUID, int) ([]uuid.UUID, error) {
		r.calls = append(r.calls, "list tenders")
		return nil, nil
	})
	r.destr.EXPECT().UnpublishedPurgeEvents(gomock.Any(), r.tenant).Return(0, nil)
	wait, err := r.job.step(context.Background(), destroying(r.tenant, 2), 3)
	require.NoError(t, err)
	assert.False(t, wait)
	assert.Empty(t, r.events, "Tenders that already have an event get no second one")
	assert.Equal(t, []string{"lock departure", "list tenders"}, r.calls, "the list is read after the tenant's row is locked, so a run beside this one lists what it enqueued")
}

func TestDepartureAnswersAnErrorWhenThePurgeEventsCannotBeListedOrLocked(t *testing.T) {
	r := newDJRig(t)
	r.destr.EXPECT().TendersWithoutPurgeEvent(gomock.Any(), r.tenant, gomock.Any()).Return(nil, errors.New("db down"))
	_, err := r.job.step(context.Background(), destroying(r.tenant, 2), 3)
	require.Error(t, err)
}

func TestDepartureLeavesAFailedStepForTheNextRun(t *testing.T) {
	for _, failAt := range []string{"delete reporting", "destroy keys", "sealed replica", "purge tenant rows", "cache"} {
		r := newDJRig(t)
		r.destruction()
		r.failAt = failAt
		err := r.job.destroy(context.Background(), destroying(r.tenant, 0))
		require.Error(t, err, failAt)
		assert.Contains(t, err.Error(), "destruction step")
		assert.NotContains(t, r.calls, "destroyed", failAt)
		assert.Equal(t, failAt, r.calls[len(r.calls)-1], "the run stops at the failed call")
		next := map[string]int{"delete reporting": 1, "destroy keys": 3, "sealed replica": 4, "purge tenant rows": 5, "cache": 6}[failAt]
		assert.Equal(t, next, len(r.steps), "%s: only the steps before it are recorded", failAt)
	}
}

func TestDepartureRegistersTheKeysOnceWhateverTheReruns(t *testing.T) {
	r := newDJRig(t)
	r.destruction()
	for range 3 {
		wait, err := r.job.step(context.Background(), destroying(r.tenant, 0), 1)
		require.NoError(t, err)
		assert.False(t, wait)
	}
	require.Len(t, r.events, 2, "a re-run of the step inserts nothing and publishes no second TenderTenantKeyDestructionAuthorized")
	require.Len(t, r.outboxIDs[lifecycle.EventTenantKeyDestructionAuthorized], 2, "no later run reads the outbox either")
	assert.Len(t, r.calls, 6, "the later runs make no write")
}

func TestDepartureAnswersAnErrorWhenTheRegisterCannotBeWritten(t *testing.T) {
	for _, failAt := range []string{"insert register records", "insert register documents", "enqueue", "audit", "set audit records", "set audit documents"} {
		r := newDJRig(t)
		r.destruction()
		r.failAt = failAt
		switch failAt {
		case "enqueue":
			ctrl := gomock.NewController(t)
			outbox := mocks.NewMockOutbox(ctrl)
			outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(errors.New("outbox down"))
			r.job.d.Outbox = outbox
		case "audit":
			r.destr = lifecyclemocks.NewMockDestructionStore(gomock.NewController(t))
			r.job.d.Destruction = r.destr
			r.destr.EXPECT().InsertKeyDestruction(gomock.Any(), gomock.Any()).Return(true, nil)
			r.destr.EXPECT().LastOutboxEvent(gomock.Any(), r.tenant, gomock.Any()).Return(uuid.Nil, errors.New("db down"))
		}
		_, err := r.job.step(context.Background(), destroying(r.tenant, 0), 1)
		require.Error(t, err, failAt)
	}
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
	prefix := lifecycle.ExportPrefix(r.tenant)
	gomock.InOrder(
		r.objects.EXPECT().DeleteDocumentPrefix(gomock.Any(), prefix).Return(nil),
		r.replica.EXPECT().DeleteDocumentPrefix(gomock.Any(), prefix).Return(nil),
		r.store.EXPECT().StartExport(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(func(_ context.Context, _, id uuid.UUID) (bool, error) { exportID = id; return true, nil }),
	)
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

func TestDepartureRunNotesEachAttemptBeforeTheStepSoAFailingTenantFallsBehind(t *testing.T) {
	r := newDJRig(t)
	other := uuid.New()
	closed := lifecycle.Departure{TenantID: other, State: lifecycle.DepartureClosed}
	r.store.EXPECT().WithWork(gomock.Any(), gomock.Any()).Return([]lifecycle.Departure{windowOpen(r.tenant), closed}, nil)
	r.contacts.EXPECT().OwnerEmail(gomock.Any(), r.tenant).Return("", errors.New("no Tenant Owner has an email address"))

	_, err := r.job.Run(context.Background())
	require.Error(t, err)
	assert.Equal(t, []uuid.UUID{r.tenant, other}, r.attempts, "the failed tenant's attempt is noted too, and the next run lists it after the others")
}

func TestDepartureRunGoesOnWhenAnAttemptCannotBeNoted(t *testing.T) {
	r := newDJRig(t)
	r.store = lifecyclemocks.NewMockDepartureStore(gomock.NewController(t))
	r.job.d.Store = r.store
	r.store.EXPECT().WorkAges(gomock.Any()).Return(map[string]time.Duration{}, nil)
	closed := lifecycle.Departure{TenantID: r.tenant, State: lifecycle.DepartureClosed}
	r.store.EXPECT().WithWork(gomock.Any(), gomock.Any()).Return([]lifecycle.Departure{closed}, nil)
	r.store.EXPECT().NoteAttempt(gomock.Any(), r.tenant, gomock.Any()).Return(errors.New("db down"))
	n, err := r.job.Run(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, n)
}

func TestDepartureDefaultsItsBatchAndMetrics(t *testing.T) {
	job := NewDeparture(DepartureDeps{})
	assert.Equal(t, departureBatch, job.d.Batch)
	require.NotNil(t, job.d.Metrics)
	job.d.Metrics.DepartureStepAge("export", time.Hour)
	job.d.Metrics.DestroyedKeyFound()
}

func TestDepartureSetsTheAgeOfEveryStepAndZeroForOneWithNoWork(t *testing.T) {
	r := newDJRig(t)
	ctrl := gomock.NewController(t)
	store, metrics := lifecyclemocks.NewMockDepartureStore(ctrl), lifecyclemocks.NewMockDepartureMetrics(ctrl)
	r.job.d.Store, r.job.d.Metrics = store, metrics
	store.EXPECT().WorkAges(gomock.Any()).Return(map[string]time.Duration{"export": time.Hour}, nil)
	store.EXPECT().WithWork(gomock.Any(), gomock.Any()).Return(nil, nil)
	metrics.EXPECT().DepartureStepAge("export", time.Hour)
	metrics.EXPECT().DepartureStepAge("destruction", time.Duration(0))
	metrics.EXPECT().DepartureStepAge("cleanup", time.Duration(0))

	_, err := r.job.Run(context.Background())

	require.NoError(t, err)
}

func TestDepartureRunGoesOnWhenTheAgesCannotBeRead(t *testing.T) {
	r := newDJRig(t)
	r.store = lifecyclemocks.NewMockDepartureStore(gomock.NewController(t))
	r.job.d.Store = r.store
	r.store.EXPECT().WorkAges(gomock.Any()).Return(nil, errors.New("db down"))
	r.store.EXPECT().WithWork(gomock.Any(), gomock.Any()).Return(nil, nil)
	n, err := r.job.Run(context.Background())
	require.NoError(t, err)
	assert.Zero(t, n)
}

func TestDepartureExportAnswersEachFailureBeforeTheBuild(t *testing.T) {
	down := errors.New("db down")
	t.Run("the address cannot be encrypted", func(t *testing.T) {
		r := newDJRig(t)
		r.contacts.EXPECT().OwnerEmail(gomock.Any(), r.tenant).Return("owner@example.com", nil)
		r.crypto.EXPECT().Encrypt(gomock.Any(), r.tenant, lifecycle.DepartureTable, r.tenant, gomock.Any()).Return("", down)
		require.ErrorIs(t, r.job.export(context.Background(), windowOpen(r.tenant)), down)
		assert.Zero(t, r.builder.calls)
	})
	t.Run("the address cannot be stored", func(t *testing.T) {
		r := newDJRig(t)
		r.contacts.EXPECT().OwnerEmail(gomock.Any(), r.tenant).Return("owner@example.com", nil)
		r.crypto.EXPECT().Encrypt(gomock.Any(), r.tenant, lifecycle.DepartureTable, r.tenant, gomock.Any()).Return("cipher", nil)
		r.store.EXPECT().SetContact(gomock.Any(), r.tenant, "cipher").Return(false, down)
		require.ErrorIs(t, r.job.export(context.Background(), windowOpen(r.tenant)), down)
		assert.Zero(t, r.builder.calls)
	})
	t.Run("the export cannot be started", func(t *testing.T) {
		r := newDJRig(t)
		d := windowOpen(r.tenant)
		d.Protected = "cipher"
		r.objects.EXPECT().DeleteDocumentPrefix(gomock.Any(), lifecycle.ExportPrefix(r.tenant)).Return(nil)
		r.replica.EXPECT().DeleteDocumentPrefix(gomock.Any(), lifecycle.ExportPrefix(r.tenant)).Return(nil)
		r.store.EXPECT().StartExport(gomock.Any(), r.tenant, gomock.Any()).Return(false, down)
		require.ErrorIs(t, r.job.export(context.Background(), d), down)
		assert.Zero(t, r.builder.calls)
	})
	t.Run("the objects of an earlier window cannot be deleted", func(t *testing.T) {
		r := newDJRig(t)
		d := windowOpen(r.tenant)
		d.Protected = "cipher"
		r.objects.EXPECT().DeleteDocumentPrefix(gomock.Any(), lifecycle.ExportPrefix(r.tenant)).Return(down)
		require.ErrorIs(t, r.job.export(context.Background(), d), down)
		assert.Zero(t, r.builder.calls, "no export is started over objects of an earlier one (LLD §19.6)")
	})
	t.Run("another run started it", func(t *testing.T) {
		r := newDJRig(t)
		d := windowOpen(r.tenant)
		d.Protected = "cipher"
		r.objects.EXPECT().DeleteDocumentPrefix(gomock.Any(), lifecycle.ExportPrefix(r.tenant)).Return(nil)
		r.replica.EXPECT().DeleteDocumentPrefix(gomock.Any(), lifecycle.ExportPrefix(r.tenant)).Return(nil)
		r.store.EXPECT().StartExport(gomock.Any(), r.tenant, gomock.Any()).Return(false, nil)
		require.NoError(t, r.job.export(context.Background(), d))
		assert.Zero(t, r.builder.calls, "the run that started the export builds it")
	})
}

func TestDepartureExportMeasuresTheWindowFromNowWhenTheRowHasNoOpeningTime(t *testing.T) {
	r := newDJRig(t)
	d := windowOpen(r.tenant)
	d.WindowOpenedAt = nil
	d.Protected = "cipher"
	id := uuid.New()
	d.ExportID = &id
	r.store.EXPECT().MarkExportReady(gomock.Any(), r.tenant, id, gomock.Any(), gomock.Any(), gomock.Any()).Return(true, nil)
	require.NoError(t, r.job.export(context.Background(), d))
	require.Len(t, r.events, 1)
	assert.Equal(t, lifecycle.ExportReadyEvent(id, r.job.now().Add(48*time.Hour), 0), r.events[0].Payload)
}

func TestDepartureExportKeepsTheMoveOutOfTheTransactionWhenTheEntryCannotBeWritten(t *testing.T) {
	r := newDJRig(t)
	d := windowOpen(r.tenant)
	d.Protected = "cipher"
	id := uuid.New()
	d.ExportID = &id
	log := mocks.NewMockEvidenceLog(gomock.NewController(t))
	log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, errors.New("evidence down"))
	r.job.d.Evidence = log
	r.store.EXPECT().MarkExportReady(gomock.Any(), r.tenant, id, gomock.Any(), gomock.Any(), gomock.Any()).Return(true, nil)
	require.Error(t, r.job.export(context.Background(), d))
	assert.Empty(t, r.events, "no event is queued beside a move whose entry failed")
}

func TestDepartureDestroyStopsWhenAStepCannotBeRecorded(t *testing.T) {
	down := errors.New("db down")
	for name, answer := range map[string]func() (bool, error){
		"an error":            func() (bool, error) { return false, down },
		"a row that moved on": func() (bool, error) { return false, nil },
	} {
		t.Run(name, func(t *testing.T) {
			r := newDJRig(t)
			r.destruction()
			r.store = lifecyclemocks.NewMockDepartureStore(gomock.NewController(t))
			r.job.d.Store = r.store
			r.store.EXPECT().SetDestructionStep(gomock.Any(), r.tenant, 6).DoAndReturn(func(context.Context, uuid.UUID, int) (bool, error) { return answer() })
			err := r.job.destroy(context.Background(), destroying(r.tenant, 5))
			if name == "an error" {
				require.ErrorIs(t, err, down)
			} else {
				require.NoError(t, err)
			}
			assert.NotContains(t, r.calls, "destroyed")
		})
	}
}

func TestDepartureDestroyAnswersAnErrorWhenTheTenantCannotBeMarkedDestroyed(t *testing.T) {
	r := newDJRig(t)
	r.destruction()
	r.store = lifecyclemocks.NewMockDepartureStore(gomock.NewController(t))
	r.job.d.Store = r.store
	r.store.EXPECT().MarkDestroyed(gomock.Any(), r.tenant, gomock.Any()).Return(false, errors.New("db down"))
	require.Error(t, r.job.destroy(context.Background(), destroying(r.tenant, 7)))
}

func TestDepartureAnswersAFailureOfEachDestructionCall(t *testing.T) {
	down := errors.New("db down")
	ctx := context.Background()
	t.Run("the purge events cannot be locked", func(t *testing.T) {
		r := newDJRig(t)
		r.store = lifecyclemocks.NewMockDepartureStore(gomock.NewController(t))
		r.job.d.Store = r.store
		r.store.EXPECT().LockDeparture(gomock.Any(), r.tenant).Return(lifecycle.Departure{}, down)
		_, err := r.job.step(ctx, destroying(r.tenant, 2), 3)
		require.ErrorIs(t, err, down)
	})
	t.Run("a purge event cannot be queued", func(t *testing.T) {
		r := newDJRig(t)
		r.destr.EXPECT().TendersWithoutPurgeEvent(gomock.Any(), r.tenant, gomock.Any()).Return([]uuid.UUID{uuid.New()}, nil)
		outbox := mocks.NewMockOutbox(gomock.NewController(t))
		outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(down)
		r.job.d.Outbox = outbox
		_, err := r.job.step(ctx, destroying(r.tenant, 2), 3)
		require.ErrorIs(t, err, down)
	})
	t.Run("a bucket cannot be emptied", func(t *testing.T) {
		r := newDJRig(t)
		prefix := lifecycle.TenantPrefix(r.tenant)
		r.objects.EXPECT().DeleteDocumentPrefix(gomock.Any(), prefix).Return(down)
		require.ErrorIs(t, r.job.deleteObjects(ctx, r.tenant), down)
	})
	t.Run("the Tenders cannot be listed", func(t *testing.T) {
		r := newDJRig(t)
		r.destr.EXPECT().TenderIDs(gomock.Any(), r.tenant, uuid.Nil, gomock.Any()).Return(nil, down)
		require.ErrorIs(t, r.job.deleteRows(ctx, r.tenant), down)
	})
	t.Run("a Tender cannot be purged", func(t *testing.T) {
		r := newDJRig(t)
		r.destr.EXPECT().TenderIDs(gomock.Any(), r.tenant, uuid.Nil, gomock.Any()).Return([]uuid.UUID{uuid.New()}, nil)
		r.destr.EXPECT().PurgeTender(gomock.Any(), r.tenant, gomock.Any()).Return(nil, false, down)
		err := r.job.deleteRows(ctx, r.tenant)
		require.ErrorIs(t, err, down)
		assert.Contains(t, err.Error(), "purge tender")
	})
}

func TestDepartureReadsTheNextPageOfTendersWhenThePageWasFull(t *testing.T) {
	r := newDJRig(t)
	full := make([]uuid.UUID, departureTenders)
	for i := range full {
		full[i] = uuid.New()
	}
	last := full[len(full)-1]
	purged := 0
	r.destr.EXPECT().TenderIDs(gomock.Any(), r.tenant, uuid.Nil, gomock.Any()).Return(full, nil)
	r.destr.EXPECT().TenderIDs(gomock.Any(), r.tenant, last, gomock.Any()).Return(nil, nil)
	r.destr.EXPECT().PurgeTender(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(func(context.Context, uuid.UUID, uuid.UUID) (map[string]int64, bool, error) {
		purged++
		return nil, true, nil
	}).Times(departureTenders)
	r.destr.EXPECT().PurgeTenantRows(gomock.Any(), r.tenant).Return(nil, nil)
	require.NoError(t, r.job.deleteRows(context.Background(), r.tenant))
	assert.Equal(t, departureTenders, purged)
}

// registered runs step 1 so the rig's register holds the tenant's two rows, then clears what the step recorded.
func (r *djRig) registered() {
	r.tt.Helper()
	_, err := r.job.step(context.Background(), destroying(r.tenant, 0), 1)
	require.NoError(r.tt, err)
	r.calls, r.events = nil, nil
}

// eventsOf is the queued events of the type.
func (r *djRig) eventsOf(typ string) []port.Event {
	var out []port.Event
	for _, e := range r.events {
		if e.Type == typ {
			out = append(out, e)
		}
	}
	return out
}

func TestDepartureDestroyKeysRefusesARegisterThatIsNotThisDeparturesTwoRows(t *testing.T) {
	other := uuid.New()
	foreign := djRow(uuid.New(), lifecycle.KeyPurposeDocuments)
	elsewhere := djRow(uuid.New(), lifecycle.KeyPurposeDocuments)
	elsewhere.TenantID = other
	reauthorised := djRow(uuid.New(), lifecycle.KeyPurposeDocuments)
	reauthorised.AuthorizedBy = uuid.New()
	cases := map[string]func(tenant uuid.UUID) []lifecycle.KeyDestruction{
		"no rows": func(uuid.UUID) []lifecycle.KeyDestruction { return nil },
		"one row": func(tenant uuid.UUID) []lifecycle.KeyDestruction {
			return []lifecycle.KeyDestruction{djRow(tenant, lifecycle.KeyPurposeRecords)}
		},
		"three rows": func(tenant uuid.UUID) []lifecycle.KeyDestruction {
			return []lifecycle.KeyDestruction{djRow(tenant, lifecycle.KeyPurposeRecords), djRow(tenant, lifecycle.KeyPurposeDocuments), foreign}
		},
		"a row of another tenant": func(tenant uuid.UUID) []lifecycle.KeyDestruction {
			return []lifecycle.KeyDestruction{djRow(tenant, lifecycle.KeyPurposeRecords), elsewhere}
		},
		"a row another event authorised": func(tenant uuid.UUID) []lifecycle.KeyDestruction {
			reauthorised.TenantID = tenant
			return []lifecycle.KeyDestruction{djRow(tenant, lifecycle.KeyPurposeRecords), reauthorised}
		},
	}
	for name, rows := range cases {
		t.Run(name, func(t *testing.T) {
			r := newDJRig(t)
			r.destr.EXPECT().TenantKeyDestructions(gomock.Any(), r.tenant).Return(rows(r.tenant), nil)
			// The key destroyer has no expectation, so a Destroy call fails the test (§19.6 step 4).
			require.ErrorIs(t, r.job.destroyKeys(context.Background(), destroying(r.tenant, 3)), errRegisterMismatch)
		})
	}
}

func TestDepartureDestroyKeysRefusesWithNoAuthorisingEvent(t *testing.T) {
	r := newDJRig(t)
	d := destroying(r.tenant, 3)
	d.PurgedEventID = nil
	// Neither the register nor the destroyer has an expectation.
	require.ErrorIs(t, r.job.destroyKeys(context.Background(), d), errNoAuthorisingEvent)
}

func TestDepartureDestroyKeysRecordsBothConfirmationsAndAnnouncesEachKey(t *testing.T) {
	r := newDJRig(t)
	r.destruction()
	r.registered()
	require.NoError(t, r.job.destroyKeys(context.Background(), destroying(r.tenant, 3)))

	assert.Equal(t, []keyAttempt{
		{r.rows[0].ID, djConfirmedAt, lifecycle.KeyResultConfirmed, ""},
		{r.rows[1].ID, djConfirmedAt, lifecycle.KeyResultAlreadyAbsent, ""},
	}, r.keyAttempts, "the confirmation time is the library's, and a key already absent counts as deleted")
	announced := r.eventsOf(lifecycle.EventTenantKeyDestroyed)
	require.Len(t, announced, 2, "one TenderTenantKeyDestroyed per key (§6.2.1.19)")
	ids := r.outboxIDs[lifecycle.EventTenantKeyDestroyed]
	for i, row := range r.rows {
		assert.Equal(t, lifecycle.KeyDestroyedRowEvent(row, djConfirmedAt), announced[i].Payload)
		assert.Equal(t, row.KeyName, announced[i].Subject)
		require.NotNil(t, row.DestroyedEvent)
		assert.Equal(t, ids[i], *row.DestroyedEvent, "the row names its own event")
	}
	assert.Equal(t, []string{
		"destroy keys", "record attempt records", "record attempt documents",
		"enqueue TenderTenantKeyDestroyed", "set destroyed event records", "enqueue TenderTenantKeyDestroyed", "set destroyed event documents",
	}, r.calls)
}

func TestDepartureDestroyKeysStopsAtAKeyThatFailsAndResumesAtIt(t *testing.T) {
	r := newDJRig(t)
	r.destruction()
	r.registered()
	down := errors.New("key store down")
	r.destroyFn = func(rows []lifecycle.KeyDestruction) ([]lifecycle.KeyOutcome, error) {
		out := djOutcomes(rows)
		out[1] = lifecycle.KeyOutcome{RowID: rows[1].ID, ErrClass: "engine_unavailable", Err: down}
		return out, down
	}
	require.ErrorIs(t, r.job.destroyKeys(context.Background(), destroying(r.tenant, 3)), down)

	assert.Equal(t, []keyAttempt{
		{r.rows[0].ID, djConfirmedAt, lifecycle.KeyResultConfirmed, ""},
		{r.rows[1].ID, r.job.now(), lifecycle.KeyResultFailed, "engine_unavailable"},
	}, r.keyAttempts, "the first key stays confirmed; the failed one is dated by the job's clock")
	assert.Empty(t, r.eventsOf(lifecycle.EventTenantKeyDestroyed), "no key is announced until both are confirmed")
	require.NotNil(t, r.rows[0].DestroyedAt)
	assert.Nil(t, r.rows[1].DestroyedAt)

	r.destroyFn = nil
	require.NoError(t, r.job.destroyKeys(context.Background(), destroying(r.tenant, 3)))
	assert.Len(t, r.eventsOf(lifecycle.EventTenantKeyDestroyed), 2)
	assert.True(t, r.rows[0].DestroyedAt.Equal(djConfirmedAt), "a later confirmation does not move the first date")
}

func TestDepartureDestroyKeysRecordsNothingForAKeyNotReached(t *testing.T) {
	r := newDJRig(t)
	r.destruction()
	r.registered()
	down := errors.New("key store down")
	r.destroyFn = func(rows []lifecycle.KeyDestruction) ([]lifecycle.KeyOutcome, error) {
		return []lifecycle.KeyOutcome{{RowID: rows[0].ID, ErrClass: "access_denied", Err: down}, {RowID: rows[1].ID}}, down
	}
	require.ErrorIs(t, r.job.destroyKeys(context.Background(), destroying(r.tenant, 3)), down)
	assert.Equal(t, []keyAttempt{{r.rows[0].ID, r.job.now(), lifecycle.KeyResultFailed, "access_denied"}}, r.keyAttempts)
}

func TestDepartureDestroyKeysDoesNotAnnounceAKeyTwice(t *testing.T) {
	r := newDJRig(t)
	r.destruction()
	r.registered()
	named := uuid.New()
	r.rows[0].DestroyedEvent = &named
	require.NoError(t, r.job.destroyKeys(context.Background(), destroying(r.tenant, 3)))
	announced := r.eventsOf(lifecycle.EventTenantKeyDestroyed)
	require.Len(t, announced, 1, "the erasure key's event was already queued by an earlier run")
	assert.Equal(t, "document-key", announced[0].Subject)
	assert.Equal(t, named, *r.rows[0].DestroyedEvent)
	assert.NotContains(t, r.calls, "set destroyed event records")
}

func TestDepartureDestroyKeysAnswersAFailureOfEachStoreCall(t *testing.T) {
	down := errors.New("db down")
	ctx := context.Background()
	// register returns the two rows before the destroy and the same rows confirmed after it.
	register := func(t *testing.T) (*djRig, []lifecycle.KeyDestruction, []lifecycle.KeyDestruction) {
		r := newDJRig(t)
		confirmed := djConfirmedRows(r.tenant)
		pending := slices.Clone(confirmed)
		for i := range pending {
			pending[i].DestroyedAt = nil
		}
		return r, pending, confirmed
	}
	destroyed := func(r *djRig, pending []lifecycle.KeyDestruction) {
		r.destr.EXPECT().TenantKeyDestructions(gomock.Any(), r.tenant).Return(pending, nil)
		r.keys.EXPECT().Destroy(gomock.Any(), r.tenant, pending).Return(djOutcomes(pending), nil)
		r.destr.EXPECT().RecordKeyAttempt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(2)
	}
	t.Run("the register cannot be read", func(t *testing.T) {
		r := newDJRig(t)
		r.destr.EXPECT().TenantKeyDestructions(gomock.Any(), r.tenant).Return(nil, down)
		require.ErrorIs(t, r.job.destroyKeys(ctx, destroying(r.tenant, 3)), down)
	})
	t.Run("an attempt cannot be recorded", func(t *testing.T) {
		r, pending, _ := register(t)
		r.destr.EXPECT().TenantKeyDestructions(gomock.Any(), r.tenant).Return(pending, nil)
		r.keys.EXPECT().Destroy(gomock.Any(), r.tenant, pending).Return(djOutcomes(pending), nil)
		r.destr.EXPECT().RecordKeyAttempt(gomock.Any(), pending[0].ID, djConfirmedAt, lifecycle.KeyResultConfirmed, "").Return(down)
		require.ErrorIs(t, r.job.destroyKeys(ctx, destroying(r.tenant, 3)), down, "the second key's attempt is not recorded after the first failed")
	})
	t.Run("an attempt cannot be recorded beside a destroy error", func(t *testing.T) {
		r, pending, _ := register(t)
		boom := errors.New("key store down")
		r.destr.EXPECT().TenantKeyDestructions(gomock.Any(), r.tenant).Return(pending, nil)
		r.keys.EXPECT().Destroy(gomock.Any(), r.tenant, pending).Return(djOutcomes(pending)[:1], boom)
		r.destr.EXPECT().RecordKeyAttempt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(down)
		err := r.job.destroyKeys(ctx, destroying(r.tenant, 3))
		require.ErrorIs(t, err, down)
		require.ErrorIs(t, err, boom)
	})
	t.Run("the register cannot be read after the destroy", func(t *testing.T) {
		r, pending, _ := register(t)
		destroyed(r, pending)
		r.destr.EXPECT().TenantKeyDestructions(gomock.Any(), r.tenant).Return(nil, down)
		require.ErrorIs(t, r.job.destroyKeys(ctx, destroying(r.tenant, 3)), down)
	})
	t.Run("a row is still unconfirmed after the destroy", func(t *testing.T) {
		r, pending, _ := register(t)
		destroyed(r, pending)
		r.destr.EXPECT().TenantKeyDestructions(gomock.Any(), r.tenant).Return(pending, nil)
		require.ErrorIs(t, r.job.destroyKeys(ctx, destroying(r.tenant, 3)), errRegisterMismatch, "nothing is announced for a key the register does not show absent")
	})
	t.Run("an event cannot be queued", func(t *testing.T) {
		r, pending, confirmed := register(t)
		destroyed(r, pending)
		r.destr.EXPECT().TenantKeyDestructions(gomock.Any(), r.tenant).Return(confirmed, nil)
		outbox := mocks.NewMockOutbox(gomock.NewController(t))
		outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(down)
		r.job.d.Outbox = outbox
		require.ErrorIs(t, r.job.destroyKeys(ctx, destroying(r.tenant, 3)), down)
	})
	t.Run("the event's envelope cannot be read", func(t *testing.T) {
		r, pending, confirmed := register(t)
		destroyed(r, pending)
		r.destr.EXPECT().TenantKeyDestructions(gomock.Any(), r.tenant).Return(confirmed, nil)
		r.destr.EXPECT().LastOutboxEvent(gomock.Any(), r.tenant, lifecycle.EventTenantKeyDestroyed).Return(uuid.Nil, down)
		require.ErrorIs(t, r.job.destroyKeys(ctx, destroying(r.tenant, 3)), down)
	})
	t.Run("the event cannot be named on the row", func(t *testing.T) {
		r, pending, confirmed := register(t)
		destroyed(r, pending)
		r.destr.EXPECT().TenantKeyDestructions(gomock.Any(), r.tenant).Return(confirmed, nil)
		r.destr.EXPECT().LastOutboxEvent(gomock.Any(), r.tenant, lifecycle.EventTenantKeyDestroyed).Return(uuid.New(), nil)
		r.destr.EXPECT().SetKeyDestroyedEvent(gomock.Any(), confirmed[0].ID, gomock.Any()).Return(false, down)
		require.ErrorIs(t, r.job.destroyKeys(ctx, destroying(r.tenant, 3)), down)
	})
}

func TestDepartureStopsThePeerDeletionsAtTheFirstFailure(t *testing.T) {
	for failing, called := range map[string][]string{
		"delete domain profile":  {"delete domain profile"},
		"delete company records": {"delete domain profile", "delete company records"},
	} {
		t.Run(failing, func(t *testing.T) {
			r := newDJRig(t)
			r.failAt = failing
			_, err := r.job.step(context.Background(), destroying(r.tenant, 1), 2)
			require.ErrorContains(t, err, failing+" failed")
			assert.Equal(t, called, r.calls, "a later peer is left for the next run")
		})
	}
}
