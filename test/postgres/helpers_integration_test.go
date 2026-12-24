//go:build integration

package postgres_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/migrate"
	platformseal "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/seal"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/db/migrations"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	domainseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	commercialmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/commercial"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	sealingmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/sealing"
	portseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/sealing"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const migrationCount = 1

// dbNow reads the database's own clock. A time the database set (now(), a default, a lease) is compared with this
// clock and never with the test host's, which can differ from the container's.
func dbNow(t *testing.T) time.Time {
	t.Helper()
	var now time.Time
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT clock_timestamp()`).Scan(&now))
	return now
}

// assertDBTimeBetween checks that a time the database set from now() during a call lies between the database's clock
// read before the call and read after it, each moved by the offset the code adds.
func assertDBTimeBetween(t *testing.T, before, after time.Time, offset time.Duration, got time.Time, msg string) {
	t.Helper()
	assert.False(t, got.Before(before.Add(offset)), "%s: %v is before %v", msg, got, before.Add(offset))
	assert.False(t, got.After(after.Add(offset)), "%s: %v is after %v", msg, got, after.Add(offset))
}

func downRunner(dsn string) (func(context.Context) error, error) {
	r := &migrate.Runner{FS: migrations.FS, DSN: dsn}
	return func(ctx context.Context) error { return r.Down(ctx, migrationCount) }, nil
}

// lockHook runs a function once just before a transaction takes the Tender row lock, which is the point where a
// concurrent writer can slip in between a service's reads and its locked checks (LLD §10.2). locks counts the lock calls.
type lockHook struct {
	portlc.TenderAccess
	before func()
	locks  int
}

func (h *lockHook) Lock(ctx context.Context, tenantID, tenderID uuid.UUID) (lifecycle.Tender, error) {
	h.locks++
	if f := h.before; f != nil {
		h.before = nil
		f()
	}
	return h.TenderAccess.Lock(ctx, tenantID, tenderID)
}

// errInjected is the failure a faults wrapper returns from the call it is told to fail.
var errInjected = errors.New("injected failure")

// faults wraps the ports of a service built over real stores so that one numbered call fails, for the failure paths
// of §10.1 rule 3: a failed store or peer call returns its error and the transaction it ran in writes nothing.
type faults struct {
	mu     sync.Mutex
	counts map[string]int
	calls  []faultCall
	target string
	// armed is set by sweepFailures just before the operation runs, so the calls of a scenario's own setup are neither
	// counted nor failed.
	armed bool
}

// faultCall is one call made through a wrapped port: its name and number ("seal.InsertDecision#2") and whether it ran
// inside a transaction.
type faultCall struct {
	id   string
	inTx bool
}

func newFaults() *faults { return &faults{counts: map[string]int{}} }

func (f *faults) hit(ctx context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.armed {
		return nil
	}
	f.counts[key]++
	id := fmt.Sprintf("%s#%d", key, f.counts[key])
	_, inTx := postgres.TxFrom(ctx)
	f.calls = append(f.calls, faultCall{id: id, inTx: inTx})
	if id == f.target {
		return errInjected
	}
	return nil
}

// wrapped returns real itself when f is nil. Otherwise it returns a mock of the port I, made by ctor (a generated
// NewMock function), whose every method calls real, except that the call the faults are told to fail returns
// errInjected with zero values. A method that takes no context or returns no error always passes through.
func wrapped[I any](t *testing.T, f *faults, name string, ctor any, real I) I {
	t.Helper()
	if f == nil {
		return real
	}
	return wrapPort(t, f, name, reflect.TypeFor[I](), ctor, reflect.ValueOf(real)).Interface().(I)
}

// wrapPort is wrapped for a port known by its type.
func wrapPort(t *testing.T, f *faults, name string, it reflect.Type, ctor any, real reflect.Value) reflect.Value {
	t.Helper()
	mv := reflect.ValueOf(ctor).Call([]reflect.Value{reflect.ValueOf(gomock.NewController(t))})[0]
	recorder := mv.MethodByName("EXPECT").Call(nil)[0]
	errType := reflect.TypeFor[error]()
	ctxType := reflect.TypeFor[context.Context]()
	for i := 0; i < it.NumMethod(); i++ {
		m := it.Method(i)
		ft := m.Type
		anys := make([]reflect.Value, ft.NumIn())
		for j := range anys {
			anys[j] = reflect.ValueOf(gomock.Any())
		}
		call := recorder.MethodByName(m.Name).Call(anys)[0].Interface().(*gomock.Call)
		target := real.MethodByName(m.Name)
		key := name + "." + m.Name
		canFail := ft.NumOut() > 0 && ft.Out(ft.NumOut()-1) == errType && ft.NumIn() > 0 && ft.In(0) == ctxType
		fn := reflect.MakeFunc(ft, func(in []reflect.Value) []reflect.Value {
			if canFail {
				if err := f.hit(in[0].Interface().(context.Context), key); err != nil {
					out := make([]reflect.Value, ft.NumOut())
					for j := range out {
						out[j] = reflect.Zero(ft.Out(j))
					}
					out[len(out)-1] = reflect.ValueOf(&err).Elem()
					return out
				}
			}
			if ft.IsVariadic() {
				return target.CallSlice(in)
			}
			return target.Call(in)
		})
		call.AnyTimes().DoAndReturn(fn.Interface())
	}
	return mv
}

// faultDeps wraps every port field of a service's dependencies struct (a pointer) that has a generated mock, each
// named by its field, so that the numbered call of any of them fails. A nil field and a field of another kind stay.
func faultDeps(t *testing.T, f *faults, deps any) {
	t.Helper()
	v := reflect.ValueOf(deps).Elem()
	for i := 0; i < v.NumField(); i++ {
		field := v.Field(i)
		if field.Kind() != reflect.Interface || field.IsNil() || !field.CanSet() {
			continue
		}
		ctor, ok := portMocks[field.Type()]
		if !ok {
			continue
		}
		field.Set(wrapPort(t, f, v.Type().Field(i).Name, field.Type(), ctor, field.Elem()))
	}
}

// portMocks is the generated mock constructor of each port the services depend on.
var portMocks = map[reflect.Type]any{
	reflect.TypeFor[port.Anchors]():                 mocks.NewMockAnchors,
	reflect.TypeFor[port.DepartmentDirectory]():     mocks.NewMockDepartmentDirectory,
	reflect.TypeFor[port.Encrypter]():               mocks.NewMockEncrypter,
	reflect.TypeFor[port.EntitlementSource]():       mocks.NewMockEntitlementSource,
	reflect.TypeFor[port.EvidenceLog]():             mocks.NewMockEvidenceLog,
	reflect.TypeFor[port.EvidencePartitions]():      mocks.NewMockEvidencePartitions,
	reflect.TypeFor[port.Grants]():                  mocks.NewMockGrants,
	reflect.TypeFor[port.IdempotencyStore]():        mocks.NewMockIdempotencyStore,
	reflect.TypeFor[port.IntegrityClaims]():         mocks.NewMockIntegrityClaims,
	reflect.TypeFor[port.IntegrityStore]():          mocks.NewMockIntegrityStore,
	reflect.TypeFor[port.KeyService]():              mocks.NewMockKeyService,
	reflect.TypeFor[port.ObjectStore]():             mocks.NewMockObjectStore,
	reflect.TypeFor[port.OnceOutbox]():              mocks.NewMockOnceOutbox,
	reflect.TypeFor[port.Outbox]():                  mocks.NewMockOutbox,
	reflect.TypeFor[port.PDFSealer]():               mocks.NewMockPDFSealer,
	reflect.TypeFor[port.ProfileSource]():           mocks.NewMockProfileSource,
	reflect.TypeFor[port.RetentionObjects]():        mocks.NewMockRetentionObjects,
	reflect.TypeFor[port.RiskRecompute]():           mocks.NewMockRiskRecompute,
	reflect.TypeFor[port.SealedListing]():           mocks.NewMockSealedListing,
	reflect.TypeFor[port.SealedObjects]():           mocks.NewMockSealedObjects,
	reflect.TypeFor[port.Signatures]():              mocks.NewMockSignatures,
	reflect.TypeFor[port.SigningKeys]():             mocks.NewMockSigningKeys,
	reflect.TypeFor[port.StaleClaimer]():            mocks.NewMockStaleClaimer,
	reflect.TypeFor[port.StaleRepair]():             mocks.NewMockStaleRepair,
	reflect.TypeFor[port.SystemDepartments]():       mocks.NewMockSystemDepartments,
	reflect.TypeFor[port.Timestamps]():              mocks.NewMockTimestamps,
	reflect.TypeFor[port.Transactor]():              mocks.NewMockTransactor,
	reflect.TypeFor[portlc.AddendumFlagger]():       lifecyclemocks.NewMockAddendumFlagger,
	reflect.TypeFor[portlc.BindingStore]():          lifecyclemocks.NewMockBindingStore,
	reflect.TypeFor[portlc.DeadlineMetrics]():       lifecyclemocks.NewMockDeadlineMetrics,
	reflect.TypeFor[portlc.DeadlineStore]():         lifecyclemocks.NewMockDeadlineStore,
	reflect.TypeFor[portlc.DecisionMoves]():         lifecyclemocks.NewMockDecisionMoves,
	reflect.TypeFor[portlc.DecisionStepReplay]():    lifecyclemocks.NewMockDecisionStepReplay,
	reflect.TypeFor[portlc.EngineStore]():           lifecyclemocks.NewMockEngineStore,
	reflect.TypeFor[portlc.ExtractionTrigger]():     lifecyclemocks.NewMockExtractionTrigger,
	reflect.TypeFor[portlc.Extractions]():           lifecyclemocks.NewMockExtractions,
	reflect.TypeFor[portlc.FailureRecorder]():       lifecyclemocks.NewMockFailureRecorder,
	reflect.TypeFor[portlc.FailureStore]():          lifecyclemocks.NewMockFailureStore,
	reflect.TypeFor[portlc.GenericStages]():         lifecyclemocks.NewMockGenericStages,
	reflect.TypeFor[portlc.GrantAdmin]():            lifecyclemocks.NewMockGrantAdmin,
	reflect.TypeFor[portlc.InstanceReader]():        lifecyclemocks.NewMockInstanceReader,
	reflect.TypeFor[portlc.KeyDates]():              lifecyclemocks.NewMockKeyDates,
	reflect.TypeFor[portlc.NodeCompleter]():         lifecyclemocks.NewMockNodeCompleter,
	reflect.TypeFor[portlc.ResponseMoves]():         lifecyclemocks.NewMockResponseMoves,
	reflect.TypeFor[portlc.RestoreStore]():          lifecyclemocks.NewMockRestoreStore,
	reflect.TypeFor[portlc.RetentionStore]():        lifecyclemocks.NewMockRetentionStore,
	reflect.TypeFor[portlc.StepActions]():           lifecyclemocks.NewMockStepActions,
	reflect.TypeFor[portlc.Store]():                 lifecyclemocks.NewMockStore,
	reflect.TypeFor[portlc.SubmissionMoves]():       lifecyclemocks.NewMockSubmissionMoves,
	reflect.TypeFor[portlc.TenderAccess]():          lifecyclemocks.NewMockTenderAccess,
	reflect.TypeFor[portlc.WorkflowCatalog]():       lifecyclemocks.NewMockWorkflowCatalog,
	reflect.TypeFor[portlc.WorkflowEngine]():        lifecyclemocks.NewMockWorkflowEngine,
	reflect.TypeFor[portauth.ApprovalHandoff]():     authoringmocks.NewMockApprovalHandoff,
	reflect.TypeFor[portauth.Artifacts]():           authoringmocks.NewMockArtifacts,
	reflect.TypeFor[portauth.GapTerms]():            authoringmocks.NewMockGapTerms,
	reflect.TypeFor[portauth.Generation]():          authoringmocks.NewMockGeneration,
	reflect.TypeFor[portauth.KeySupplier]():         authoringmocks.NewMockKeySupplier,
	reflect.TypeFor[portauth.OwnedNodes]():          authoringmocks.NewMockOwnedNodes,
	reflect.TypeFor[portauth.Principals]():          authoringmocks.NewMockPrincipals,
	reflect.TypeFor[portauth.ReadStore]():           authoringmocks.NewMockReadStore,
	reflect.TypeFor[portauth.RequiredDocuments]():   authoringmocks.NewMockRequiredDocuments,
	reflect.TypeFor[portauth.RoledDeliverables]():   authoringmocks.NewMockRoledDeliverables,
	reflect.TypeFor[portauth.StageDeliverables]():   authoringmocks.NewMockStageDeliverables,
	reflect.TypeFor[portauth.Store]():               authoringmocks.NewMockStore,
	reflect.TypeFor[portauth.SubmissionHooks]():     authoringmocks.NewMockSubmissionHooks,
	reflect.TypeFor[portdoc.AddendumAcknowledger](): documentsmocks.NewMockAddendumAcknowledger,
	reflect.TypeFor[portdoc.AddendumStore]():        documentsmocks.NewMockAddendumStore,
	reflect.TypeFor[portdoc.ArchiveStore]():         documentsmocks.NewMockArchiveStore,
	reflect.TypeFor[portdoc.AuthoringHooks]():       documentsmocks.NewMockAuthoringHooks,
	reflect.TypeFor[portdoc.CitedMarker]():          documentsmocks.NewMockCitedMarker,
	reflect.TypeFor[portdoc.EncryptionStore]():      documentsmocks.NewMockEncryptionStore,
	reflect.TypeFor[portdoc.ExtractionReader]():     documentsmocks.NewMockExtractionReader,
	reflect.TypeFor[portdoc.Extractor]():            documentsmocks.NewMockExtractor,
	reflect.TypeFor[portdoc.IngestStore]():          documentsmocks.NewMockIngestStore,
	reflect.TypeFor[portdoc.Ingestion]():            documentsmocks.NewMockIngestion,
	reflect.TypeFor[portdoc.KeyDependents]():        documentsmocks.NewMockKeyDependents,
	reflect.TypeFor[portdoc.KeyReader]():            documentsmocks.NewMockKeyReader,
	reflect.TypeFor[portdoc.KeyStore]():             documentsmocks.NewMockKeyStore,
	reflect.TypeFor[portdoc.PurgeStore]():           documentsmocks.NewMockPurgeStore,
	reflect.TypeFor[portdoc.ReturnableReader]():     documentsmocks.NewMockReturnableReader,
	reflect.TypeFor[portdoc.RoleStore]():            documentsmocks.NewMockRoleStore,
	reflect.TypeFor[portdoc.Store]():                documentsmocks.NewMockStore,
	reflect.TypeFor[portdoc.VersionWriter]():        documentsmocks.NewMockVersionWriter,
	reflect.TypeFor[portseal.ArtifactStore]():       sealingmocks.NewMockArtifactStore,
	reflect.TypeFor[portseal.DecisionStore]():       sealingmocks.NewMockDecisionStore,
	reflect.TypeFor[portseal.DurabilityStore]():     sealingmocks.NewMockDurabilityStore,
	reflect.TypeFor[portseal.References]():          sealingmocks.NewMockReferences,
	reflect.TypeFor[portseal.ResponseStore]():       sealingmocks.NewMockResponseStore,
	reflect.TypeFor[portseal.RiskScorer]():          sealingmocks.NewMockRiskScorer,
	reflect.TypeFor[portseal.RiskStore]():           sealingmocks.NewMockRiskStore,
	reflect.TypeFor[portseal.SubmissionStore]():     sealingmocks.NewMockSubmissionStore,
	reflect.TypeFor[portcomm.ComplianceStore]():     commercialmocks.NewMockComplianceStore,
	reflect.TypeFor[portcomm.SettingsStore]():       commercialmocks.NewMockSettingsStore,
}

// tenderWrites counts the evidence entries and outbox events a Tender holds, for a failureScenario's writes.
func tenderWrites(t *testing.T, tender uuid.UUID) func() int {
	t.Helper()
	return func() int {
		var n int
		require.NoError(t, admin(t).QueryRow(context.Background(), `
			SELECT (SELECT count(*) FROM evidence_log WHERE chain_key = $1) + (SELECT count(*) FROM outbox_events WHERE ordering_key = $1::text)`,
			tender).Scan(&n))
		return n
	}
}

// failureScenario is one run of an operation over wrapped ports. run does the operation and returns its error;
// writes counts what the operation committed (evidence entries, outbox events), compared before and after a failed run.
type failureScenario struct {
	run    func() error
	writes func() int
	// steps marks an operation that commits in steps (a call-then-commit write, §10.3 rules 5 to 7): a failed later step
	// leaves what an earlier one committed, so the writes are not compared.
	steps bool
}

// sweepFailures runs a scenario once to record every call it makes through the wrapped ports, then once more for
// each recorded call with that call failing. Each failed run returns the injected error, or one built from it, and
// a call that ran inside a transaction leaves the writes where they were. absorbed names the calls whose failure the
// operation handles by design, with the reason; mapped names the calls whose failure the operation answers as an error
// code of its own. Both are keyed by call ("Store.InsertDecision#2"), by wrapped name and method ("Store.InsertDecision") or
// by the wrapped name alone ("Store").
func sweepFailures(t *testing.T, build func(t *testing.T, f *faults) failureScenario, absorbed map[string]string, mapped map[string]errcode.Code) {
	t.Helper()
	f := newFaults()
	first := build(t, f)
	f.armed = true
	require.NoError(t, first.run(), "the recording run must succeed")
	recorded := append([]faultCall(nil), f.calls...)
	require.NotEmpty(t, recorded)
	seen := map[string]bool{}
	for _, c := range recorded {
		if seen[c.id] {
			continue
		}
		seen[c.id] = true
		name := strings.SplitN(c.id, "#", 2)[0]
		t.Run(c.id, func(t *testing.T) {
			f := newFaults()
			f.target = c.id
			s := build(t, f)
			before := s.writes()
			f.armed = true
			err := s.run()
			for _, key := range []string{c.id, name, strings.SplitN(name, ".", 2)[0]} {
				if _, ok := absorbed[key]; ok {
					return
				}
				if code, ok := mapped[key]; ok {
					e, isCode := errcode.As(err)
					require.True(t, isCode, "the failure of %s answers an error code, got %v", c.id, err)
					assert.Equal(t, code, e.Code, "the failure of %s", c.id)
					return
				}
			}
			require.ErrorIs(t, err, errInjected, "the failure of %s is returned", c.id)
			if c.inTx && !s.steps {
				assert.Equal(t, before, s.writes(), "the transaction of %s wrote nothing", c.id)
			}
		})
	}
}

// armedFaults makes one dependency call of a service fail. A dependency is wrapped by faulty: every call reaches the real
// implementation until the armed call, which fails with err without reaching it. calls counts the calls that can
// fail (those with an error result) in the order the service makes them.
type armedFaults struct {
	ctrl   *gomock.Controller
	err    error
	mu     sync.Mutex
	armed  int
	calls  int
	fired  string
	except map[string]bool
}

func newArmedFaults(t *testing.T) *armedFaults {
	t.Helper()
	return &armedFaults{ctrl: gomock.NewController(t), err: errors.New("injected dependency failure"), except: map[string]bool{}}
}

// spare keeps the named calls (Label.Method) out of the sweep, for a call that is meant to be swallowed or that runs
// after the commit.
func (f *armedFaults) spare(names ...string) {
	for _, n := range names {
		f.except[n] = true
	}
}

func (f *armedFaults) arm(call int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.armed, f.calls, f.fired = call, 0, ""
}

func (f *armedFaults) hit(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.except[name] {
		return false
	}
	f.calls++
	if f.calls == f.armed {
		f.fired = name
		return true
	}
	return false
}

func (f *armedFaults) result() (name string, fired bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fired, f.fired != ""
}

var errorType = reflect.TypeFor[error]()

// faulty returns a dependency of type T that forwards every call to real and fails the armed one. It is built on the
// generated mock of the interface, whose recorder takes a delegating function for every method.
func faulty[T any](f *armedFaults, label string, mock T, real T) T {
	mv, rv := reflect.ValueOf(mock), reflect.ValueOf(real)
	rec := mv.MethodByName("EXPECT").Call(nil)[0]
	for i := 0; i < mv.Type().NumMethod(); i++ {
		name := mv.Type().Method(i).Name
		expect := rec.MethodByName(name)
		if !expect.IsValid() {
			continue
		}
		ft := mv.Method(i).Type()
		canFail := ft.NumOut() > 0 && ft.Out(ft.NumOut()-1) == errorType
		target := rv.MethodByName(name)
		forward := reflect.MakeFunc(ft, func(in []reflect.Value) []reflect.Value {
			if canFail && f.hit(label+"."+name) {
				out := make([]reflect.Value, ft.NumOut())
				for j := range out {
					out[j] = reflect.Zero(ft.Out(j))
				}
				fail := reflect.New(errorType).Elem()
				fail.Set(reflect.ValueOf(f.err))
				out[len(out)-1] = fail
				return out
			}
			if ft.IsVariadic() {
				return target.CallSlice(in)
			}
			return target.Call(in)
		})
		matchers := make([]reflect.Value, expect.Type().NumIn())
		for j := range matchers {
			matchers[j] = reflect.ValueOf(gomock.Any())
		}
		call := expect.Call(matchers)[0].Interface().(*gomock.Call)
		call.DoAndReturn(forward.Interface()).AnyTimes()
	}
	return mock
}

var digestConns sync.Map

// digestConn is the one administrator connection a test reads its digests with, so a sweep of many runs holds one
// connection and not one per reading.
func digestConn(t *testing.T) *pgx.Conn {
	t.Helper()
	if c, ok := digestConns.Load(t); ok {
		return c.(*pgx.Conn)
	}
	c := admin(t)
	digestConns.Store(t, c)
	t.Cleanup(func() { digestConns.Delete(t) })
	return c
}

var tenantTables struct {
	once sync.Once
	list []string
}

// tenantRows digests every row of the tenant in every table that has a tenant column, so that two readings are equal
// exactly when nothing of the tenant was written, changed or removed between them. The idempotency keys are left out:
// a key claimed before a peer call stays claimed, and a key that answered before a later step failed stays answered,
// both on purpose (§8.6, §7.3.7 step 4).
func tenantRows(t *testing.T, tenant uuid.UUID) map[string]string {
	t.Helper()
	conn := digestConn(t)
	tenantTables.once.Do(func() {
		rows, err := conn.Query(context.Background(), `SELECT c.relname FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace AND n.nspname = 'public'
			JOIN pg_attribute a ON a.attrelid = c.oid AND a.attname = 'tenant_id' AND NOT a.attisdropped
			WHERE c.relkind IN ('r', 'p') AND NOT c.relispartition AND c.relname <> 'idempotency_key' ORDER BY c.relname`)
		require.NoError(t, err)
		defer rows.Close()
		for rows.Next() {
			var name string
			require.NoError(t, rows.Scan(&name))
			tenantTables.list = append(tenantTables.list, name)
		}
		require.NoError(t, rows.Err())
	})
	parts := make([]string, len(tenantTables.list))
	for i, table := range tenantTables.list {
		parts[i] = `SELECT '` + table + `', coalesce(md5(string_agg(x::text, '|' ORDER BY x::text)), '') FROM ` +
			pgx.Identifier{table}.Sanitize() + ` x WHERE tenant_id::text = $1`
	}
	rows, err := conn.Query(context.Background(), strings.Join(parts, " UNION ALL "), tenant.String())
	require.NoError(t, err)
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var table, digest string
		require.NoError(t, rows.Scan(&table, &digest))
		out[table] = digest
	}
	require.NoError(t, rows.Err())
	return out
}

// failEveryDependency runs op once for every dependency call it makes, failing that call each time. A run that meets
// the failure ends in the injected error and leaves the tenant's rows as they were; the first run that no failure
// reaches completes, and op must then succeed. Each run gets its own attempt number for the idempotency key it uses. It returns the calls that were failed in turn.
func failEveryDependency(t *testing.T, f *armedFaults, tenant uuid.UUID, op func(attempt int) error) []string {
	t.Helper()
	var failed []string
	before := tenantRows(t, tenant)
	for call := 1; call <= 400; call++ {
		f.arm(call)
		err := op(call)
		name, fired := f.result()
		f.arm(0)
		if !fired {
			require.NoError(t, err, "no call was failed, so the operation completes")
			return failed
		}
		failed = append(failed, name)
		require.Error(t, err, "a failed %s must refuse the operation", name)
		assert.ErrorIs(t, err, f.err, "a failed %s is the refusal's cause", name)
		after := tenantRows(t, tenant)
		for table, digest := range before {
			assert.Equal(t, digest, after[table], "a failed %s leaves nothing written to %s", name, table)
		}
	}
	require.Fail(t, "the operation made more than 400 dependency calls")
	return failed
}

// registerEnv is a review env whose Authoring also records supplied key fields through the documents module.
type registerEnv struct {
	*reviewEnv
	keys     *svcdoc.Keys
	outsider identity.Identity
	terms    *fixedTerms
}

// fixedTerms reports the gaps it holds as having their term present.
type fixedTerms struct{ present []uuid.UUID }

func (f *fixedTerms) Present(context.Context, uuid.UUID, uuid.UUID, []authoring.Gap) ([]uuid.UUID, error) {
	return f.present, nil
}

func newRegisterEnv(t *testing.T) *registerEnv {
	t.Helper()
	e := newReviewEnv(t)
	pool := tenantPool(t, postgres.RoleApp)
	prof, err := profile.Parse([]byte(`{"version":"7"}`))
	require.NoError(t, err)
	keys := svcdoc.NewKeys(postgres.NewTransactor(pool), svclc.NewGate(e.tenders), svclc.NewDates(pglc.NewStore(pool), postgres.NewOutbox()),
		pgdoc.NewStore(pool), fixedProfile{prof}, openCrypto{}, pgevidence.NewLog())
	terms := &fixedTerms{}
	e.deps = svcauth.Deps{
		Tx: postgres.NewTransactor(pool), Store: e.store, Reads: e.store, Tenders: svclc.NewGate(e.tenders), Engine: e.engine,
		Steps: e.engine, Failures: svclc.NewRecorder(pglc.NewStore(pool), pgevidence.NewLog(), "authoring"), Grants: e.grants,
		Profiles: e.profiles, Objects: e.objects, Crypto: openCrypto{}, Cache: e.cache, Evidence: pgevidence.NewLog(),
		Outbox: postgres.NewOutbox(), Writes: e.writes, Lease: 10 * time.Second, FileMaxBytes: 1 << 30,
		Artifacts: svcseal.NewArtifacts(pgseal.NewStore(pool), e.objects, openCrypto{}, pgevidence.NewLog()),
		Keys:      keys, Terms: terms, Citations: pgdoc.NewStore(pool),
	}
	e.svc = svcauth.New(e.deps)
	shared := uuid.New()
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET shared_department_ids = ARRAY[$2::uuid] WHERE id = $1`, e.tender, shared)
	require.NoError(t, err)
	return &registerEnv{
		reviewEnv: e, keys: keys, terms: terms,
		outsider: identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{shared: identity.LevelApprover}},
	}
}

func (e *registerEnv) insertGap(t *testing.T, source authoring.GapSource, subject string) authoring.Gap {
	t.Helper()
	id := uuid.New()
	b, err := json.Marshal(authoring.GapText{Description: "Missing " + subject + "."})
	require.NoError(t, err)
	sealed, _ := openCrypto{}.Encrypt(context.Background(), e.id.TenantID, "gap", id, b)
	_, err = admin(t).Exec(context.Background(), `INSERT INTO gap (id, tenant_id, tender_id, source, subject_key, protected)
		VALUES ($1, $2, $3, $4, $5, $6)`, id, e.id.TenantID, e.tender, string(source), subject, sealed)
	require.NoError(t, err)
	g, err := e.store.Gap(e.ctx, e.id.TenantID, e.tender, id)
	require.NoError(t, err)
	return g
}

// uncleanStates are the scan states a record refuses, with the answer to each (§7.2.22 step 18).
var uncleanStates = map[string]string{"pending": "DOCUMENT_SCAN_PENDING", "infected": "DOCUMENT_BLOCKED"}

// setScan puts a version in a scan state, whatever it holds now.
func setScan(t *testing.T, version uuid.UUID, state string) {
	t.Helper()
	_, err := unguarded(t).Exec(context.Background(), `UPDATE document_version SET scan_state = $2::document_scan_state,
		scan_completed_at = CASE WHEN $2 = 'pending' THEN NULL ELSE now() END WHERE id = $1`, version, state)
	require.NoError(t, err)
}

// afterCheck runs after once the first clean-files read of a record has passed, so a verdict lands before the
// record's transaction.
type afterCheck struct {
	*pgdoc.Store
	after func()
}

func (a *afterCheck) CheckCitable(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) error {
	err := a.Store.CheckCitable(ctx, tenantID, ids)
	a.fire(err)
	return err
}

func (a *afterCheck) Get(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error) {
	v, err := a.Store.Get(ctx, tenantID, versionID)
	a.fire(err)
	return v, err
}

func (a *afterCheck) fire(err error) {
	if f := a.after; f != nil && err == nil {
		a.after = nil
		f()
	}
}

func (e *registerEnv) resolve(id identity.Identity, key string, g authoring.Gap, in svcauth.GapResolution) (svcauth.GapView, error) {
	if in.RecordVersion == 0 {
		in.RecordVersion = g.RecordVersion
	}
	return e.svc.ResolveGap(e.ctx, id, &write.Key{Value: key, Fingerprint: key + in.Action}, e.tender, g.ID, in)
}

func (e *registerEnv) question(t *testing.T, key, text string) svcauth.ClarificationView {
	t.Helper()
	v, err := e.svc.CreateClarification(e.ctx, e.preparator, &write.Key{Value: key, Fingerprint: key}, e.tender,
		svcauth.NewClarification{Question: text, DepartmentID: &engDept})
	require.NoError(t, err)
	return v
}

func count(items []string, want string) int {
	n := 0
	for _, s := range items {
		if s == want {
			n++
		}
	}
	return n
}

func insertSubmission(t *testing.T, tenant, tender uuid.UUID, kind string, sent time.Time) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO submission_record (id, tenant_id, tender_id, kind, channel, sent_at,
		issued_by_subject_id, sealed_object_key, sealed_hash, seal_key_version, sealed_at)
		VALUES ($1, $2, $3, $4, 'email', $5, $6, 'k', 'h', 1, now())`, id, tenant, tender, kind, sent, uuid.New())
	require.NoError(t, err)
	return id
}

// sweepInSubtest runs failEveryDependency in a subtest, so that the connections its readings open close with the
// subtest and a long test stays within the database's connection limit.
func sweepInSubtest(t *testing.T, name string, f *armedFaults, tenant uuid.UUID, op func(attempt int) error) (failed []string) {
	t.Helper()
	t.Run(name, func(t *testing.T) { failed = failEveryDependency(t, f, tenant, op) })
	return failed
}

// sweepRefusal fails every dependency call of an operation that ends in a refusal, in a subtest. A failed call ends in
// the injected error with the tenant's rows as they were; the first run that no failure reaches ends in the refusal.
func sweepRefusal(t *testing.T, name string, f *armedFaults, tenant uuid.UUID, code string, op func(attempt int) error) (failed []string) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		before := tenantRows(t, tenant)
		for call := 1; call <= 200; call++ {
			f.arm(call)
			err := op(call)
			failedCall, fired := f.result()
			f.arm(0)
			if !fired {
				assert.Equal(t, code, codeName(t, err))
				return
			}
			failed = append(failed, failedCall)
			assert.ErrorIs(t, err, f.err, "a failed %s is the cause", failedCall)
			after := tenantRows(t, tenant)
			for table, digest := range before {
				assert.Equal(t, digest, after[table], "a failed %s writes nothing to %s", failedCall, table)
			}
		}
		require.Fail(t, "the operation made more than 200 dependency calls")
	})
	return failed
}

// recordSealer seals a record over fake keys and stamps as the library's record sealer does, without verifying the
// signature, which the fakes cannot make.
type recordSealer struct {
	keys   port.SigningKeys
	stamps port.Timestamps
}

func newRecordSealer(keys port.SigningKeys, stamps port.Timestamps) recordSealer {
	return recordSealer{keys: keys, stamps: stamps}
}

func (r recordSealer) Record(ctx context.Context, tenantID uuid.UUID, v any) (domainseal.Seal, error) {
	canonical, err := platformseal.Canonical(v)
	if err != nil {
		return domainseal.Seal{}, err
	}
	digest := sha256.Sum256(canonical)
	at := time.Now().UTC().Truncate(time.Microsecond)
	sig, version, err := r.keys.Sign(ctx, tenantID, 0, digest[:])
	if err != nil {
		return domainseal.Seal{}, err
	}
	token, _, err := r.stamps.Stamp(ctx, sig)
	if err != nil {
		return domainseal.Seal{}, err
	}
	return domainseal.Seal{Version: 1, Canonical: canonical, Hash: hex.EncodeToString(digest[:]), Signature: sig, KeyVersion: version, Token: token,
		TSAProfile: "platform", SealedAt: at}, nil
}
