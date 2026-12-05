//go:build integration

package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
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
