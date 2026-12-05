//go:build integration

package postgres_test

import (
	"context"
	"errors"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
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
