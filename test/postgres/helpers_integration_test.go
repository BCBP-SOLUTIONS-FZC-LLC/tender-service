//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/migrate"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/db/migrations"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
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
	reflect.TypeFor[port.Anchors]():               mocks.NewMockAnchors,
	reflect.TypeFor[port.DepartmentDirectory]():   mocks.NewMockDepartmentDirectory,
	reflect.TypeFor[port.Encrypter]():             mocks.NewMockEncrypter,
	reflect.TypeFor[port.EntitlementSource]():     mocks.NewMockEntitlementSource,
	reflect.TypeFor[port.EvidenceLog]():           mocks.NewMockEvidenceLog,
	reflect.TypeFor[port.EvidencePartitions]():    mocks.NewMockEvidencePartitions,
	reflect.TypeFor[port.Grants]():                mocks.NewMockGrants,
	reflect.TypeFor[port.IdempotencyStore]():      mocks.NewMockIdempotencyStore,
	reflect.TypeFor[port.IntegrityClaims]():       mocks.NewMockIntegrityClaims,
	reflect.TypeFor[port.IntegrityStore]():        mocks.NewMockIntegrityStore,
	reflect.TypeFor[port.KeyService]():            mocks.NewMockKeyService,
	reflect.TypeFor[port.ObjectStore]():           mocks.NewMockObjectStore,
	reflect.TypeFor[port.OnceOutbox]():            mocks.NewMockOnceOutbox,
	reflect.TypeFor[port.Outbox]():                mocks.NewMockOutbox,
	reflect.TypeFor[port.PDFSealer]():             mocks.NewMockPDFSealer,
	reflect.TypeFor[port.ProfileSource]():         mocks.NewMockProfileSource,
	reflect.TypeFor[port.RetentionObjects]():      mocks.NewMockRetentionObjects,
	reflect.TypeFor[port.RiskRecompute]():         mocks.NewMockRiskRecompute,
	reflect.TypeFor[port.SealedListing]():         mocks.NewMockSealedListing,
	reflect.TypeFor[port.SealedObjects]():         mocks.NewMockSealedObjects,
	reflect.TypeFor[port.Signatures]():            mocks.NewMockSignatures,
	reflect.TypeFor[port.SigningKeys]():           mocks.NewMockSigningKeys,
	reflect.TypeFor[port.StaleClaimer]():          mocks.NewMockStaleClaimer,
	reflect.TypeFor[port.StaleRepair]():           mocks.NewMockStaleRepair,
	reflect.TypeFor[port.SystemDepartments]():     mocks.NewMockSystemDepartments,
	reflect.TypeFor[port.Timestamps]():            mocks.NewMockTimestamps,
	reflect.TypeFor[port.Transactor]():            mocks.NewMockTransactor,
	reflect.TypeFor[portlc.AddendumFlagger]():     lifecyclemocks.NewMockAddendumFlagger,
	reflect.TypeFor[portlc.BindingStore]():        lifecyclemocks.NewMockBindingStore,
	reflect.TypeFor[portlc.DeadlineMetrics]():     lifecyclemocks.NewMockDeadlineMetrics,
	reflect.TypeFor[portlc.DeadlineStore]():       lifecyclemocks.NewMockDeadlineStore,
	reflect.TypeFor[portlc.DecisionMoves]():       lifecyclemocks.NewMockDecisionMoves,
	reflect.TypeFor[portlc.DecisionStepReplay]():  lifecyclemocks.NewMockDecisionStepReplay,
	reflect.TypeFor[portlc.EngineStore]():         lifecyclemocks.NewMockEngineStore,
	reflect.TypeFor[portlc.ExtractionTrigger]():   lifecyclemocks.NewMockExtractionTrigger,
	reflect.TypeFor[portlc.Extractions]():         lifecyclemocks.NewMockExtractions,
	reflect.TypeFor[portlc.FailureRecorder]():     lifecyclemocks.NewMockFailureRecorder,
	reflect.TypeFor[portlc.FailureStore]():        lifecyclemocks.NewMockFailureStore,
	reflect.TypeFor[portlc.GenericStages]():       lifecyclemocks.NewMockGenericStages,
	reflect.TypeFor[portlc.GrantAdmin]():          lifecyclemocks.NewMockGrantAdmin,
	reflect.TypeFor[portlc.InstanceReader]():      lifecyclemocks.NewMockInstanceReader,
	reflect.TypeFor[portlc.KeyDates]():            lifecyclemocks.NewMockKeyDates,
	reflect.TypeFor[portlc.NodeCompleter]():       lifecyclemocks.NewMockNodeCompleter,
	reflect.TypeFor[portlc.ResponseMoves]():       lifecyclemocks.NewMockResponseMoves,
	reflect.TypeFor[portlc.RestoreStore]():        lifecyclemocks.NewMockRestoreStore,
	reflect.TypeFor[portlc.RetentionStore]():      lifecyclemocks.NewMockRetentionStore,
	reflect.TypeFor[portlc.StepActions]():         lifecyclemocks.NewMockStepActions,
	reflect.TypeFor[portlc.Store]():               lifecyclemocks.NewMockStore,
	reflect.TypeFor[portlc.SubmissionMoves]():     lifecyclemocks.NewMockSubmissionMoves,
	reflect.TypeFor[portlc.TenderAccess]():        lifecyclemocks.NewMockTenderAccess,
	reflect.TypeFor[portlc.WorkflowCatalog]():     lifecyclemocks.NewMockWorkflowCatalog,
	reflect.TypeFor[portlc.WorkflowEngine]():      lifecyclemocks.NewMockWorkflowEngine,
	reflect.TypeFor[portauth.ApprovalHandoff]():   authoringmocks.NewMockApprovalHandoff,
	reflect.TypeFor[portauth.Artifacts]():         authoringmocks.NewMockArtifacts,
	reflect.TypeFor[portauth.GapTerms]():          authoringmocks.NewMockGapTerms,
	reflect.TypeFor[portauth.Generation]():        authoringmocks.NewMockGeneration,
	reflect.TypeFor[portauth.KeySupplier]():       authoringmocks.NewMockKeySupplier,
	reflect.TypeFor[portauth.OwnedNodes]():        authoringmocks.NewMockOwnedNodes,
	reflect.TypeFor[portauth.Principals]():        authoringmocks.NewMockPrincipals,
	reflect.TypeFor[portauth.ReadStore]():         authoringmocks.NewMockReadStore,
	reflect.TypeFor[portauth.RequiredDocuments](): authoringmocks.NewMockRequiredDocuments,
	reflect.TypeFor[portauth.RoledDeliverables](): authoringmocks.NewMockRoledDeliverables,
	reflect.TypeFor[portauth.StageDeliverables](): authoringmocks.NewMockStageDeliverables,
	reflect.TypeFor[portauth.Store]():             authoringmocks.NewMockStore,
	reflect.TypeFor[portauth.SubmissionHooks]():   authoringmocks.NewMockSubmissionHooks,
	reflect.TypeFor[portdoc.AddendumStore]():      documentsmocks.NewMockAddendumStore,
	reflect.TypeFor[portdoc.ArchiveStore]():       documentsmocks.NewMockArchiveStore,
	reflect.TypeFor[portdoc.AuthoringHooks]():     documentsmocks.NewMockAuthoringHooks,
	reflect.TypeFor[portdoc.CitedMarker]():        documentsmocks.NewMockCitedMarker,
	reflect.TypeFor[portdoc.EncryptionStore]():    documentsmocks.NewMockEncryptionStore,
	reflect.TypeFor[portdoc.ExtractionReader]():   documentsmocks.NewMockExtractionReader,
	reflect.TypeFor[portdoc.Extractor]():          documentsmocks.NewMockExtractor,
	reflect.TypeFor[portdoc.IngestStore]():        documentsmocks.NewMockIngestStore,
	reflect.TypeFor[portdoc.Ingestion]():          documentsmocks.NewMockIngestion,
	reflect.TypeFor[portdoc.KeyDependents]():      documentsmocks.NewMockKeyDependents,
	reflect.TypeFor[portdoc.KeyReader]():          documentsmocks.NewMockKeyReader,
	reflect.TypeFor[portdoc.KeyStore]():           documentsmocks.NewMockKeyStore,
	reflect.TypeFor[portdoc.PurgeStore]():         documentsmocks.NewMockPurgeStore,
	reflect.TypeFor[portdoc.ReturnableReader]():   documentsmocks.NewMockReturnableReader,
	reflect.TypeFor[portdoc.RoleStore]():          documentsmocks.NewMockRoleStore,
	reflect.TypeFor[portdoc.Store]():              documentsmocks.NewMockStore,
	reflect.TypeFor[portdoc.VersionWriter]():      documentsmocks.NewMockVersionWriter,
	reflect.TypeFor[portseal.ArtifactStore]():     sealingmocks.NewMockArtifactStore,
	reflect.TypeFor[portseal.DecisionStore]():     sealingmocks.NewMockDecisionStore,
	reflect.TypeFor[portseal.DurabilityStore]():   sealingmocks.NewMockDurabilityStore,
	reflect.TypeFor[portseal.References]():        sealingmocks.NewMockReferences,
	reflect.TypeFor[portseal.ResponseStore]():     sealingmocks.NewMockResponseStore,
	reflect.TypeFor[portseal.RiskScorer]():        sealingmocks.NewMockRiskScorer,
	reflect.TypeFor[portseal.RiskStore]():         sealingmocks.NewMockRiskStore,
	reflect.TypeFor[portseal.SubmissionStore]():   sealingmocks.NewMockSubmissionStore,
	reflect.TypeFor[portcomm.ComplianceStore]():   commercialmocks.NewMockComplianceStore,
	reflect.TypeFor[portcomm.SettingsStore]():     commercialmocks.NewMockSettingsStore,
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
