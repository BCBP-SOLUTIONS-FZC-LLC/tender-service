//go:build integration

package postgres_test

import (
	"context"
	"errors"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	documentshttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/ratelimit"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

type fixedEntitlements struct{ state string }

func (f *fixedEntitlements) Get(context.Context, uuid.UUID) (port.Entitlements, error) {
	return port.Entitlements{State: f.state, Plan: "pro", FeatureFlags: []string{"kti"}}, nil
}
func (f *fixedEntitlements) Invalidate(context.Context, uuid.UUID) {}

// fakeExtractor records each call and answers err; during runs inside the call.
type fakeExtractor struct {
	calls  []portdoc.ExtractionCall
	err    error
	during func()
}

func (f *fakeExtractor) StartExtraction(_ context.Context, c portdoc.ExtractionCall) error {
	f.calls = append(f.calls, c)
	if f.during != nil {
		f.during()
	}
	return f.err
}

type extractionState struct {
	Due, Called *time.Time
	Attempts    int
	Source      *uuid.UUID
}

func extractionOf(t *testing.T, tender uuid.UUID) extractionState {
	t.Helper()
	var s extractionState
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT kti_extraction_due_at, kti_extraction_called_at,
		kti_extraction_attempts, kti_extraction_source_version_id FROM tender WHERE id = $1`, tender).Scan(&s.Due, &s.Called, &s.Attempts, &s.Source))
	return s
}

func TestExtractionRequestAndJob(t *testing.T) {
	e := newVersionsEnv(t)
	ctx := context.Background()
	exec := func(sql string, args ...any) {
		_, err := admin(t).Exec(ctx, sql, args...)
		require.NoError(t, err)
	}
	// The job claims due requests across every tenant, so the queue starts empty whatever tests ran before.
	exec(`UPDATE tender SET kti_extraction_due_at = NULL WHERE kti_extraction_due_at IS NOT NULL`)
	prof, err := profile.Parse([]byte(`{"version":"9","extraction_schemas":{"tender_kti":{"fields":[]}}}`))
	require.NoError(t, err)
	ent, ext := &fixedEntitlements{state: "active"}, &fakeExtractor{}
	build := func(role string, gate svclc.Gate, p profile.Profile) *svcdoc.Extractions {
		pool := tenantPool(t, role)
		lc, tx := pglc.NewStore(pool), postgres.NewTransactor(pool)
		if role == postgres.RoleLoop {
			gate = svclc.NewLockGate(lc)
		}
		return svcdoc.NewExtractions(svcdoc.ExtractionConfig{
			Batch: 10, Lease: time.Minute, Window: 5 * time.Minute,
			Policy: lifecycle.RetryPolicy{Base: 30 * time.Second, Cap: 15 * time.Minute, MaxTries: 2},
		}, svcdoc.ExtractionDeps{
			Tx: tx, Tenders: gate, Requests: lc, Entitlements: ent, Profiles: fixedProfile{p}, Keys: pgdoc.NewStore(pool),
			Extractor: ext, Failures: svclc.NewRecorder(lc, pgevidence.NewLog(), "kti_extraction"),
			Writes: write.NewRunner(tx, pgidem.NewStore()), Log: nopLog{},
		})
	}
	route := build(postgres.RoleApp, svclc.NewGate(e.tenders), prof)
	job := build(postgres.RoleLoop, svclc.Gate{}, prof)
	tid := e.tender(t)
	v := e.record(t, tid, "itt.pdf", []byte("invitation to tender"))
	exec(`UPDATE document_version SET ingest_state = 'indexed' WHERE id = $1`, v.ID)

	viewer := e.id
	viewer.Roles = nil
	_, err = route.Request(e.ctx, viewer, e.key(), tid)
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err))
	ent.state = "suspended"
	_, err = route.Request(e.ctx, e.id, e.key(), tid)
	assert.Equal(t, "TENANT_NOT_ACTIVE", codeName(t, err))
	ent.state = "active"

	key := e.key()
	before := dbNow(t)
	due, err := route.Request(e.ctx, e.id, key, tid)
	require.NoError(t, err)
	assertDBTimeBetween(t, before, dbNow(t), 0, due, "the first request is due at once")
	again, err := route.Request(e.ctx, e.id, e.key(), tid)
	require.NoError(t, err)
	assert.True(t, due.Equal(again), "a second request joins the pending call")
	replay, err := route.Request(e.ctx, e.id, key, tid)
	require.NoError(t, err)
	assert.True(t, due.Equal(replay), "a replay answers the pending due time")

	claimBefore := dbNow(t)
	ticks := 0
	n, err := job.RunOnce(port.WithTick(ctx, func() { ticks++ }))
	require.NoError(t, err)
	claimAfter := dbNow(t)
	assert.Equal(t, 1, n)
	assert.Equal(t, 1, ticks, "the pass ticks the loop after each claimed Tender (§15.4 rule 5)")
	require.Len(t, ext.calls, 1)
	call := ext.calls[0]
	assert.Equal(t, "tender_kti", call.SchemaRef)
	assert.Equal(t, "9", call.ProfileVersion)
	assert.Equal(t, []uuid.UUID{v.ID}, call.DocumentIDs)
	assert.Equal(t, v.ID, *call.TriggerVersion)
	keyAt, err := time.Parse(time.RFC3339Nano, strings.TrimPrefix(call.IdempotencyKey, tid.String()+":"))
	require.NoError(t, err, "the key is the Tender and the due time the claim stored")
	assertDBTimeBetween(t, claimBefore, claimAfter, time.Minute, keyAt, "the claim stores its lease as the due time")
	assert.Equal(t, "pro", call.Plan)
	s := extractionOf(t, tid)
	assert.Nil(t, s.Due, "nothing asked for during the call")
	require.NotNil(t, s.Called)
	assert.Equal(t, v.ID, *s.Source)

	due, err = route.Request(e.ctx, e.id, e.key(), tid)
	require.NoError(t, err)
	assert.WithinDuration(t, s.Called.Add(5*time.Minute), due, time.Second, "a request after a call waits for the window")
	n, err = job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Zero(t, n)

	exec(`UPDATE tender SET kti_extraction_due_at = now() - interval '1 second', kti_extraction_called_at = NULL WHERE id = $1`, tid)
	ext.during = func() {
		exec(`UPDATE tender SET kti_extraction_requested_at = now() + interval '1 second' WHERE id = $1`, tid)
	}
	_, err = job.RunOnce(ctx)
	require.NoError(t, err)
	ext.during = nil
	assert.NotNil(t, extractionOf(t, tid).Due, "a request made during the call keeps the extraction due")

	exec(`UPDATE tender SET kti_extraction_due_at = now() - interval '1 second' WHERE id = $1`, tid)
	ext.err = errors.New("llm_generation answered 503")
	failBefore := dbNow(t)
	_, err = job.RunOnce(ctx)
	require.NoError(t, err)
	failAfter := dbNow(t)
	s = extractionOf(t, tid)
	assert.Equal(t, 1, s.Attempts)
	require.NotNil(t, s.Due)
	assertDBTimeBetween(t, failBefore, failAfter, 30*time.Second, *s.Due, "a failed call waits the base")
	exec(`UPDATE tender SET kti_extraction_due_at = now() - interval '1 second' WHERE id = $1`, tid)
	_, err = job.RunOnce(ctx)
	require.NoError(t, err)
	s = extractionOf(t, tid)
	assert.Nil(t, s.Due, "at the bound the request is cleared")
	assert.Zero(t, s.Attempts)
	var failures int
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT count(*) FROM terminal_failure WHERE tender_id = $1 AND operation = 'kti_extraction'`, tid).Scan(&failures))
	assert.Equal(t, 1, failures)

	exec(`UPDATE tender SET kti_extraction_due_at = now() - interval '1 second' WHERE id = $1`, tid)
	ext.err = errcode.New(errcode.TenderClosed, "")
	calls := len(ext.calls)
	_, err = job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Len(t, ext.calls, calls+1)
	s = extractionOf(t, tid)
	assert.Nil(t, s.Due, "a refused call is not repeated")
	assert.Zero(t, s.Attempts)
	ext.err = nil

	bare := build(postgres.RoleLoop, svclc.Gate{}, profile.Profile{})
	exec(`UPDATE tender SET kti_extraction_due_at = now() - interval '1 second' WHERE id = $1`, tid)
	_, err = bare.RunOnce(ctx)
	require.NoError(t, err)
	assert.Len(t, ext.calls, calls+1, "a profile with no extraction schema makes no call")
	assert.Nil(t, extractionOf(t, tid).Due)

	exec(`UPDATE tender SET kti_extraction_due_at = now() - interval '1 second' WHERE id = $1`, tid)
	closeTender(t, tid)
	_, err = job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Len(t, ext.calls, calls+1, "a closed Tender makes no call")
	assert.Nil(t, extractionOf(t, tid).Due)
	_, err = route.Request(e.ctx, e.id, e.key(), tid)
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err))
}

// extractionOwnClaim hands the job one Tender instead of claiming the due Tenders of every tenant.
type extractionOwnClaim struct {
	portlc.Extractions
	claim portlc.ExtractionClaim
}

func (o extractionOwnClaim) Claim(context.Context, int, time.Duration) ([]portlc.ExtractionClaim, error) {
	return []portlc.ExtractionClaim{o.claim}, nil
}

func (o extractionOwnClaim) Unanswered(context.Context, int, time.Duration) ([]portlc.ExtractionClaim, error) {
	return nil, nil
}

func TestExtractionJobRecordsARefusalOtherThanClosedOrInactive(t *testing.T) {
	prof, err := profile.Parse([]byte(`{"version":"9","extraction_schemas":{"tender_kti":{"fields":[]}}}`))
	require.NoError(t, err)
	tests := []struct {
		name     string
		err      error
		failures int
		code     string
	}{
		{"pack invalid", errcode.Wrap(errcode.InternalError, "", &peer.StatusError{Peer: "generation", Status: http.StatusUnprocessableEntity, Code: "PACK_INVALID"}), 1, "PACK_INVALID"},
		{"a refusal with no code of its own", errcode.New(errcode.InternalError, ""), 1, "INTERNAL_ERROR"},
		{"tender closed", errcode.New(errcode.TenderClosed, ""), 0, ""},
		{"tenant not active", errcode.New(errcode.TenantNotActive, ""), 0, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionsEnv(t)
			ctx := context.Background()
			tid := e.tender(t)
			pool := tenantPool(t, postgres.RoleLoop)
			lc := pglc.NewStore(pool)
			_, err := admin(t).Exec(ctx, `UPDATE tender SET kti_extraction_due_at = now() - interval '1 second' WHERE id = $1`, tid)
			require.NoError(t, err)
			ext := &fakeExtractor{err: tc.err}
			job := svcdoc.NewExtractions(svcdoc.ExtractionConfig{Batch: 10, Lease: time.Minute, Window: 5 * time.Minute,
				Policy: lifecycle.RetryPolicy{Base: time.Second, Cap: time.Minute, MaxTries: 24},
			}, svcdoc.ExtractionDeps{
				Tx: postgres.NewTransactor(pool), Tenders: svclc.NewLockGate(lc), Entitlements: &fixedEntitlements{state: "active"},
				Requests: extractionOwnClaim{Extractions: lc, claim: portlc.ExtractionClaim{TenantID: e.id.TenantID, TenderID: tid, DueAt: time.Now(), ClaimedAt: time.Now()}},
				Profiles: fixedProfile{prof}, Keys: pgdoc.NewStore(pool), Extractor: ext,
				Failures: svclc.NewRecorder(lc, pgevidence.NewLog(), "kti_extraction"), Log: nopLog{},
			})

			_, err = job.RunOnce(ctx)
			require.NoError(t, err)
			require.Len(t, ext.calls, 1)
			s := extractionOf(t, tid)
			assert.Nil(t, s.Due, "a refused call is not repeated")
			assert.Zero(t, s.Attempts)
			var n int
			var code string
			require.NoError(t, admin(t).QueryRow(ctx, `SELECT count(*), coalesce(max(error_code), '') FROM terminal_failure
				WHERE tender_id = $1 AND operation = 'kti_extraction'`, tid).Scan(&n, &code))
			assert.Equal(t, tc.failures, n)
			assert.Equal(t, tc.code, code, "the record names the refusal code")
		})
	}
}

func TestUnansweredExtraction(t *testing.T) {
	e := newVersionsEnv(t)
	ctx := context.Background()
	pool := tenantPool(t, postgres.RoleLoop)
	lc := pglc.NewStore(pool)
	job := svcdoc.NewExtractions(svcdoc.ExtractionConfig{Batch: 10, Lease: time.Minute, Window: 5 * time.Minute,
		Policy: lifecycle.RetryPolicy{Base: time.Second, Cap: time.Minute, MaxTries: 24},
	}, svcdoc.ExtractionDeps{
		Tx: postgres.NewTransactor(pool), Tenders: svclc.NewLockGate(lc), Requests: lc, Entitlements: &fixedEntitlements{state: "active"},
		Profiles: fixedProfile{}, Keys: pgdoc.NewStore(pool), Extractor: &fakeExtractor{},
		Failures: svclc.NewRecorder(lc, pgevidence.NewLog(), "kti_extraction"), Log: nopLog{},
	})
	late, answered, recent := e.tender(t), e.tender(t), e.tender(t)
	for tender, age := range map[uuid.UUID]string{late: "31 minutes", answered: "31 minutes", recent: "5 minutes"} {
		_, err := admin(t).Exec(ctx, `UPDATE tender SET kti_extraction_called_at = now() - $2::interval WHERE id = $1`, tender, age)
		require.NoError(t, err)
	}
	insertKey(t, e.id.TenantID, answered, 1, keyInfo("15 January"))
	failuresOf := func(tender uuid.UUID) int {
		var n int
		require.NoError(t, admin(t).QueryRow(ctx, `SELECT count(*) FROM terminal_failure WHERE tender_id = $1 AND operation = 'kti_extraction'`, tender).Scan(&n))
		return n
	}

	for range 2 {
		_, err := job.RunOnce(ctx)
		require.NoError(t, err)
	}
	assert.Equal(t, 1, failuresOf(late), "a call unanswered for 30 minutes is recorded once")
	assert.Zero(t, failuresOf(answered), "a version since the call answers it")
	assert.Zero(t, failuresOf(recent))
}

func TestExtractionRequestFailsWholeOnAnyDependencyFailure(t *testing.T) {
	f := newArmedFaults(t)
	e := newVersionsEnv(t)
	pool := tenantPool(t, postgres.RoleApp)
	lc, tx := pglc.NewStore(pool), postgres.NewTransactor(pool)
	prof, err := profile.Parse([]byte(`{"version":"9","extraction_schemas":{"tender_kti":{"fields":[]}}}`))
	require.NoError(t, err)
	c := f.ctrl
	x := svcdoc.NewExtractions(svcdoc.ExtractionConfig{Batch: 10, Lease: time.Minute, Window: 5 * time.Minute,
		Policy: lifecycle.RetryPolicy{Base: time.Second, Cap: time.Minute, MaxTries: 24},
	}, svcdoc.ExtractionDeps{
		Tx:           tx,
		Tenders:      faulty[portlc.TenderAccess](f, "Tenders", lifecyclemocks.NewMockTenderAccess(c), svclc.NewGate(e.tenders)),
		Requests:     faulty[portlc.Extractions](f, "Requests", lifecyclemocks.NewMockExtractions(c), portlc.Extractions(lc)),
		Entitlements: faulty[port.EntitlementSource](f, "Entitlements", mocks.NewMockEntitlementSource(c), port.EntitlementSource(&fixedEntitlements{state: "active"})),
		Profiles:     fixedProfile{prof}, Keys: pgdoc.NewStore(pool), Extractor: &fakeExtractor{},
		Failures: svclc.NewRecorder(lc, pgevidence.NewLog(), "kti_extraction"), Writes: write.NewRunner(tx, pgidem.NewStore()), Log: nopLog{},
	}).WithMetrics(&countedMetrics{})
	tid := e.tender(t)

	failed := failEveryDependency(t, f, e.id.TenantID, func(attempt int) error {
		_, err := x.Request(e.ctx, e.id, e.keyOf(attempt, "ask"), tid)
		return err
	})
	for _, call := range []string{"Tenders.Load", "Entitlements.Get", "Tenders.Lock", "Requests.Request"} {
		assert.Contains(t, failed, call)
	}
	assert.NotNil(t, extractionOf(t, tid).Due, "the run no failure recorded the request")

	key := e.keyOf(0, "again")
	_, err = x.Request(e.ctx, e.id, key, tid)
	require.NoError(t, err)
	failed = failEveryDependency(t, f, e.id.TenantID, func(int) error {
		_, err := x.Request(e.ctx, e.id, key, tid)
		return err
	})
	assert.Contains(t, failed, "Requests.Due", "a replay reads the pending due time")
}

type documentsExtractionGrants struct{ level access.Level }

func (g documentsExtractionGrants) Check(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, bool) (access.Grant, error) {
	return access.Grant{Level: g.level}, nil
}

func (g documentsExtractionGrants) BatchCheck(context.Context, uuid.UUID, []port.GrantPair) ([]access.Grant, error) {
	return nil, errors.New("an extraction request reads no batch of grants")
}

// documentsExtractionGate is the Tenders gate with the grants a test fixes; loaded runs after each successful Load.
type documentsExtractionGate struct {
	portlc.TenderAccess
	loaded func()
}

func (g documentsExtractionGate) Load(ctx context.Context, id identity.Identity, tenderID uuid.UUID, need access.Level, strong bool) (lifecycle.Tender, error) {
	t, err := g.TenderAccess.Load(ctx, id, tenderID, need, strong)
	if err == nil && g.loaded != nil {
		g.loaded()
	}
	return t, err
}

func documentsExtractionGrantsGate(t *testing.T, grants port.Grants) svclc.Gate {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	store := pglc.NewStore(pool)
	return svclc.NewGate(svclc.NewTenders(svclc.NewAccess(nil, grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(),
		write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore()), openCrypto{}))
}

// documentsExtractionKeys wraps the idempotency store with hooks a test sets; an unset hook does nothing.
type documentsExtractionKeys struct {
	port.IdempotencyStore
	claiming func()
	complete func()
}

func (k *documentsExtractionKeys) Claim(ctx context.Context, tenantID uuid.UUID, key, fingerprint string, leaseUntil *time.Time) (*idempotency.Record, error) {
	if k.claiming != nil {
		k.claiming()
	}
	return k.IdempotencyStore.Claim(ctx, tenantID, key, fingerprint, leaseUntil)
}

func (k *documentsExtractionKeys) Complete(ctx context.Context, tenantID uuid.UUID, key string, result idempotency.Result) error {
	if k.complete != nil {
		k.complete()
	}
	return k.IdempotencyStore.Complete(ctx, tenantID, key, result)
}

// documentsExtractionRoute is the extraction request route over the real services, with the gate and key store a test chooses.
func documentsExtractionRoute(t *testing.T, gate portlc.TenderAccess, keys port.IdempotencyStore) *httpAPI {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	lc, tx := pglc.NewStore(pool), postgres.NewTransactor(pool)
	x := svcdoc.NewExtractions(svcdoc.ExtractionConfig{Batch: 10, Lease: time.Minute, Window: 5 * time.Minute,
		Policy: lifecycle.RetryPolicy{Base: 30 * time.Second, Cap: 15 * time.Minute, MaxTries: 2},
	}, svcdoc.ExtractionDeps{
		Tx: tx, Tenders: gate, Requests: lc, Entitlements: &fixedEntitlements{state: "active"}, Profiles: fixedProfile{}, Keys: pgdoc.NewStore(pool),
		Extractor: &fakeExtractor{}, Failures: svclc.NewRecorder(lc, pgevidence.NewLog(), "kti_extraction"),
		Writes: write.NewRunner(tx, keys), Log: nopLog{},
	})
	return newHTTPAPI(t, documentshttp.Routes(documentshttp.Services{Extractions: x}))
}

// documentsExtractionStatefulRoute is the extraction request route with the tenant state and the limiter a test chooses.
func documentsExtractionStatefulRoute(t *testing.T, gate portlc.TenderAccess, ent port.EntitlementSource, limiter *ratelimit.Limiter, lim ratelimit.Limit) *httpAPI {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	lc, tx := pglc.NewStore(pool), postgres.NewTransactor(pool)
	x := svcdoc.NewExtractions(svcdoc.ExtractionConfig{Batch: 10, Lease: time.Minute, Window: 5 * time.Minute,
		Policy: lifecycle.RetryPolicy{Base: 30 * time.Second, Cap: 15 * time.Minute, MaxTries: 2},
	}, svcdoc.ExtractionDeps{
		Tx: tx, Tenders: gate, Requests: lc, Entitlements: ent, Profiles: fixedProfile{}, Keys: pgdoc.NewStore(pool),
		Extractor: &fakeExtractor{}, Failures: svclc.NewRecorder(lc, pgevidence.NewLog(), "kti_extraction"),
		Writes: write.NewRunner(tx, pgidem.NewStore()), Log: nopLog{},
	}).WithLimiter(limiter, lim)
	return newHTTPAPI(t, documentshttp.Routes(documentshttp.Services{Extractions: x}))
}

func TestExtractionRequest_CompletedKeyRepeated_ReplaysBeforeTheStateChecks(t *testing.T) {
	e := newVersionsEnv(t)
	tender := e.tender(t)
	ent := &fixedEntitlements{state: "active"}
	api := documentsExtractionStatefulRoute(t, svclc.NewGate(e.tenders), ent, nil, ratelimit.Limit{})
	key := uuid.NewString()
	// A last call a day ahead puts the first due time far from the current time, which a later replay must answer.
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET kti_extraction_called_at = now() + interval '1 day' WHERE id = $1`, tender)
	require.NoError(t, err)
	first := api.do(e.id, http.MethodPost, documentsExtractionPath(tender), nil, "Idempotency-Key", key).ok(t, http.StatusAccepted).JSON(t)

	closeTender(t, tender)
	ent.state = "suspended"
	replay := api.do(e.id, http.MethodPost, documentsExtractionPath(tender), nil, "Idempotency-Key", key).ok(t, http.StatusAccepted).JSON(t)
	assert.Equal(t, first["due_at"], replay["due_at"], "a completed request is answered before the closed-Tender and tenant-state checks")

	// With no extraction pending any more, the replay answers that it is due now (§7.2.18 step 5).
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET kti_extraction_due_at = NULL WHERE id = $1`, tender)
	require.NoError(t, err)
	replay = api.do(e.id, http.MethodPost, documentsExtractionPath(tender), nil, "Idempotency-Key", key).ok(t, http.StatusAccepted).JSON(t)
	dueNow, err := time.Parse(time.RFC3339, replay["due_at"].(string))
	require.NoError(t, err)
	firstDue, err := time.Parse(time.RFC3339, first["due_at"].(string))
	require.NoError(t, err)
	assert.Less(t, dueNow.Unix(), firstDue.Add(-time.Hour).Unix(), "the current time, not the earlier due time")

	unknown := uuid.NewString()
	api.do(e.id, http.MethodPost, documentsExtractionPath(uuid.New()), nil, "Idempotency-Key", unknown).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	assert.Zero(t, documentsExtractionKeyRows(t, e.id.TenantID, unknown))

	viewer := e.id
	viewer.Roles = nil
	api.do(viewer, http.MethodPost, documentsExtractionPath(tender), nil, "Idempotency-Key", key).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	api.do(e.id, http.MethodPost, documentsExtractionPath(tender), nil, "Idempotency-Key", uuid.NewString()).refused(t, http.StatusConflict, "TENDER_CLOSED")
}

func TestExtractionRequest_LimitExceeded_AnswersRateLimitedBeforeTheKeyIsClaimed(t *testing.T) {
	e := newVersionsEnv(t)
	tender := e.tender(t)
	api := documentsExtractionStatefulRoute(t, svclc.NewGate(e.tenders), &fixedEntitlements{state: "active"},
		ratelimit.New(&memCounter{n: map[string]int64{}}), ratelimit.Limit{PerUser: 1, PerTenant: 100})
	admitted, limited := uuid.NewString(), uuid.NewString()

	api.do(e.id, http.MethodPost, documentsExtractionPath(tender), nil, "Idempotency-Key", admitted).ok(t, http.StatusAccepted)
	api.do(e.id, http.MethodPost, documentsExtractionPath(tender), nil, "Idempotency-Key", limited).refused(t, http.StatusTooManyRequests, "RATE_LIMITED")

	assert.Zero(t, documentsExtractionKeyRows(t, e.id.TenantID, limited), "the limited request claimed no key")
	api.do(e.id, http.MethodPost, documentsExtractionPath(tender), nil, "Idempotency-Key", admitted).ok(t, http.StatusAccepted)
}

func TestExtractionRequest_JSONBodyOfAnyShape_IsIgnoredAndTheKeyBindsTheBody(t *testing.T) {
	e := newVersionsEnv(t)
	tender := e.tender(t)
	api := documentsExtractionRoute(t, svclc.NewGate(e.tenders), pgidem.NewStore())
	path := documentsExtractionPath(tender)

	api.do(e.id, http.MethodPost, path, "{not json", "Idempotency-Key", uuid.NewString()).ok(t, http.StatusAccepted)
	api.do(e.id, http.MethodPost, path, `{"unknown_field": 1}`, "Idempotency-Key", uuid.NewString()).ok(t, http.StatusAccepted)

	key := uuid.NewString()
	api.do(e.id, http.MethodPost, path, `{"a": 1}`, "Idempotency-Key", key).ok(t, http.StatusAccepted)
	api.do(e.id, http.MethodPost, path, `{"a": 1}`, "Idempotency-Key", key).ok(t, http.StatusAccepted)
	api.do(e.id, http.MethodPost, path, `{"a": 2}`, "Idempotency-Key", key).refused(t, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED")
}

func documentsExtractionPath(tender uuid.UUID) string {
	return "/api/v1/tenders/" + tender.String() + "/extractions"
}

func documentsExtractionKeyRows(t *testing.T, tenantID uuid.UUID, key string) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = $2`,
		tenantID, key).Scan(&n))
	return n
}

// documentsAwaitLockWaiters polls until at least want backends wait on a lock for the query text, and reports whether they did.
func documentsAwaitLockWaiters(t *testing.T, watcher interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, like string, want int) bool {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int
		err := watcher.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid()
			AND wait_event_type = 'Lock' AND query LIKE $1`, like).Scan(&waiting)
		if err == nil && waiting >= want {
			return true
		}
		runtime.Gosched()
	}
	return false
}

func TestExtractionRequestRefusals(t *testing.T) {
	cases := []struct {
		name   string
		status int
		code   string
		aim    func(t *testing.T, e *versionsEnv, tender uuid.UUID) (*httpAPI, identity.Identity)
	}{
		{name: "a restricted Tender where the caller holds a view grant only", status: http.StatusForbidden, code: "GRANT_LEVEL_INSUFFICIENT",
			aim: func(t *testing.T, e *versionsEnv, tender uuid.UUID) (*httpAPI, identity.Identity) {
				_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, tender)
				require.NoError(t, err)
				gate := documentsExtractionGrantsGate(t, documentsExtractionGrants{level: access.LevelView})
				return documentsExtractionRoute(t, gate, pgidem.NewStore()), e.id
			}},
		{name: "a Tender of another tenant", status: http.StatusNotFound, code: "TENDER_NOT_FOUND",
			aim: func(t *testing.T, e *versionsEnv, tender uuid.UUID) (*httpAPI, identity.Identity) {
				other := e.id
				other.TenantID, other.UserID = uuid.New(), uuid.New()
				return documentsExtractionRoute(t, svclc.NewGate(e.tenders), pgidem.NewStore()), other
			}},
		{name: "a closed Tender", status: http.StatusConflict, code: "TENDER_CLOSED",
			aim: func(t *testing.T, e *versionsEnv, tender uuid.UUID) (*httpAPI, identity.Identity) {
				closeTender(t, tender)
				return documentsExtractionRoute(t, svclc.NewGate(e.tenders), pgidem.NewStore()), e.id
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionsEnv(t)
			tender := e.tender(t)
			api, caller := tc.aim(t, e, tender)
			key := uuid.NewString()

			api.do(caller, http.MethodPost, documentsExtractionPath(tender), nil, "Idempotency-Key", key).refused(t, tc.status, tc.code)

			assert.Nil(t, extractionOf(t, tender).Due, "no extraction was requested")
			assert.Zero(t, documentsExtractionKeyRows(t, caller.TenantID, key), "the key was not claimed")
		})
	}
}

func TestExtractionRequestStoreIsScopedToTheTenant(t *testing.T) {
	e := newVersionsEnv(t)
	tender := e.tender(t)
	other := uuid.New()
	pool := tenantPool(t, postgres.RoleApp)
	lc := pglc.NewStore(pool)

	err := postgres.NewTransactor(pool).RunInTenantTx(context.Background(), other, func(ctx context.Context) error {
		_, err := lc.Request(ctx, other, tender, 5*time.Minute)
		return err
	})

	require.Error(t, err, "another tenant's Tender is no row to the request")
	assert.Nil(t, extractionOf(t, tender).Due, "the owner's Tender holds no request")
	var pending int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM tender WHERE tenant_id = $1 AND kti_extraction_due_at IS NOT NULL`, other).Scan(&pending))
	assert.Zero(t, pending, "nor does the other tenant")
}

func TestExtractionRequestTenderClosesBeforeTheLock(t *testing.T) {
	e := newVersionsEnv(t)
	tender := e.tender(t)
	var gate documentsExtractionGate
	gate.TenderAccess = svclc.NewGate(e.tenders)
	var closes atomic.Int32
	gate.loaded = func() {
		closes.Add(1)
		closeTender(t, tender)
	}
	api := documentsExtractionRoute(t, gate, pgidem.NewStore())
	key := uuid.NewString()

	api.do(e.id, http.MethodPost, documentsExtractionPath(tender), nil, "Idempotency-Key", key).refused(t, http.StatusConflict, "TENDER_CLOSED")

	assert.Equal(t, int32(1), closes.Load(), "the Tender closed after the first check passed")
	assert.Nil(t, extractionOf(t, tender).Due, "no extraction was requested")
	assert.Zero(t, documentsExtractionKeyRows(t, e.id.TenantID, key), "the key rolled back with the refusal")
}

func TestExtractionRequestTwoKeysAtOnceJoinOnePendingCall(t *testing.T) {
	e := newVersionsEnv(t)
	tender := e.tender(t)
	api := documentsExtractionRoute(t, svclc.NewGate(e.tenders), pgidem.NewStore())
	ctx := context.Background()
	holder := admin(t)
	tx, err := holder.Begin(ctx)
	require.NoError(t, err)
	released := false
	release := func() {
		if !released {
			released = true
			_ = tx.Rollback(ctx)
		}
	}
	defer release()
	_, err = tx.Exec(ctx, `SELECT id FROM tender WHERE id = $1 FOR UPDATE`, tender)
	require.NoError(t, err)

	keys := []string{uuid.NewString(), uuid.NewString()}
	answers := make([]*apiResponse, len(keys))
	var wg sync.WaitGroup
	for i := range keys {
		wg.Add(1)
		go func() {
			defer wg.Done()
			answers[i] = api.do(e.id, http.MethodPost, documentsExtractionPath(tender), nil, "Idempotency-Key", keys[i])
		}()
	}
	bothWaiting := documentsAwaitLockWaiters(t, admin(t), "%FROM tender WHERE tenant_id%FOR UPDATE%", 2)
	release()
	wg.Wait()

	require.True(t, bothWaiting, "both requests waited on the Tender row lock")
	first, second := answers[0].ok(t, http.StatusAccepted).JSON(t), answers[1].ok(t, http.StatusAccepted).JSON(t)
	assert.Equal(t, first["due_at"], second["due_at"], "the second request joins the pending call")
	due := extractionOf(t, tender).Due
	require.NotNil(t, due)
	assert.Equal(t, first["due_at"], due.UTC().Format(time.RFC3339Nano), "one pending call is stored")
	for _, k := range keys {
		assert.Equal(t, 1, documentsExtractionKeyRows(t, e.id.TenantID, k), "each key was recorded")
	}
}

func TestExtractionRequestSameKeyAtOnceRecordsOneRequest(t *testing.T) {
	e := newVersionsEnv(t)
	tender := e.tender(t)
	watcher := admin(t)
	var claims atomic.Int32
	secondClaiming := make(chan struct{})
	keys := &documentsExtractionKeys{IdempotencyStore: pgidem.NewStore()}
	keys.claiming = func() {
		if claims.Add(1) == 2 {
			close(secondClaiming)
		}
	}
	var waited atomic.Bool
	keys.complete = func() {
		select {
		case <-secondClaiming:
		case <-time.After(30 * time.Second):
			t.Error("the second request did not reach the key claim")
			return
		}
		waited.Store(documentsAwaitLockWaiters(t, watcher, "%INSERT INTO idempotency_key%", 1))
	}
	api := documentsExtractionRoute(t, svclc.NewGate(e.tenders), keys)
	key := uuid.NewString()

	answers := make([]*apiResponse, 2)
	var wg sync.WaitGroup
	for i := range answers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			answers[i] = api.do(e.id, http.MethodPost, documentsExtractionPath(tender), nil, "Idempotency-Key", key)
		}()
	}
	wg.Wait()

	assert.True(t, waited.Load(), "the second request waited on the first one's key")
	first, second := answers[0].ok(t, http.StatusAccepted).JSON(t), answers[1].ok(t, http.StatusAccepted).JSON(t)
	assert.Equal(t, first["due_at"], second["due_at"], "the second request replays the pending due time")
	assert.Equal(t, int32(2), claims.Load(), "both requests claimed the key")
	assert.Equal(t, 1, documentsExtractionKeyRows(t, e.id.TenantID, key), "one key row")
	due := extractionOf(t, tender).Due
	require.NotNil(t, due)
	assert.Equal(t, first["due_at"], due.UTC().Format(time.RFC3339Nano), "one request is stored")
}
