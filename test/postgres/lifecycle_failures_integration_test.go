//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	lifecyclehttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/procurement"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func failureService(t *testing.T, grants port.Grants) (*svclc.Failures, *pglc.Store, *postgres.Transactor) {
	t.Helper()
	return failureServiceWith(t, grants, nil)
}

// failureServiceWith builds the service with every port it depends on wrapped by f, when f is set.
func failureServiceWith(t *testing.T, grants port.Grants, f *faults) (*svclc.Failures, *pglc.Store, *postgres.Transactor) {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	crypto := mocks.NewMockEncrypter(ctrl)
	crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("vault:v1:note", nil).AnyTimes()
	crypto.EXPECT().Decrypt(gomock.Any(), gomock.Any(), gomock.Any()).Return([][]byte{[]byte("ASSIGNEE_INELIGIBLE: the assignee holds no licence")}, nil).AnyTimes()
	store := pglc.NewStore(pool)
	tx := postgres.NewTransactor(pool)
	a := svclc.NewAccess(mocks.NewMockSystemDepartments(ctrl), wrapped[port.Grants](t, f, "Grants", mocks.NewMockGrants, grants),
		wrapped[portlc.Store](t, f, "AccessStore", lifecyclemocks.NewMockStore, portlc.Store(store)))
	return svclc.NewFailures(a, wrapped[portlc.FailureStore](t, f, "Store", lifecyclemocks.NewMockFailureStore, portlc.FailureStore(store)),
		write.NewRunner(tx, wrapped[port.IdempotencyStore](t, f, "Idem", mocks.NewMockIdempotencyStore, pgidem.NewStore())),
		wrapped[port.EvidenceLog](t, f, "Evidence", mocks.NewMockEvidenceLog, pgevidence.NewLog()),
		wrapped[port.Encrypter](t, f, "Crypto", mocks.NewMockEncrypter, port.Encrypter(crypto))), store, tx
}

func insertFailure(t *testing.T, tx *postgres.Transactor, store *pglc.Store, tenant uuid.UUID, tender, subject *uuid.UUID, op string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	require.NoError(t, tx.RunInTenantTx(context.Background(), tenant, func(ctx context.Context) error {
		return store.InsertTerminalFailure(ctx, portlc.TerminalFailure{
			ID: id, TenantID: tenant, TenderID: tender, Operation: op, SubjectID: subject,
			Inputs: map[string]any{"stage_type": "bid_preparation"}, Attempts: 24, ErrorCode: "UNAVAILABLE", At: time.Now(),
		})
	}))
	return id
}

func TestTerminalFailureReplayAndDismiss(t *testing.T) {
	tenant, tender := acceptedTender(t)
	stage := insertStage(t, tenant, tender, "bid_preparation", false)
	_, err := admin(t).Exec(context.Background(), `UPDATE stage SET engine_next_attempt_at = 'infinity', engine_attempts = 24 WHERE id = $1`, stage)
	require.NoError(t, err)
	svc, store, tx := failureService(t, mocks.NewMockGrants(gomock.NewController(t)))
	id := identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(tenant)

	startFailure := insertFailure(t, tx, store, tenant, &tender, &stage, "stage_start")
	otherFailure := insertFailure(t, tx, store, tenant, &tender, nil, "archive_expansion")

	page, err := svc.List(ctx, id, lifecycle.FailureFilter{Limit: 10})
	require.NoError(t, err)
	assert.Len(t, page.Items, 2)

	note := "binding fixed"
	got, _, err := svc.Replay(ctx, id, &write.Key{Value: "replay", Fingerprint: "r"}, startFailure, &note)
	require.NoError(t, err)
	assert.Equal(t, lifecycle.ResolutionReplayed, *got.Resolution)
	var attempts int
	var armed bool
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT engine_attempts, engine_next_attempt_at <= now() FROM stage WHERE id = $1`, stage).Scan(&attempts, &armed))
	assert.Equal(t, 0, attempts)
	assert.True(t, armed, "replay re-arms the parked Stage call (§7.1.30 step 4)")

	_, _, err = svc.Replay(ctx, id, &write.Key{Value: "again", Fingerprint: "a"}, startFailure, nil)
	assert.Equal(t, "TERMINAL_FAILURE_RESOLVED", codeName(t, err))
	_, _, err = svc.Replay(ctx, id, &write.Key{Value: "other", Fingerprint: "o"}, otherFailure, nil)
	assert.Equal(t, "REPLAY_NOT_SUPPORTED", codeName(t, err))

	pool := tenantPool(t, postgres.RoleApp)
	svc.WithExtractions(svclc.NewExtractionTrigger(pglc.NewStore(pool), &fixedEntitlements{state: "active"}, 5*time.Minute))
	extraction := insertFailure(t, tx, store, tenant, &tender, &tender, lifecycle.OpKTIExtraction)
	_, _, err = svc.Replay(ctx, id, &write.Key{Value: "kti", Fingerprint: "k"}, extraction, nil)
	require.NoError(t, err)
	assert.NotNil(t, extractionOf(t, tender).Due, "replaying an extraction failure asks for a new extraction (§7.2.18 step 14)")

	d, _, err := svc.Dismiss(ctx, id, &write.Key{Value: "dismiss", Fingerprint: "d"}, otherFailure, nil)
	require.NoError(t, err)
	assert.Equal(t, lifecycle.ResolutionDismissed, *d.Resolution)

	open, err := svc.List(ctx, id, lifecycle.FailureFilter{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, open.Items, "open is the default")
	all, err := svc.List(ctx, id, lifecycle.FailureFilter{Limit: 10, IncludeResolved: true})
	require.NoError(t, err)
	assert.Len(t, all.Items, 3)

	var entries int
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'TerminalFailureResolved'`, tender).Scan(&entries))
	assert.Equal(t, 3, entries)
}

func TestTerminalFailureListCarriesWhoResolvedAResolvedRecord(t *testing.T) {
	tenant, tender := acceptedTender(t)
	svc, store, tx := failureService(t, mocks.NewMockGrants(gomock.NewController(t)))
	id := identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(tenant)
	resolved := insertFailure(t, tx, store, tenant, &tender, nil, "archive_expansion")
	open := insertFailure(t, tx, store, tenant, &tender, nil, "archive_expansion")
	_, _, err := svc.Dismiss(ctx, id, &write.Key{Value: "dismiss", Fingerprint: "d"}, resolved, nil)
	require.NoError(t, err)

	page, err := svc.List(ctx, id, lifecycle.FailureFilter{Limit: 10, IncludeResolved: true})
	require.NoError(t, err)
	by := map[uuid.UUID]*uuid.UUID{}
	for _, f := range page.Items {
		by[f.ID] = f.ResolvedBySubjectID
	}
	require.Len(t, by, 2)
	require.NotNil(t, by[resolved], "a resolved item names its resolver")
	assert.Equal(t, id.UserID, *by[resolved])
	assert.Nil(t, by[open])
}

func TestOpenFailureStatsCountOnlyOpenRecordsByOperation(t *testing.T) {
	tenant, tender := acceptedTender(t)
	svc, store, tx := failureService(t, mocks.NewMockGrants(gomock.NewController(t)))
	id := identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	// The query reads every tenant, so the test counts only an operation no other test writes.
	op := "stats_" + uuid.NewString()
	first := insertFailure(t, tx, store, tenant, &tender, nil, op)
	insertFailure(t, tx, store, tenant, &tender, nil, op)
	resolved := insertFailure(t, tx, store, tenant, &tender, nil, op)
	_, _, err := svc.Dismiss(asTenant(tenant), id, &write.Key{Value: "stats", Fingerprint: "s"}, resolved, nil)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE terminal_failure SET created_at = now() - interval '2 hours' WHERE id = $1`, first)
	require.NoError(t, err)

	stats, err := pglc.NewStore(tenantPool(t, postgres.RoleSystem)).OpenFailureStats(context.Background())
	require.NoError(t, err)
	var mine []portlc.FailureStat
	for _, s := range stats {
		if s.Operation == op {
			mine = append(mine, s)
		}
	}
	require.Len(t, mine, 1)
	assert.Equal(t, 2, mine[0].Open, "the dismissed record is not open")
	assert.Greater(t, mine[0].OldestAge, 2*time.Hour, "the age is the oldest open record's")
	assert.Less(t, mine[0].OldestAge, 3*time.Hour)
}

func TestReplayOfADocumentJobFailureRearmsTheJob(t *testing.T) {
	tenant, tender := acceptedTender(t)
	svc, store, tx := failureService(t, mocks.NewMockGrants(gomock.NewController(t)))
	docs := pgdoc.NewStore(tenantPool(t, postgres.RoleApp))
	svc.WithReplay(lifecycle.OpDocumentEncryption, svcdoc.NewEncryptionReplay(docs)).
		WithReplay(lifecycle.OpArchiveExpansion, svcdoc.NewArchiveReplay(docs))
	id := identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(tenant)

	encrypting := insertDocumentVersion(t, tenant, tender)
	_, err := admin(t).Exec(ctx, `UPDATE document_version SET encryption_attempts = 24, encryption_next_attempt_at = 'infinity' WHERE id = $1`, encrypting)
	require.NoError(t, err)
	got, _, err := svc.Replay(ctx, id, &write.Key{Value: "encryption", Fingerprint: "e"}, insertFailure(t, tx, store, tenant, &tender, &encrypting, lifecycle.OpDocumentEncryption), nil)
	require.NoError(t, err, "a document_encryption failure is replayable (§7.2.19 step 9)")
	assert.Equal(t, lifecycle.ResolutionReplayed, *got.Resolution)
	var attempts int
	var next *time.Time
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT encryption_attempts, encryption_next_attempt_at FROM document_version WHERE id = $1`, encrypting).Scan(&attempts, &next))
	assert.Equal(t, 0, attempts, "the replay resets the count")
	assert.Nil(t, next, "the version is claimable at once")

	archive := insertDocumentVersion(t, tenant, tender)
	_, err = admin(t).Exec(ctx, `UPDATE document_version SET ingest_state = 'quarantined', quarantine_reason = 'too_many_entries', archive_expansion = 'done' WHERE id = $1`, archive)
	require.NoError(t, err)
	_, _, err = svc.Replay(ctx, id, &write.Key{Value: "archive", Fingerprint: "a"}, insertFailure(t, tx, store, tenant, &tender, &archive, lifecycle.OpArchiveExpansion), nil)
	require.NoError(t, err, "an archive_expansion failure is replayable (§7.1.30 step 4)")
	var ingest, expansion string
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT ingest_state::text, archive_expansion::text FROM document_version WHERE id = $1`, archive).Scan(&ingest, &expansion))
	assert.Equal(t, "received", ingest)
	assert.Equal(t, "pending", expansion)
}

// refusedDecisionStep leaves a decision whose step completion the engine refused, so the job wrote its terminal failure.
func refusedDecisionStep(t *testing.T) (*decisionEnv, svcseal.Decision, portlc.Step) {
	t.Helper()
	e := newDecisionEnv(t, "")
	d, step := unconfirmedDecision(t, e, time.Minute)
	e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineInvalidState, Code: "INVALID_TASK_STATE"}
	_, err := decisionStepJob(t, e).StepsPass(context.Background(), 100, time.Minute)
	require.NoError(t, err)
	require.Equal(t, []string{"INVALID_TASK_STATE"}, stepFailures(t, e.tender))
	// The step is open again, as when the cause of the refusal has been put right before the replay.
	e.engine.mu.Lock()
	delete(e.engine.completed, step.ID)
	e.engine.steps = []portlc.Step{step}
	e.engine.mu.Unlock()
	return e, d, step
}

func TestReplayOfADecisionStepFailureCompletesTheStepOnce(t *testing.T) {
	e, d, step := refusedDecisionStep(t)
	e.engine.completeErr = nil
	svc, _, _ := failureService(t, mocks.NewMockGrants(gomock.NewController(t)))
	svc.WithDecisionSteps(e.svc)

	got, _, err := svc.Replay(e.ctx, e.id, &write.Key{Value: "replay-up", Fingerprint: "u"}, decisionFailureID(t, d.ID), nil)
	require.NoError(t, err)
	assert.Equal(t, lifecycle.ResolutionReplayed, *got.Resolution)
	assert.Equal(t, e.id.UserID, e.engine.completed[step.ID], "the replay runs the completion once with the decider's identity (§7.4.9 step 10)")
	done, err := e.svc.Get(e.ctx, e.id, e.tender, d.ID)
	require.NoError(t, err)
	assert.NotNil(t, done.StepCompletedAt)
	assert.Len(t, stepFailures(t, e.tender), 1, "a completed step writes no new record")
}

func TestReplayOfADecisionStepFailureThatLeavesTheStepOpenWritesANewRecord(t *testing.T) {
	e, d, step := refusedDecisionStep(t)
	e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}
	svc, _, _ := failureService(t, mocks.NewMockGrants(gomock.NewController(t)))
	svc.WithDecisionSteps(e.svc)

	got, _, err := svc.Replay(e.ctx, e.id, &write.Key{Value: "replay-down", Fingerprint: "d"}, decisionFailureID(t, d.ID), nil)
	require.NoError(t, err)
	assert.Equal(t, lifecycle.ResolutionReplayed, *got.Resolution)
	assert.ElementsMatch(t, []string{"INVALID_TASK_STATE", "STEP_FAILED"}, stepFailures(t, e.tender),
		"a replay that fails again writes a new record and leaves the old one resolved (§7.1.30 step 6)")
	assert.NotContains(t, e.engine.completed, step.ID)
}

// countingReplay counts the decision step attempts a replay asks for and passes each on to the decisions service.
type countingReplay struct {
	inner portlc.DecisionStepReplay
	calls int
}

func (c *countingReplay) ReplayStep(ctx context.Context, tenantID, decisionID uuid.UUID) error {
	c.calls++
	return c.inner.ReplayStep(ctx, tenantID, decisionID)
}

// failureFixture is a decision whose step failed for good, and the Failures service that replays its record.
type failureFixture struct {
	env      *decisionEnv
	decision svcseal.Decision
	svc      *svclc.Failures
	store    *pglc.Store
	tx       *postgres.Transactor
}

func TestReplayOfADecisionStepFailureMakesNoAttemptWhereNothingAsksForOne(t *testing.T) {
	cases := []struct {
		name string
		// arrange leaves the failure the replay is made for, and answers whether the Failures service has the step replay set.
		arrange func(t *testing.T, f failureFixture) (failure uuid.UUID, withReplay bool)
		code    string
		// records are the codes of the Tender's step failure records before and after the replay.
		records []string
	}{
		{"a record that is already resolved", func(t *testing.T, f failureFixture) (uuid.UUID, bool) {
			id := decisionFailureID(t, f.decision.ID)
			_, _, err := f.svc.Dismiss(f.env.ctx, f.env.id, &write.Key{Value: "dismiss-first", Fingerprint: "d"}, id, nil)
			require.NoError(t, err)
			return id, true
		}, "TERMINAL_FAILURE_RESOLVED", []string{"INVALID_TASK_STATE"}},
		{"a record that names no decision", func(t *testing.T, f failureFixture) (uuid.UUID, bool) {
			return insertFailure(t, f.tx, f.store, f.env.id.TenantID, &f.env.tender, nil, lifecycle.OpDecisionStep), true
		}, "", []string{"INVALID_TASK_STATE", "UNAVAILABLE"}},
		{"a Failures service with no step replay set", func(t *testing.T, f failureFixture) (uuid.UUID, bool) {
			return decisionFailureID(t, f.decision.ID), false
		}, "REPLAY_NOT_SUPPORTED", []string{"INVALID_TASK_STATE"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, d, step := refusedDecisionStep(t)
			svc, store, tx := failureService(t, mocks.NewMockGrants(gomock.NewController(t)))
			failure, withReplay := tc.arrange(t, failureFixture{env: e, decision: d, svc: svc, store: store, tx: tx})
			counted := &countingReplay{inner: e.svc}
			if withReplay {
				svc.WithDecisionSteps(counted)
			}
			// An attempt now would leave a new record, because the engine is down.
			e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}

			_, _, err := svc.Replay(e.ctx, e.id, &write.Key{Value: "replay-" + tc.name, Fingerprint: "r"}, failure, nil)
			if tc.code == "" {
				require.NoError(t, err)
			} else {
				assert.Equal(t, tc.code, codeName(t, err))
			}
			assert.Zero(t, counted.calls, "no step completion is attempted")
			assert.NotContains(t, e.engine.completed, step.ID)
			assert.ElementsMatch(t, tc.records, stepFailures(t, e.tender), "and no new record is written")
		})
	}
}

func decisionFailureID(t *testing.T, decision uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT id FROM terminal_failure WHERE subject_id = $1 AND operation = 'decision_step_completion' AND resolved_at IS NULL ORDER BY created_at, id LIMIT 1`,
		decision).Scan(&id))
	return id
}

func TestTerminalFailureOfARestrictedTenderNeedsAGrant(t *testing.T) {
	tenant, tender := acceptedTender(t)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, tender)
	require.NoError(t, err)
	grants := mocks.NewMockGrants(gomock.NewController(t))
	grants.EXPECT().BatchCheck(gomock.Any(), tenant, gomock.Any()).Return([]access.Grant{{Level: access.LevelNone}}, nil).AnyTimes()
	svc, store, tx := failureService(t, grants)
	id := identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	fid := insertFailure(t, tx, store, tenant, &tender, nil, "stage_start")

	page, err := svc.List(asTenant(tenant), id, lifecycle.FailureFilter{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, page.Items)
	_, err = svc.Get(asTenant(tenant), id, fid)
	assert.Equal(t, "TERMINAL_FAILURE_NOT_FOUND", codeName(t, err))
}

func TestFailureStorePagesByKeysetAndResolvesOnce(t *testing.T) {
	tenant, tender := acceptedTender(t)
	_, store, tx := failureService(t, mocks.NewMockGrants(gomock.NewController(t)))
	ctx := asTenant(tenant)
	first := insertFailure(t, tx, store, tenant, &tender, nil, "stage_start")
	second := insertFailure(t, tx, store, tenant, &tender, nil, "archive_expansion")
	ids := func(f lifecycle.FailureFilter) []uuid.UUID {
		f.Limit = 10
		rows, err := store.Failures(ctx, tenant, f)
		require.NoError(t, err)
		var out []uuid.UUID
		for _, r := range rows {
			out = append(out, r.ID)
		}
		return out
	}

	assert.ElementsMatch(t, []uuid.UUID{first, second}, ids(lifecycle.FailureFilter{
		After: &lifecycle.Cursor{At: time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC), ID: uuid.MustParse("ffffffff-ffff-ffff-ffff-ffffffffffff")},
	}), "a cursor after both failures keeps both")
	assert.Empty(t, ids(lifecycle.FailureFilter{
		After: &lifecycle.Cursor{At: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), ID: uuid.Nil},
	}), "a cursor before both keeps none")

	_, err := store.Failure(ctx, tenant, uuid.New())
	assert.ErrorIs(t, err, lifecycle.ErrNotFound)
	_, err = store.LockFailure(ctx, tenant, uuid.New())
	assert.ErrorIs(t, err, lifecycle.ErrNotFound)
	_, err = store.Failure(asTenant(uuid.New()), tenant, first)
	assert.ErrorIs(t, err, lifecycle.ErrNotFound, "another tenant's session does not read the failure")

	by := uuid.New()
	resolved, err := store.ResolveFailure(ctx, tenant, first, by, lifecycle.ResolutionDismissed)
	require.NoError(t, err)
	require.NotNil(t, resolved.ResolvedBySubjectID)
	assert.Equal(t, by, *resolved.ResolvedBySubjectID)
	_, err = store.ResolveFailure(ctx, tenant, first, by, lifecycle.ResolutionDismissed)
	assert.ErrorIs(t, err, lifecycle.ErrStateChanged, "a failure resolves once")
}

func TestTerminalFailureHandlingReturnsEveryStoreAndPeerFailure(t *testing.T) {
	scenario := func(t *testing.T, f *faults, parked bool, run func(svc *svclc.Failures, id identity.Identity, failure uuid.UUID) error) failureScenario {
		tenant, tender := acceptedTender(t)
		stage := insertStage(t, tenant, tender, "bid_preparation", false)
		_, err := admin(t).Exec(context.Background(), `UPDATE stage SET engine_next_attempt_at = 'infinity', engine_attempts = 24 WHERE id = $1`, stage)
		require.NoError(t, err)
		svc, store, tx := failureServiceWith(t, mocks.NewMockGrants(gomock.NewController(t)), f)
		op, subject := "archive_expansion", (*uuid.UUID)(nil)
		if parked {
			op, subject = "stage_start", &stage
		}
		failure := insertFailure(t, tx, store, tenant, &tender, subject, op)
		id := identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
		return failureScenario{writes: tenderWrites(t, tender), run: func() error { return run(svc, id, failure) }}
	}
	t.Run("a replay of a parked Stage start", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			return scenario(t, f, true, func(svc *svclc.Failures, id identity.Identity, failure uuid.UUID) error {
				if _, err := svc.Get(asTenant(id.TenantID), id, failure); err != nil {
					return err
				}
				_, _, err := svc.Replay(asTenant(id.TenantID), id, &write.Key{Value: "replay", Fingerprint: "r"}, failure, new("binding fixed"))
				return err
			})
		}, nil, nil)
	})
	t.Run("a dismissal", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			return scenario(t, f, false, func(svc *svclc.Failures, id identity.Identity, failure uuid.UUID) error {
				if _, err := svc.List(asTenant(id.TenantID), id, lifecycle.FailureFilter{Limit: 10}); err != nil {
					return err
				}
				_, _, err := svc.Dismiss(asTenant(id.TenantID), id, &write.Key{Value: "dismiss", Fingerprint: "d"}, failure, new("not needed"))
				return err
			})
		}, nil, nil)
	})
}

func TestTerminalFailureListHidesRestrictedTendersWithoutAGrant(t *testing.T) {
	tenant, open := acceptedTender(t)
	restricted := uuid.New()
	require.NoError(t, insertTender(asTenant(tenant), tenantPool(t, postgres.RoleApp), restricted, tenant))
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, restricted)
	require.NoError(t, err)
	grants := mocks.NewMockGrants(gomock.NewController(t))
	grants.EXPECT().BatchCheck(gomock.Any(), tenant, gomock.Any()).DoAndReturn(func(_ context.Context, _ uuid.UUID, pairs []port.GrantPair) ([]access.Grant, error) {
		return make([]access.Grant, len(pairs)), nil
	}).AnyTimes()
	svc, store, tx := failureService(t, grants)
	id := identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(tenant)

	hidden := insertFailure(t, tx, store, tenant, &restricted, nil, "archive_expansion")
	first := insertFailure(t, tx, store, tenant, &open, nil, "archive_expansion")
	second := insertFailure(t, tx, store, tenant, &open, nil, "archive_expansion")

	page, err := svc.List(ctx, id, lifecycle.FailureFilter{Limit: 1})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.NotNil(t, page.Next, "a second visible failure remains, so the page names its next cursor")
	rest, err := svc.List(ctx, id, lifecycle.FailureFilter{Limit: 5, After: page.Next})
	require.NoError(t, err)
	ids := []uuid.UUID{page.Items[0].ID}
	for _, f := range rest.Items {
		ids = append(ids, f.ID)
	}
	assert.NotContains(t, ids, hidden, "a restricted Tender's failure is never listed without a view grant")
	assert.ElementsMatch(t, []uuid.UUID{first, second}, ids)

	_, err = svc.Get(ctx, id, hidden)
	assert.Equal(t, "TERMINAL_FAILURE_NOT_FOUND", codeName(t, err), "nor read")
	_, err = svc.Get(ctx, id, uuid.New())
	assert.Equal(t, "TERMINAL_FAILURE_NOT_FOUND", codeName(t, err))
	_, _, err = svc.Dismiss(ctx, id, &write.Key{Value: "hidden", Fingerprint: "h"}, hidden, nil)
	assert.Equal(t, "TERMINAL_FAILURE_NOT_FOUND", codeName(t, err), "nor resolved")
}

func TestTerminalFailureDetailCarriesThePeerMessage(t *testing.T) {
	tenant, tender := acceptedTender(t)
	svc, store, tx := failureService(t, mocks.NewMockGrants(gomock.NewController(t)))
	id := identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	failure := insertFailure(t, tx, store, tenant, &tender, nil, "archive_expansion")
	asReplica(t, "UPDATE terminal_failure SET protected = 'vault:v1:peer' WHERE id = '"+failure.String()+"'")

	got, err := svc.Get(asTenant(tenant), id, failure)
	require.NoError(t, err)
	require.NotNil(t, got.PeerMessage, "the sealed peer message is opened for the Tender Admin")
	assert.Equal(t, "ASSIGNEE_INELIGIBLE: the assignee holds no licence", *got.PeerMessage)
}

func TestTerminalFailureGetRoute_CallerWithoutTenderAdminRole_Returns403(t *testing.T) {
	tenant, tender := acceptedTender(t)
	svc, store, tx := failureService(t, mocks.NewMockGrants(gomock.NewController(t)))
	failure := insertFailure(t, tx, store, tenant, &tender, nil, "archive_expansion")
	api := lifecycleFailureRoute(t, svc)
	path := "/api/v1/terminal-failures/" + failure.String()

	cases := []struct {
		name  string
		roles []string
	}{
		{name: "no role", roles: nil},
		{name: "another role", roles: []string{identity.RoleTenantAdmin}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			caller := identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: tc.roles}
			api.do(caller, http.MethodGet, path, nil).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
		})
	}
	api.do(lifecycleFailureCaller(tenant), http.MethodGet, path, nil).ok(t, http.StatusOK)
}

func TestTerminalFailureGetRoute_ResolvedFailure_Returns200WithTheResolution(t *testing.T) {
	cases := []struct {
		name       string
		operation  string
		resolve    string
		resolution string
	}{
		{name: "dismissed", operation: "archive_expansion", resolve: "dismiss", resolution: lifecycle.ResolutionDismissed},
		{name: "replayed", operation: "lifecycle_replay_ok", resolve: "replay", resolution: lifecycle.ResolutionReplayed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tenant, tender := acceptedTender(t)
			svc, store, tx := failureService(t, mocks.NewMockGrants(gomock.NewController(t)))
			svc.WithReplay("lifecycle_replay_ok", &lifecycleFailureReplayFake{})
			subject := uuid.New()
			failure := insertFailure(t, tx, store, tenant, &tender, &subject, tc.operation)
			api, caller := lifecycleFailureRoute(t, svc), lifecycleFailureCaller(tenant)
			path := "/api/v1/terminal-failures/" + failure.String()
			require.Nil(t, api.do(caller, http.MethodGet, path, nil).ok(t, http.StatusOK).JSON(t)["resolved_at"])

			api.keyed(caller, http.MethodPost, path+"/"+tc.resolve, map[string]any{}).ok(t, http.StatusOK)
			got := api.do(caller, http.MethodGet, path, nil).ok(t, http.StatusOK).JSON(t)

			assert.Equal(t, failure.String(), got["id"])
			assert.NotEmpty(t, got["resolved_at"])
			assert.Equal(t, tc.resolution, got["resolution"])
			assert.Equal(t, caller.UserID.String(), got["resolved_by_subject_id"])
		})
	}
}

func TestTerminalFailureGetRoute_FailureOfAnotherTenant_Returns404(t *testing.T) {
	tenant, _ := acceptedTender(t)
	other, otherTender := acceptedTender(t)
	svc, store, tx := failureService(t, mocks.NewMockGrants(gomock.NewController(t)))
	theirs := insertFailure(t, tx, store, other, &otherTender, nil, "archive_expansion")
	api := lifecycleFailureRoute(t, svc)
	path := "/api/v1/terminal-failures/" + theirs.String()

	api.do(lifecycleFailureCaller(tenant), http.MethodGet, path, nil).refused(t, http.StatusNotFound, "TERMINAL_FAILURE_NOT_FOUND")
	got := api.do(lifecycleFailureCaller(other), http.MethodGet, path, nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, theirs.String(), got["id"], "the owning tenant reads the same record")
}

func TestTerminalFailureGetRoute_RestrictedTenderWithExpiredGrant_Returns404(t *testing.T) {
	past := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	tenant, tender := acceptedTender(t)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, tender)
	require.NoError(t, err)
	grants := mocks.NewMockGrants(gomock.NewController(t))
	grants.EXPECT().BatchCheck(gomock.Any(), tenant, gomock.Any()).
		Return([]access.Grant{{Level: access.LevelView, ExpiresAt: &past}}, nil).AnyTimes()
	svc, store, tx := failureService(t, grants)
	failure := insertFailure(t, tx, store, tenant, &tender, nil, "archive_expansion")

	lifecycleFailureRoute(t, svc).do(lifecycleFailureCaller(tenant), http.MethodGet, "/api/v1/terminal-failures/"+failure.String(), nil).
		refused(t, http.StatusNotFound, "TERMINAL_FAILURE_NOT_FOUND")
}

func TestTerminalFailureGetRoute_StoreReadFails_Returns500(t *testing.T) {
	cases := []struct{ name, call string }{
		{name: "the read of the record", call: "Store.Failure#1"},
		{name: "the read of the restricted Tenders", call: "Store.RestrictedTenders#1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tenant, tender := acceptedTender(t)
			f := newFaults()
			f.target = tc.call
			svc, store, tx := failureServiceWith(t, mocks.NewMockGrants(gomock.NewController(t)), f)
			failure := insertFailure(t, tx, store, tenant, &tender, nil, "archive_expansion")
			f.armed = true

			lifecycleFailureRoute(t, svc).do(lifecycleFailureCaller(tenant), http.MethodGet, "/api/v1/terminal-failures/"+failure.String(), nil).
				refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
			f.mu.Lock()
			defer f.mu.Unlock()
			var reached []string
			for _, c := range f.calls {
				reached = append(reached, c.id)
			}
			assert.Contains(t, reached, tc.call, "the injected read was reached")
		})
	}
}

// lifecycleFailureReplayFake is the replay of an operation a module owns: it counts its calls and, when entered is set,
// parks the first call inside the replay's transaction until release is closed.
type lifecycleFailureReplayFake struct {
	err     error
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (f *lifecycleFailureReplayFake) Replay(ctx context.Context, _, _ uuid.UUID) error {
	if f.calls.Add(1) == 1 && f.entered != nil {
		close(f.entered)
		select {
		case <-f.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return f.err
}

func lifecycleFailureRoute(t *testing.T, svc *svclc.Failures) *httpAPI {
	t.Helper()
	return newHTTPAPI(t, lifecyclehttp.Routes(lifecyclehttp.Services{Failures: svc}))
}

func lifecycleFailureCaller(tenant uuid.UUID) identity.Identity {
	return identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
}

func lifecycleFailureEntries(t *testing.T, chain uuid.UUID) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'TerminalFailureResolved'`, chain).Scan(&n))
	return n
}

func lifecycleFailureOpen(t *testing.T, failure uuid.UUID) bool {
	t.Helper()
	var open bool
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT resolved_at IS NULL FROM terminal_failure WHERE id = $1`, failure).Scan(&open))
	return open
}

func TestTerminalFailureReplayRoute_FailureOfAnotherTenant_Returns404(t *testing.T) {
	tenant, _ := acceptedTender(t)
	other, otherTender := acceptedTender(t)
	svc, store, tx := failureService(t, mocks.NewMockGrants(gomock.NewController(t)))
	theirs := insertFailure(t, tx, store, other, &otherTender, nil, "stage_start")
	api := lifecycleFailureRoute(t, svc)

	api.keyed(lifecycleFailureCaller(tenant), http.MethodPost, "/api/v1/terminal-failures/"+theirs.String()+"/replay", map[string]any{}).
		refused(t, http.StatusNotFound, "TERMINAL_FAILURE_NOT_FOUND")
	assert.True(t, lifecycleFailureOpen(t, theirs), "the other tenant's failure is untouched")
	assert.Zero(t, lifecycleFailureEntries(t, otherTender))
}

func TestTerminalFailureReplayRoute_KTIExtractionFailure_AsksForANewExtractionInTheTransaction(t *testing.T) {
	tenant, tender := acceptedTender(t)
	svc, store, tx := failureService(t, mocks.NewMockGrants(gomock.NewController(t)))
	svc.WithExtractions(svclc.NewExtractionTrigger(pglc.NewStore(tenantPool(t, postgres.RoleApp)), &fixedEntitlements{state: "active"}, 5*time.Minute))
	failure := insertFailure(t, tx, store, tenant, &tender, &tender, lifecycle.OpKTIExtraction)
	require.Nil(t, extractionOf(t, tender).Due)

	got := lifecycleFailureRoute(t, svc).keyed(lifecycleFailureCaller(tenant), http.MethodPost, "/api/v1/terminal-failures/"+failure.String()+"/replay",
		map[string]any{}).ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, lifecycle.ResolutionReplayed, got["resolution"])
	assert.NotNil(t, extractionOf(t, tender).Due, "a new extraction is asked (§7.2.18 step 14)")
	assert.Equal(t, 1, lifecycleFailureEntries(t, tender))
}

func TestTerminalFailureReplayRoute_RegisteredModuleReplay_RunsInTheTransaction(t *testing.T) {
	tenant, tender := acceptedTender(t)
	svc, store, tx := failureService(t, mocks.NewMockGrants(gomock.NewController(t)))
	ok, broken := &lifecycleFailureReplayFake{}, &lifecycleFailureReplayFake{err: errors.New("module replay failed")}
	svc.WithReplay("lifecycle_replay_ok", ok).WithReplay("lifecycle_replay_broken", broken)
	subject := uuid.New()
	succeeds := insertFailure(t, tx, store, tenant, &tender, &subject, "lifecycle_replay_ok")
	fails := insertFailure(t, tx, store, tenant, &tender, &subject, "lifecycle_replay_broken")
	api, caller := lifecycleFailureRoute(t, svc), lifecycleFailureCaller(tenant)

	got := api.keyed(caller, http.MethodPost, "/api/v1/terminal-failures/"+succeeds.String()+"/replay", map[string]any{}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, lifecycle.ResolutionReplayed, got["resolution"])
	assert.EqualValues(t, 1, ok.calls.Load())

	api.keyed(caller, http.MethodPost, "/api/v1/terminal-failures/"+fails.String()+"/replay", map[string]any{}).refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
	assert.EqualValues(t, 1, broken.calls.Load())
	assert.True(t, lifecycleFailureOpen(t, fails), "a module replay that fails rolls the resolution back with it")
	assert.Equal(t, 1, lifecycleFailureEntries(t, tender), "and writes no evidence entry")
}

func TestTerminalFailureReplayRoute_SameKeyAndBodyRepeated_AnswersTheFirstRecordWithoutResolvingAgain(t *testing.T) {
	tenant, tender := acceptedTender(t)
	svc, store, tx := failureService(t, mocks.NewMockGrants(gomock.NewController(t)))
	replay := &lifecycleFailureReplayFake{}
	svc.WithReplay("lifecycle_replay_ok", replay)
	subject := uuid.New()
	failure := insertFailure(t, tx, store, tenant, &tender, &subject, "lifecycle_replay_ok")
	api, caller, key := lifecycleFailureRoute(t, svc), lifecycleFailureCaller(tenant), uuid.NewString()
	path, body := "/api/v1/terminal-failures/"+failure.String()+"/replay", map[string]any{"note": "binding fixed"}

	first := api.do(caller, http.MethodPost, path, body, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	second := api.do(caller, http.MethodPost, path, body, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, first, second, "the repeat answers the first record")
	assert.EqualValues(t, 1, replay.calls.Load(), "the module replay ran once")
	assert.Equal(t, 1, lifecycleFailureEntries(t, tender), "one evidence entry")
}

func TestTerminalFailureReplayRoute_TwoCallsForOneFailure_OneAnswers200AndTheOther409(t *testing.T) {
	tenant, tender := acceptedTender(t)
	svc, store, tx := failureService(t, mocks.NewMockGrants(gomock.NewController(t)))
	replay := &lifecycleFailureReplayFake{entered: make(chan struct{}), release: make(chan struct{})}
	svc.WithReplay("lifecycle_replay_held", replay)
	subject := uuid.New()
	failure := insertFailure(t, tx, store, tenant, &tender, &subject, "lifecycle_replay_held")
	api, caller := lifecycleFailureRoute(t, svc), lifecycleFailureCaller(tenant)
	path := "/api/v1/terminal-failures/" + failure.String() + "/replay"

	var wg sync.WaitGroup
	var winner, loser *apiResponse
	wg.Go(func() { winner = api.keyed(caller, http.MethodPost, path, map[string]any{}) })
	select {
	case <-replay.entered:
	case <-time.After(30 * time.Second):
		t.Fatal("the first call never reached the module replay")
	}
	wg.Go(func() { loser = api.keyed(caller, http.MethodPost, path, map[string]any{}) })
	// The second call waits on the first one's Tender lock; the poll shows the two overlap before the first commits.
	conn := admin(t)
	deadline := time.Now().Add(30 * time.Second)
	for waiting := 0; waiting == 0 && time.Now().Before(deadline); {
		require.NoError(t, conn.QueryRow(context.Background(),
			`SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query ILIKE '%FOR UPDATE%'`).Scan(&waiting))
		if waiting == 0 {
			<-time.After(20 * time.Millisecond)
		}
	}
	close(replay.release)
	wg.Wait()

	winner.ok(t, http.StatusOK)
	loser.refused(t, http.StatusConflict, "TERMINAL_FAILURE_RESOLVED")
	assert.EqualValues(t, 1, replay.calls.Load(), "the loser never reaches the module replay")
	assert.Equal(t, 1, lifecycleFailureEntries(t, tender))
}

func TestTerminalFailureReplayRoute_FailureWithNoTender_ChainsTheEvidenceOnTheTenant(t *testing.T) {
	tenant, _ := acceptedTender(t)
	// The Grants mock is strict: any grant check fails the test.
	svc, store, tx := failureService(t, mocks.NewMockGrants(gomock.NewController(t)))
	replay := &lifecycleFailureReplayFake{}
	svc.WithReplay("lifecycle_replay_ok", replay)
	subject := uuid.New()
	failure := insertFailure(t, tx, store, tenant, nil, &subject, "lifecycle_replay_ok")

	got := lifecycleFailureRoute(t, svc).keyed(lifecycleFailureCaller(tenant), http.MethodPost, "/api/v1/terminal-failures/"+failure.String()+"/replay",
		map[string]any{}).ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, lifecycle.ResolutionReplayed, got["resolution"])
	assert.Nil(t, got["tender_id"])
	assert.EqualValues(t, 1, replay.calls.Load())
	assert.Equal(t, 1, lifecycleFailureEntries(t, tenant), "the entry is chained on the tenant id")
}

func TestTerminalFailureDismissRoute_FailureOfAnotherTenant_Returns404(t *testing.T) {
	tenant, _ := acceptedTender(t)
	other, otherTender := acceptedTender(t)
	svc, store, tx := failureService(t, mocks.NewMockGrants(gomock.NewController(t)))
	theirs := insertFailure(t, tx, store, other, &otherTender, nil, "archive_expansion")

	lifecycleFailureRoute(t, svc).keyed(lifecycleFailureCaller(tenant), http.MethodPost, "/api/v1/terminal-failures/"+theirs.String()+"/dismiss",
		map[string]any{}).refused(t, http.StatusNotFound, "TERMINAL_FAILURE_NOT_FOUND")
	assert.True(t, lifecycleFailureOpen(t, theirs), "the other tenant's failure is untouched")
	assert.Zero(t, lifecycleFailureEntries(t, otherTender))
}

func TestTerminalFailureDismissRoute_RestrictedTender_AnswersByTheCallersViewGrant(t *testing.T) {
	past := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		grant  access.Grant
		aclErr error
		status int
		code   string
	}{
		{name: "no grant", grant: access.Grant{Level: access.LevelNone}, status: http.StatusNotFound, code: "TERMINAL_FAILURE_NOT_FOUND"},
		{name: "a view grant that has expired", grant: access.Grant{Level: access.LevelView, ExpiresAt: &past}, status: http.StatusNotFound, code: "TERMINAL_FAILURE_NOT_FOUND"},
		{name: "a grant check that fails", aclErr: errcode.New(errcode.TenderACLUnavailable, ""), status: http.StatusServiceUnavailable, code: "TENDER_ACL_UNAVAILABLE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tenant, tender := acceptedTender(t)
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, tender)
			require.NoError(t, err)
			grants := mocks.NewMockGrants(gomock.NewController(t))
			grants.EXPECT().BatchCheck(gomock.Any(), tenant, gomock.Any()).Return([]access.Grant{tc.grant}, tc.aclErr).AnyTimes()
			svc, store, tx := failureService(t, grants)
			failure := insertFailure(t, tx, store, tenant, &tender, nil, "archive_expansion")

			lifecycleFailureRoute(t, svc).keyed(lifecycleFailureCaller(tenant), http.MethodPost, "/api/v1/terminal-failures/"+failure.String()+"/dismiss",
				map[string]any{}).refused(t, tc.status, tc.code)
			assert.True(t, lifecycleFailureOpen(t, failure), "the failure stays open")
			assert.Zero(t, lifecycleFailureEntries(t, tender))
		})
	}
}

func TestTerminalFailureDismissRoute_FailureWithNoTender_ChainsTheEvidenceOnTheTenant(t *testing.T) {
	tenant, _ := acceptedTender(t)
	// The Grants mock is strict: any grant check fails the test.
	svc, store, tx := failureService(t, mocks.NewMockGrants(gomock.NewController(t)))
	failure := insertFailure(t, tx, store, tenant, nil, nil, "archive_expansion")

	got := lifecycleFailureRoute(t, svc).keyed(lifecycleFailureCaller(tenant), http.MethodPost, "/api/v1/terminal-failures/"+failure.String()+"/dismiss",
		map[string]any{}).ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, lifecycle.ResolutionDismissed, got["resolution"])
	assert.Nil(t, got["tender_id"])
	assert.Equal(t, 1, lifecycleFailureEntries(t, tenant), "the entry is chained on the tenant id")
}

func TestTerminalFailureDismissRoute_SameKeyAndBodyRepeated_AnswersTheFirstRecordWithoutDismissingAgain(t *testing.T) {
	tenant, tender := acceptedTender(t)
	svc, store, tx := failureService(t, mocks.NewMockGrants(gomock.NewController(t)))
	failure := insertFailure(t, tx, store, tenant, &tender, nil, "archive_expansion")
	api, caller, key := lifecycleFailureRoute(t, svc), lifecycleFailureCaller(tenant), uuid.NewString()
	path, body := "/api/v1/terminal-failures/"+failure.String()+"/dismiss", map[string]any{"note": "not needed"}

	first := api.do(caller, http.MethodPost, path, body, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	second := api.do(caller, http.MethodPost, path, body, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, first, second, "the repeat answers the first record")
	assert.Equal(t, 1, lifecycleFailureEntries(t, tender), "one evidence entry")
}

func TestTerminalFailureDismissRoute_TwoCallsForOneFailure_OneAnswers200AndTheOther409(t *testing.T) {
	tenant, tender := acceptedTender(t)
	svc, store, tx := failureService(t, mocks.NewMockGrants(gomock.NewController(t)))
	failure := insertFailure(t, tx, store, tenant, &tender, nil, "archive_expansion")
	api, caller := lifecycleFailureRoute(t, svc), lifecycleFailureCaller(tenant)
	path := "/api/v1/terminal-failures/" + failure.String() + "/dismiss"

	// A second connection holds the Tender's row, so both calls park on the Tender lock before either resolves.
	ctx := context.Background()
	holder, err := admin(t).Begin(ctx)
	require.NoError(t, err)
	released := false
	release := func() {
		if !released {
			released = true
			require.NoError(t, holder.Rollback(ctx))
		}
	}
	defer release()
	var holderPID int
	require.NoError(t, holder.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID))
	_, err = holder.Exec(ctx, `SELECT 1 FROM tender WHERE id = $1 FOR UPDATE`, tender)
	require.NoError(t, err)

	var wg sync.WaitGroup
	var first, second *apiResponse
	wg.Go(func() { first = api.keyed(caller, http.MethodPost, path, map[string]any{}) })
	wg.Go(func() { second = api.keyed(caller, http.MethodPost, path, map[string]any{}) })
	poll := admin(t)
	blocked := 0
	deadline := time.Now().Add(30 * time.Second)
	for blocked < 2 && time.Now().Before(deadline) {
		// The second waiter queues behind the first, so the count follows the chain of waiters from the holder.
		require.NoError(t, poll.QueryRow(ctx, `
			WITH RECURSIVE waiting(pid) AS (
				SELECT pid FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))
				UNION
				SELECT a.pid FROM pg_stat_activity a JOIN waiting w ON w.pid = ANY(pg_blocking_pids(a.pid)))
			SELECT count(*) FROM waiting`, holderPID).Scan(&blocked))
		if blocked < 2 {
			<-time.After(20 * time.Millisecond)
		}
	}
	release()
	wg.Wait()

	require.Equal(t, 2, blocked, "both calls waited on the held Tender before either resolved the failure")
	statuses := []int{first.Status, second.Status}
	assert.ElementsMatch(t, []int{http.StatusOK, http.StatusConflict}, statuses, "bodies: %s %s", first.Body, second.Body)
	for _, r := range []*apiResponse{first, second} {
		if r.Status == http.StatusConflict {
			assert.Equal(t, "TERMINAL_FAILURE_RESOLVED", r.Code())
		}
	}
	assert.Equal(t, 1, lifecycleFailureEntries(t, tender))
}

func TestTerminalFailureListRoute_OpenRecordsOfAnotherTenant_AreNeverReturned(t *testing.T) {
	tenantA, tenderA := acceptedTender(t)
	tenantB, tenderB := acceptedTender(t)
	svc, store, tx := failureService(t, mocks.NewMockGrants(gomock.NewController(t)))
	mineOpen := insertFailure(t, tx, store, tenantA, &tenderA, nil, "stage_start")
	mineNoTender := insertFailure(t, tx, store, tenantA, nil, nil, "stage_start")
	theirs := insertFailure(t, tx, store, tenantB, &tenderB, nil, "stage_start")
	theirsNoTender := insertFailure(t, tx, store, tenantB, nil, nil, "stage_start")
	api := lifecycleFailureRoute(t, svc)

	ids := func(caller identity.Identity, query string) []string {
		var out []string
		for _, it := range api.do(caller, http.MethodGet, "/api/v1/terminal-failures"+query, nil).ok(t, http.StatusOK).Items(t) {
			out = append(out, it["id"].(string))
		}
		return out
	}
	for _, query := range []string{"", "?operation=stage_start", "?state=all"} {
		assert.ElementsMatch(t, []string{mineOpen.String(), mineNoTender.String()}, ids(lifecycleFailureCaller(tenantA), query), "tenant A reads only its own records %q", query)
	}
	assert.ElementsMatch(t, []string{theirs.String(), theirsNoTender.String()}, ids(lifecycleFailureCaller(tenantB), ""))
	assert.Empty(t, ids(lifecycleFailureCaller(tenantA), "?tender_id="+tenderB.String()), "a Tender of another tenant names no record")
}

// ssrPackages answers whether a Package can still take a Stage, and records the Packages it was asked about.
type ssrPackages struct {
	open  bool
	asked []uuid.UUID
}

func (p *ssrPackages) TakeStage(_ context.Context, _ identity.Identity, _, packageID uuid.UUID, _ string, _ bool) error {
	p.asked = append(p.asked, packageID)
	if !p.open {
		return errcode.New(errcode.PackageStateInvalid, "")
	}
	return nil
}

// ssrEnv is a classified Tender with one Package and its per-package binding, whose service Stage start failed
// because the workflow had no published version. fix publishes it again.
type ssrEnv struct {
	*svcStartEnv
	failures *svclc.Failures
	packages *ssrPackages
	version  *uuid.UUID
}

func newSsrEnv(t *testing.T) *ssrEnv {
	t.Helper()
	e := newSvcStartEnv(t, true)
	svc, _, _ := failureService(t, mocks.NewMockGrants(gomock.NewController(t)))
	pk := &ssrPackages{open: true}
	svc.WithStageStarts(e.svc, pk)
	env := &ssrEnv{svcStartEnv: e, failures: svc, packages: pk, version: e.published}
	e.published = nil
	return env
}

func (e *ssrEnv) fix() { e.published = e.version }

// failPackageStart records the failed start of the Package's Stage, as Package creation does.
func (e *ssrEnv) failPackageStart(t *testing.T) uuid.UUID {
	t.Helper()
	p, err := e.run(t, uuid.New())
	require.NoError(t, err)
	require.Equal(t, "WORKFLOW_NOT_PUBLISHED", p.Fault)
	return ssrOpenFailure(t, e.tender)
}

// failPackageListStart records the failed start of the package list approval that found no drafting Package.
func (e *ssrEnv) failPackageListStart(t *testing.T) uuid.UUID {
	t.Helper()
	p, err := e.svc.PlanService(e.ctx, e.id, e.tenderRow(), portlc.ServiceStart{
		StageType: lifecycle.StageSubcontractorProcurement, Cause: "package_list_approved", PerPackage: true,
	})
	require.NoError(t, err)
	require.Equal(t, "WORKFLOW_NOT_PUBLISHED", p.Fault)
	require.NoError(t, e.tx.RunInTenantTx(e.ctx, e.tenant, func(ctx context.Context) error {
		return e.svc.InsertService(ctx, e.id, e.tender, uuid.New(), p)
	}))
	return ssrOpenFailure(t, e.tender)
}

func (e *ssrEnv) replay(failureID uuid.UUID, key string) error {
	_, _, err := e.failures.Replay(e.ctx, e.id, &write.Key{Value: key, Fingerprint: key}, failureID, nil)
	return err
}

func ssrOpenFailure(t *testing.T, tender uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT id FROM terminal_failure WHERE tender_id = $1 AND resolved_at IS NULL`,
		tender).Scan(&id))
	return id
}

// ssrState is the Packages of the Tender's Stages, and its open and resolved failure records.
func ssrState(t *testing.T, tender uuid.UUID) (stages []*uuid.UUID, open, resolved int) {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT package_id FROM stage WHERE tender_id = $1`, tender)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var pkg *uuid.UUID
		require.NoError(t, rows.Scan(&pkg))
		stages = append(stages, pkg)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE resolved_at IS NULL),
		count(*) FILTER (WHERE resolved_at IS NOT NULL) FROM terminal_failure WHERE tender_id = $1`, tender).Scan(&open, &resolved))
	return stages, open, resolved
}

func TestReplayOfAServiceStageStartInsertsTheStage(t *testing.T) {
	e := newSsrEnv(t)
	failure := e.failPackageStart(t)
	e.fix()

	require.NoError(t, e.replay(failure, "ssr-1"))

	stages, open, resolved := ssrState(t, e.tender)
	require.Len(t, stages, 1, "the replay runs the start again (§7.1.30 step 4)")
	assert.Equal(t, &e.pkg, stages[0])
	assert.Equal(t, 0, open)
	assert.Equal(t, 1, resolved)
	assert.Equal(t, []uuid.UUID{e.pkg}, e.packages.asked)
	assert.Contains(t, entryTypes(t, e.tender), "StageStarted")
}

func TestReplayOfAServiceStageStartWithTheFaultStillThereWritesANewRecord(t *testing.T) {
	e := newSsrEnv(t)
	failure := e.failPackageStart(t)

	require.NoError(t, e.replay(failure, "ssr-2"))

	stages, open, resolved := ssrState(t, e.tender)
	assert.Empty(t, stages)
	assert.Equal(t, 1, open, "the start fails again and records its fault (§7.1.22 step 5)")
	assert.Equal(t, 1, resolved)
	assert.NotEqual(t, failure, ssrOpenFailure(t, e.tender))
}

// failEvaluationStart records the failed start of the Package's evaluation Stage, as the close job does, with the Package
// in offers_received, and has the replay ask the real Packages.
func (e *ssrEnv) failEvaluationStart(t *testing.T) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	_, err := admin(t).Exec(ctx, `UPDATE stage_workflow_binding SET stage_type = 'vendor_bid_evaluation' WHERE tenant_id = $1`, e.tenant)
	require.NoError(t, err)
	for _, state := range []string{"issued", "offers_received"} {
		_, err = admin(t).Exec(ctx, `UPDATE package SET state = $2, offer_due_at = now() WHERE id = $1`, e.pkg, state)
		require.NoError(t, err)
	}
	p, err := e.svc.PlanService(e.ctx, e.id, e.tenderRow(), portlc.ServiceStart{
		StageType: lifecycle.StageVendorBidEvaluation, PackageID: &e.pkg, Cause: "package_closed",
	})
	require.NoError(t, err)
	require.Equal(t, "WORKFLOW_NOT_PUBLISHED", p.Fault)
	require.NoError(t, e.tx.RunInTenantTx(e.ctx, e.tenant, func(ctx context.Context) error {
		return e.svc.InsertService(ctx, e.id, e.tender, uuid.New(), p)
	}))
	e.failures.WithStageStarts(e.svc, svcproc.NewPackages(svcproc.PackageDeps{
		Store: pgproc.NewStore(tenantPool(t, postgres.RoleApp)), Evidence: pgevidence.NewLog(),
	}))
	return ssrOpenFailure(t, e.tender)
}

func (e *ssrEnv) packageState(t *testing.T) (state string) {
	t.Helper()
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM package WHERE id = $1`, e.pkg).Scan(&state))
	return state
}

func TestReplayOfAnEvaluationStartMovesThePackageToUnderEvaluation(t *testing.T) {
	e := newSsrEnv(t)
	failure := e.failEvaluationStart(t)
	e.fix()

	require.NoError(t, e.replay(failure, "ssr-eval"))

	assert.Equal(t, "under_evaluation", e.packageState(t), "as the close job does with the start it makes (§7.5.3 step 8)")
	assert.Contains(t, entryTypes(t, e.tender), "PackageMoved")
}

func TestReplayOfAStageStartTheStateOfThePackageRefuses(t *testing.T) {
	for name, c := range map[string]struct {
		fail    func(*ssrEnv, *testing.T) uuid.UUID
		arrange string
	}{
		"an evaluation that is already live":              {(*ssrEnv).failEvaluationStart, "live"},
		"a package workflow of a Package that was issued": {(*ssrEnv).failPackageStart, "issued"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSsrEnv(t)
			failure := c.fail(e, t)
			e.fix()
			e.failures.WithStageStarts(e.svc, svcproc.NewPackages(svcproc.PackageDeps{
				Store: pgproc.NewStore(tenantPool(t, postgres.RoleApp)), Evidence: pgevidence.NewLog(),
			}))
			switch c.arrange {
			case "live":
				stage := insertStage(t, e.tenant, e.tender, "vendor_bid_evaluation", true)
				_, err := admin(t).Exec(context.Background(), `UPDATE stage SET package_id = $2 WHERE id = $1`, stage, e.pkg)
				require.NoError(t, err)
			case "issued":
				_, err := admin(t).Exec(context.Background(), `UPDATE package SET state = 'issued', offer_due_at = now() WHERE id = $1`, e.pkg)
				require.NoError(t, err)
			}

			err := e.replay(failure, "ssr-refused")

			assert.Equal(t, "PACKAGE_STATE_INVALID", codeName(t, err))
			_, open, resolved := ssrState(t, e.tender)
			assert.Equal(t, 1, open)
			assert.Zero(t, resolved)
		})
	}
}

func TestReplayOfAServiceStageStartOfAClosedPackageIsRefused(t *testing.T) {
	e := newSsrEnv(t)
	failure := e.failPackageStart(t)
	e.fix()
	e.packages.open = false

	err := e.replay(failure, "ssr-3")

	assert.Equal(t, "PACKAGE_STATE_INVALID", codeName(t, err), "an abandoned or selected Package takes no Stage")
	stages, open, resolved := ssrState(t, e.tender)
	assert.Empty(t, stages)
	assert.Equal(t, 1, open, "the record stays open for the Tender Admin to dismiss")
	assert.Zero(t, resolved)
}

func TestReplayOfAServiceStageStartOnAClosedTenderIsRefused(t *testing.T) {
	for name, c := range map[string]struct {
		fail  func(*ssrEnv, *testing.T) uuid.UUID
		sound bool
	}{
		"a Package's start":                   {fail: (*ssrEnv).failPackageStart, sound: true},
		"a Package's start with the fault":    {fail: (*ssrEnv).failPackageStart},
		"a package list approval, no Package": {fail: (*ssrEnv).failPackageListStart, sound: true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSsrEnv(t)
			failure := c.fail(e, t)
			if c.sound {
				e.fix()
			}
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = 'lost' WHERE id = $1`, e.tender)
			require.NoError(t, err)

			err = e.replay(failure, "ssr-closed")

			require.Error(t, err, "a closed Tender takes no Stage (§7.1.30 step 4)")
			assert.Equal(t, "TENDER_CLOSED", codeName(t, err))
			stages, open, resolved := ssrState(t, e.tender)
			assert.Empty(t, stages)
			assert.Equal(t, 1, open, "the record stays open for the Tender Admin to dismiss")
			assert.Zero(t, resolved)
			assert.Equal(t, failure, ssrOpenFailure(t, e.tender))
		})
	}
}

func TestReplayOfAPackageListFaultWithNoPackage(t *testing.T) {
	t.Run("a binding now sound resolves the record and starts nothing", func(t *testing.T) {
		e := newSsrEnv(t)
		failure := e.failPackageListStart(t)
		e.fix()

		require.NoError(t, e.replay(failure, "ssr-4"))

		stages, open, resolved := ssrState(t, e.tender)
		assert.Empty(t, stages, "no Package waited on this record; a later Package started its own Stage")
		assert.Equal(t, 0, open)
		assert.Equal(t, 1, resolved)
		assert.Empty(t, e.packages.asked)
	})
	t.Run("a binding still faulty writes a new record", func(t *testing.T) {
		e := newSsrEnv(t)
		failure := e.failPackageListStart(t)

		require.NoError(t, e.replay(failure, "ssr-5"))

		stages, open, resolved := ssrState(t, e.tender)
		assert.Empty(t, stages)
		assert.Equal(t, 1, open)
		assert.Equal(t, 1, resolved)
		assert.NotEqual(t, failure, ssrOpenFailure(t, e.tender))
	})
}

func TestReplayOfAServiceStageStartWithAFailedReadChangesNothing(t *testing.T) {
	e := newSsrEnv(t)
	failure := e.failPackageStart(t)
	e.fix()
	e.principalErr = errcode.New(errcode.AutomationPrincipalRevoked, "")

	err := e.replay(failure, "ssr-6")

	assert.Equal(t, "AUTOMATION_PRINCIPAL_REVOKED", codeName(t, err), "the reads run before the replay's transaction")
	stages, open, resolved := ssrState(t, e.tender)
	assert.Empty(t, stages)
	assert.Equal(t, 1, open)
	assert.Zero(t, resolved)
}

func TestReplayOfAServiceStageStartWithoutItsReplayIsNotSupported(t *testing.T) {
	e := newSsrEnv(t)
	failure := e.failPackageStart(t)
	svc, _, _ := failureService(t, mocks.NewMockGrants(gomock.NewController(t)))

	_, _, err := svc.Replay(e.ctx, e.id, &write.Key{Value: "ssr-7", Fingerprint: "ssr-7"}, failure, nil)

	assert.Equal(t, "REPLAY_NOT_SUPPORTED", codeName(t, err))
	_, open, _ := ssrState(t, e.tender)
	assert.Equal(t, 1, open)
}
