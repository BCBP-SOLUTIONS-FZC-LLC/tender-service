//go:build integration

package postgres_test

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// fakeEngine answers the starts of the Stages a test names and leaves every
// other claimed Stage unavailable.
type fakeEngine struct {
	mu      sync.Mutex
	starts  map[uuid.UUID]error
	started map[uuid.UUID]uuid.UUID
	steps   []portlc.Step
	// every answers the start of a Stage the test does not name, when set.
	every *error
	// down makes the caller's task read fail.
	down bool
	// completed records who completed each task; afterComplete, afterDefer and afterForce are the open tasks after
	// each step action.
	completed map[uuid.UUID]uuid.UUID
	// deferred records who deferred each task.
	deferred      map[uuid.UUID]uuid.UUID
	afterComplete []portlc.Step
	afterDefer    []portlc.Step
	afterForce    []portlc.Step
	// overrideErr fails the assignee override; completeErr fails every task completion.
	overrideErr error
	completeErr error
	// completeAs, when set, is the user the engine records as the completer of a task instead of the caller.
	completeAs *uuid.UUID
	// systemCompleted lists the tasks completed through the internal route, as the system caller.
	systemCompleted []uuid.UUID
	// taskErr fails the read of a task.
	taskErr error
	// onForceBack, when set, runs after the engine moved the instance and before the call answers, as the event the
	// engine publishes for the move can reach the service before the request continues (§7.3.12 steps 6 and 9).
	onForceBack func()
	// moves counts the moves of the instance, which raise its record version as the engine does.
	moves int64
	// arriving are the steps the engine shows after its first read of an instance it moved: arrives marks them pending.
	arriving []portlc.Step
	arrives  bool
	// instanceLive, when set, answers the system read of an instance with these live nodes.
	instanceLive []string
}

func (e *fakeEngine) OpenSteps(_ context.Context, _ identity.Identity, instanceID, assignee *uuid.UUID) ([]portlc.Step, error) {
	var out []portlc.Step
	for _, st := range e.steps {
		if (instanceID == nil || st.InstanceID == *instanceID) && (assignee == nil || slices.Contains(st.Holders, *assignee)) {
			out = append(out, st)
		}
	}
	return out, nil
}

func (e *fakeEngine) RevokedUserSteps(ctx context.Context, tenantID, userID uuid.UUID) ([]portlc.Step, error) {
	return e.OpenSteps(ctx, identity.Identity{TenantID: tenantID, System: true}, nil, &userID)
}

func (e *fakeEngine) Start(_ context.Context, _ uuid.UUID, req portlc.StartRequest) (portlc.Instance, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	err, ok := e.starts[req.StageID]
	if !ok && e.every != nil {
		err, ok = *e.every, true
	}
	if !ok {
		return portlc.Instance{}, &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}
	}
	if err != nil {
		return portlc.Instance{}, err
	}
	id := uuid.New()
	e.started[req.StageID] = id
	return portlc.Instance{ID: id, Status: lifecycle.InstanceRunning}, nil
}

func (e *fakeEngine) MyOpenSteps(ctx context.Context, caller identity.Identity) ([]portlc.Step, bool, error) {
	if e.down {
		return nil, false, e.unavailable()
	}
	steps, err := e.OpenSteps(ctx, caller, nil, &caller.UserID)
	return steps, true, err
}

func (e *fakeEngine) WorkListSteps(ctx context.Context, caller identity.Identity) ([]portlc.Step, bool, error) {
	return e.MyOpenSteps(ctx, caller)
}

func (e *fakeEngine) unavailable() error {
	return &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}
}

func (e *fakeEngine) Instance(_ context.Context, _ uuid.UUID, id uuid.UUID) (portlc.Instance, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.instanceLive != nil {
		return portlc.Instance{ID: id, Status: lifecycle.InstanceRunning, LiveNodes: e.instanceLive}, nil
	}
	if e.down {
		return portlc.Instance{}, e.unavailable()
	}
	inst := portlc.Instance{ID: id, Status: lifecycle.InstanceRunning}
	for _, s := range e.steps {
		if s.InstanceID == id {
			s.Status = "READY"
			inst.Tasks = append(inst.Tasks, s)
			inst.LiveNodes = append(inst.LiveNodes, s.NodeKey)
		}
	}
	return inst, nil
}

// SystemTask is the internal task read: it answers what Task answers, whoever asks.
func (e *fakeEngine) SystemTask(ctx context.Context, _ uuid.UUID, taskID uuid.UUID) (portlc.Task, error) {
	return e.Task(ctx, identity.Identity{}, taskID)
}

func (e *fakeEngine) FindByBusinessKey(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (portlc.Instance, bool, error) {
	return portlc.Instance{}, false, e.unavailable()
}

func (e *fakeEngine) ListLiveInstances(context.Context, uuid.UUID) ([]portlc.Instance, error) {
	return nil, e.unavailable()
}

func (e *fakeEngine) Pause(context.Context, uuid.UUID, portlc.Instance) error { return e.unavailable() }
func (e *fakeEngine) Resume(context.Context, uuid.UUID, portlc.Instance) error {
	return e.unavailable()
}
func (e *fakeEngine) Cancel(context.Context, uuid.UUID, portlc.Instance) error {
	return e.unavailable()
}
func (e *fakeEngine) MoveBaseDate(context.Context, uuid.UUID, portlc.Instance, time.Time) error {
	return e.unavailable()
}

func stageRetry(t *testing.T, engine *fakeEngine) *svclc.StageRetry {
	t.Helper()
	return stageRetryWith(t, engine, nil)
}

// stageRetryWith builds the job with every port it depends on wrapped by f, when f is set.
func stageRetryWith(t *testing.T, engine *fakeEngine, f *faults) *svclc.StageRetry {
	t.Helper()
	pool := tenantPool(t, postgres.RoleLoop)
	logger := mocks.NewMockLogger(gomock.NewController(t))
	logger.EXPECT().Error(gomock.Any(), gomock.Any()).AnyTimes()
	logger.EXPECT().Warn(gomock.Any(), gomock.Any()).AnyTimes()
	cfg := svclc.StageRetryConfig{
		Policy: lifecycle.RetryPolicy{Base: 15 * time.Second, Cap: 15 * time.Minute, Jitter: 0.2, MaxTries: 24},
		Lease:  2 * time.Minute, Batch: 500,
	}
	return svclc.NewStageRetry(cfg, wrapped[port.Transactor](t, f, "Tx", mocks.NewMockTransactor, port.Transactor(postgres.NewTransactor(pool))),
		wrapped[portlc.EngineStore](t, f, "Store", lifecyclemocks.NewMockEngineStore, portlc.EngineStore(pglc.NewStore(pool))),
		wrapped[portlc.WorkflowEngine](t, f, "Engine", lifecyclemocks.NewMockWorkflowEngine, portlc.WorkflowEngine(engine)),
		wrapped[port.EvidenceLog](t, f, "Evidence", mocks.NewMockEvidenceLog, pgevidence.NewLog()),
		wrapped[port.Outbox](t, f, "Outbox", mocks.NewMockOutbox, postgres.NewOutbox()), logger)
}

type stageRow struct {
	state, applied string
	instance       *uuid.UUID
	attempts       int
	parked         bool
}

func readStage(t *testing.T, id uuid.UUID) stageRow {
	t.Helper()
	var r stageRow
	var applied *string
	require.NoError(t, admin(t).QueryRow(context.Background(), `
		SELECT state::text, engine_applied::text, workflow_instance_id, engine_attempts, engine_next_attempt_at = 'infinity'
		FROM stage WHERE id = $1`, id).Scan(&r.state, &applied, &r.instance, &r.attempts, &r.parked))
	if applied != nil {
		r.applied = *applied
	}
	return r
}

func acceptedTender(t *testing.T) (uuid.UUID, uuid.UUID) {
	t.Helper()
	tenant, tender := uuid.New(), uuid.New()
	// The engine-call claim takes a batch across tenants, so the Stages earlier tests left due are leased away from it
	// for the hour with the database's clock.
	_, err := admin(t).Exec(context.Background(), `UPDATE stage SET engine_next_attempt_at = now() + interval '1 hour'
		WHERE engine_next_attempt_at <= now() AND tender_id <> $1`, tender)
	require.NoError(t, err)
	require.NoError(t, insertTender(asTenant(tenant), tenantPool(t, postgres.RoleApp), tender, tenant))
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET state = 'assessing' WHERE id = $1`, tender)
	require.NoError(t, err)
	return tenant, tender
}

func TestStageRetryStartsTheStage(t *testing.T) {
	tenant, tender := acceptedTender(t)
	stage := insertStage(t, tenant, tender, "bid_preparation", false)
	engine := &fakeEngine{starts: map[uuid.UUID]error{stage: nil}, started: map[uuid.UUID]uuid.UUID{}}

	ticks := 0
	n, err := stageRetry(t, engine).RunOnce(port.WithTick(context.Background(), func() { ticks++ }))
	require.NoError(t, err)
	assert.Positive(t, n)
	assert.Equal(t, n, ticks, "the pass ticks the loop after each claimed Stage (§15.4 rule 5)")

	row := readStage(t, stage)
	require.NotNil(t, row.instance)
	assert.Equal(t, engine.started[stage], *row.instance)
	assert.Equal(t, "running", row.applied)
	assert.Zero(t, row.attempts)
}

func TestClaimStageStartRecordsTheFirstStartSent(t *testing.T) {
	tenant, tender := acceptedTender(t)
	stage := insertStage(t, tenant, tender, "bid_preparation", false)
	ctx := context.Background()
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	sentAt := func() (at *time.Time) {
		require.NoError(t, admin(t).QueryRow(ctx, `SELECT engine_start_sent_at FROM stage WHERE id = $1`, stage).Scan(&at))
		return at
	}

	claimed, err := store.ClaimStageStart(asTenant(tenant), tenant, stage, 0)
	require.NoError(t, err)
	require.True(t, claimed)
	first := sentAt()
	require.NotNil(t, first, "a start the engine may have taken is recorded, so a later cancel stops it (§7.1.20 step 1)")

	claimed, err = store.ClaimStageStart(asTenant(tenant), tenant, stage, 0)
	require.NoError(t, err)
	require.True(t, claimed)
	assert.Equal(t, *first, *sentAt(), "the first send stays")
}

func TestClaimStageStartLeavesANeverSentStartOfAPausedStage(t *testing.T) {
	tenant, tender := acceptedTender(t)
	stage := insertStage(t, tenant, tender, "bid_preparation", false)
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	_, err := admin(t).Exec(context.Background(), `UPDATE stage SET engine_wanted = 'paused' WHERE id = $1`, stage)
	require.NoError(t, err)

	claimed, err := store.ClaimStageStart(asTenant(tenant), tenant, stage, 0)

	require.NoError(t, err)
	assert.False(t, claimed, "the start waits for the resume (§7.1.20 steps 1 and 5)")
}

func TestStageRetryTransientFailureBacksOff(t *testing.T) {
	tenant, tender := acceptedTender(t)
	stage := insertStage(t, tenant, tender, "bid_preparation", false)
	engine := &fakeEngine{starts: map[uuid.UUID]error{}, started: map[uuid.UUID]uuid.UUID{}}

	_, err := stageRetry(t, engine).RunOnce(context.Background())
	require.NoError(t, err)

	row := readStage(t, stage)
	assert.Nil(t, row.instance)
	assert.Equal(t, 1, row.attempts)
	assert.False(t, row.parked)
	var started bool
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT engine_start_sent_at IS NOT NULL FROM stage WHERE id = $1`, stage).Scan(&started))
	assert.True(t, started, "the claim records the first start (§7.1.20 step 1)")
}

func TestStageRetryRefusedStartCancelsTheStage(t *testing.T) {
	tenant, tender := acceptedTender(t)
	stage := insertStage(t, tenant, tender, "bid_preparation", false)
	refused := &portlc.EngineError{Kind: portlc.EngineRefused, Code: "ASSIGNEE_INELIGIBLE"}
	engine := &fakeEngine{starts: map[uuid.UUID]error{stage: refused}, started: map[uuid.UUID]uuid.UUID{}}

	_, err := stageRetry(t, engine).RunOnce(context.Background())
	require.NoError(t, err)

	row := readStage(t, stage)
	assert.Equal(t, "cancelled", row.state)
	assert.Equal(t, "cancelled", row.applied)

	ctx := context.Background()
	var op, code string
	var attempts int
	require.NoError(t, admin(t).QueryRow(ctx,
		`SELECT operation, error_code, attempts FROM terminal_failure WHERE subject_id = $1`, stage).Scan(&op, &code, &attempts))
	assert.Equal(t, []any{"stage_start", "ASSIGNEE_INELIGIBLE", 1}, []any{op, code, attempts})

	rows, err := admin(t).Query(ctx, `SELECT entry_type FROM evidence_log WHERE chain_key = $1 ORDER BY seq`, tender)
	require.NoError(t, err)
	var types []string
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		types = append(types, s)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []string{"StageCancelled", "StageStartRefused", "TerminalFailureRecorded"}, types)

	var events int
	require.NoError(t, admin(t).QueryRow(ctx,
		`SELECT count(*) FROM outbox_events WHERE event_type = 'TenderStageStartFailed' AND ordering_key = $1`, tender.String()).Scan(&events))
	assert.Equal(t, 1, events)
}

func TestStageRetryRefusedServiceStartBacksOffAndEndsAtTheBound(t *testing.T) {
	tenant, tender := acceptedTender(t)
	stage := insertStage(t, tenant, tender, "bid_preparation", false)
	ctx := context.Background()
	_, err := admin(t).Exec(ctx, `UPDATE stage SET started_by_service = true WHERE id = $1`, stage)
	require.NoError(t, err)
	refused := &portlc.EngineError{Kind: portlc.EngineRefused, Code: "VERSION_NOT_PUBLISHED"}
	engine := &fakeEngine{starts: map[uuid.UUID]error{stage: refused}, started: map[uuid.UUID]uuid.UUID{}}

	_, err = stageRetry(t, engine).RunOnce(ctx)
	require.NoError(t, err)
	row := readStage(t, stage)
	assert.Equal(t, []any{"in_progress", 1}, []any{row.state, row.attempts}, "a refusal of a start by the service is retried (§7.1.20 step 15)")
	var later bool
	require.NoError(t, admin(t).QueryRow(ctx,
		`SELECT engine_next_attempt_at > clock_timestamp() + interval '5 seconds' FROM stage WHERE id = $1`, stage).Scan(&later))
	assert.True(t, later, "the next attempt waits the backoff of step 14")
	var failures int
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT count(*) FROM terminal_failure WHERE subject_id = $1`, stage).Scan(&failures))
	assert.Zero(t, failures)

	_, err = admin(t).Exec(ctx, `UPDATE stage SET engine_attempts = 23, engine_next_attempt_at = now() WHERE id = $1`, stage)
	require.NoError(t, err)
	_, err = stageRetry(t, engine).RunOnce(ctx)
	require.NoError(t, err)
	row = readStage(t, stage)
	assert.Equal(t, "cancelled", row.state, "the start ends at the 24th failed attempt")
	var attempts int
	require.NoError(t, admin(t).QueryRow(ctx,
		`SELECT attempts FROM terminal_failure WHERE subject_id = $1 AND operation = 'stage_start'`, stage).Scan(&attempts))
	assert.Equal(t, 24, attempts)
}

func TestStageRetryClaimsOnlyStagesWithWork(t *testing.T) {
	tenant, tender := acceptedTender(t)
	idle := insertStage(t, tenant, tender, "bid_preparation", false)
	_, err := admin(t).Exec(context.Background(), `UPDATE stage SET base_date = now() + interval '9 days',
		engine_wanted = 'cancelled', engine_applied = 'cancelled', state = 'cancelled' WHERE id = $1`, idle)
	require.NoError(t, err)

	engine := &fakeEngine{starts: map[uuid.UUID]error{}, started: map[uuid.UUID]uuid.UUID{}}
	_, err = stageRetry(t, engine).RunOnce(context.Background())
	require.NoError(t, err)
	var due bool
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT engine_next_attempt_at <= now() FROM stage WHERE id = $1`, idle).Scan(&due))
	assert.True(t, due, "a Stage with no instance is not claimed for its base date (§7.1.20 step 19)")
}

func TestClosingTenderCancelsAPendingStart(t *testing.T) {
	svc := tenderService(t)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(id.TenantID)
	d, _, err := svc.Create(ctx, id, &write.Key{Value: "c", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	_, _, err = svc.Accept(ctx, id, &write.Key{Value: "a", Fingerprint: "a"}, d.ID, nil)
	require.NoError(t, err)
	pending := insertStage(t, id.TenantID, d.ID, "bid_preparation", false)

	_, _, err = svc.CounterpartyWithdrawal(ctx, id, &write.Key{Value: "w", Fingerprint: "w"}, d.ID, svclc.Withdrawal{Party: "Client", Reason: "x"})
	require.NoError(t, err)
	var wanted string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT engine_wanted::text FROM stage WHERE id = $1`, pending).Scan(&wanted))
	assert.Equal(t, "cancelled", wanted, "a start still pending is cancelled with the closing Tender (§7.1.13)")
}

func TestEngineStoreClaimsTheTendersCallsParksAndRecordsBaseDates(t *testing.T) {
	tenant, tender := acceptedTender(t)
	stage := insertStage(t, tenant, tender, "bid_preparation", true)
	idle := insertStage(t, tenant, tender, "expression_of_interest", true)
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	ctx := asTenant(tenant)
	_, err := admin(t).Exec(context.Background(), `UPDATE stage SET engine_wanted = 'paused' WHERE id = $1`, stage)
	require.NoError(t, err)

	got, err := store.ClaimTenderEngineCalls(ctx, tenant, tender, 10*time.Minute)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{stage}, got, "only the Stage whose applied posture differs from the wanted one is claimed")
	var leased bool
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT engine_next_attempt_at > now() FROM stage WHERE id = $1`, stage).Scan(&leased))
	assert.True(t, leased, "the claim holds a lease on the call")
	again, err := store.ClaimTenderEngineCalls(ctx, tenant, tender, 10*time.Minute)
	require.NoError(t, err)
	assert.Empty(t, again, "a leased call is not claimed twice")
	assert.False(t, readStage(t, idle).parked)

	require.NoError(t, store.Park(ctx, tenant, stage))
	assert.True(t, readStage(t, stage).parked, "a parked call waits for a replay")

	sent := time.Date(2027, 1, 22, 12, 0, 0, 0, time.UTC)
	require.NoError(t, store.RecordBaseDateApplied(ctx, tenant, stage, sent))
	var applied time.Time
	var due bool
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT base_date_applied, engine_next_attempt_at <= now() FROM stage WHERE id = $1`, stage).Scan(&applied, &due))
	assert.True(t, applied.Equal(sent), "the base date the engine accepted is recorded: %v", applied)
	assert.True(t, due, "the call is due again so a later move is sent")
	assert.False(t, readStage(t, stage).parked)
}

// lifecycleResumeEngine is an engine that remembers which instances it paused, so a read answers what the calls made.
type lifecycleResumeEngine struct {
	*fakeEngine
	mu       sync.Mutex
	paused   map[uuid.UUID]bool
	readDown bool
	ended    bool
	calls    []string
}

func (e *lifecycleResumeEngine) setReadDown() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.readDown = true
}

func (e *lifecycleResumeEngine) setEnded() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ended = true
}

func (e *lifecycleResumeEngine) made() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.calls)
}

func (e *lifecycleResumeEngine) Instance(_ context.Context, _ uuid.UUID, id uuid.UUID) (portlc.Instance, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.readDown {
		return portlc.Instance{}, e.unavailable()
	}
	status := lifecycle.InstanceRunning
	if e.paused[id] {
		status = lifecycle.InstancePaused
	}
	if e.ended {
		status = lifecycle.InstanceCompleted
	}
	return portlc.Instance{ID: id, Status: status}, nil
}

func (e *lifecycleResumeEngine) Pause(_ context.Context, _ uuid.UUID, inst portlc.Instance) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.paused[inst.ID] = true
	e.calls = append(e.calls, "pause")
	return nil
}

func (e *lifecycleResumeEngine) Resume(_ context.Context, _ uuid.UUID, inst portlc.Instance) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.paused[inst.ID] = false
	e.calls = append(e.calls, "resume")
	return nil
}

func (e *lifecycleResumeEngine) Start(ctx context.Context, tenant uuid.UUID, req portlc.StartRequest) (portlc.Instance, error) {
	e.mu.Lock()
	e.calls = append(e.calls, "start")
	e.mu.Unlock()
	return e.fakeEngine.Start(ctx, tenant, req)
}

func lifecycleResumeEngineFor(starts map[uuid.UUID]error) *lifecycleResumeEngine {
	return &lifecycleResumeEngine{
		fakeEngine: &fakeEngine{starts: starts, started: map[uuid.UUID]uuid.UUID{}}, paused: map[uuid.UUID]bool{},
	}
}

func lifecycleResumeRetry(t *testing.T, engine portlc.WorkflowEngine) *svclc.StageRetry {
	t.Helper()
	pool := tenantPool(t, postgres.RoleLoop)
	logger := mocks.NewMockLogger(gomock.NewController(t))
	logger.EXPECT().Error(gomock.Any(), gomock.Any()).AnyTimes()
	logger.EXPECT().Warn(gomock.Any(), gomock.Any()).AnyTimes()
	cfg := svclc.StageRetryConfig{
		Policy: lifecycle.RetryPolicy{Base: 15 * time.Second, Cap: 15 * time.Minute, Jitter: 0.2, MaxTries: 24},
		Lease:  2 * time.Minute, Batch: 500,
	}
	return svclc.NewStageRetry(cfg, postgres.NewTransactor(pool), pglc.NewStore(pool), engine, pgevidence.NewLog(), postgres.NewOutbox(), logger)
}

func TestResume_InlineSettle_PausedInstance_IsResumedOrLeftToTheJobWhenItsReadFails(t *testing.T) {
	cases := []struct {
		name         string
		readDown     bool
		ended        bool
		wantCalls    []string
		wantPending  int
		wantApplied  string
		wantAttempts int
		wantEnded    bool
	}{
		{name: "the instance is read and resumed", wantCalls: []string{"pause", "resume"}, wantApplied: "running"},
		{name: "the instance ended meanwhile and no call is made", ended: true, wantCalls: []string{"pause"}, wantApplied: "running", wantEnded: true},
		{name: "the instance read fails and the call is left to the job", readDown: true, wantCalls: []string{"pause"}, wantPending: 1, wantApplied: "paused", wantAttempts: 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			svc := tenderService(t)
			id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
			ctx := asTenant(id.TenantID)
			tender := movedTender(t, svc, id, "assessing")
			stage := insertStage(t, id.TenantID, tender, "bid_preparation", true)
			engine := lifecycleResumeEngineFor(map[uuid.UUID]error{})
			svc.WithEngine(lifecycleResumeRetry(t, engine))

			held, _, err := svc.Hold(ctx, id, &write.Key{Value: "hold", Fingerprint: "h"}, tender, svclc.Hold{Reason: "client asked"})
			require.NoError(t, err)
			require.Zero(t, held.EngineCallsPending)
			require.Equal(t, "paused", readStage(t, stage).applied)
			if c.readDown {
				engine.setReadDown()
			}
			if c.ended {
				engine.setEnded()
			}

			resumed, _, err := svc.Resume(ctx, id, &write.Key{Value: "resume", Fingerprint: "r"}, tender, "client is back")
			require.NoError(t, err)
			assert.Equal(t, lifecycle.StateAssessing, resumed.State)
			assert.Equal(t, c.wantPending, resumed.EngineCallsPending)
			assert.Equal(t, c.wantCalls, engine.made())
			row := readStage(t, stage)
			assert.Equal(t, c.wantApplied, row.applied)
			assert.Equal(t, c.wantAttempts, row.attempts)
			var ended bool
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT engine_ended_at IS NOT NULL FROM stage WHERE id = $1`, stage).Scan(&ended))
			assert.Equal(t, c.wantEnded, ended)
		})
	}
}

func TestResume_InlineSettle_StageWithoutAnInstance_IsStartedByTheJob(t *testing.T) {
	svc := tenderService(t)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	tender := movedTender(t, svc, id, "assessing", "on_hold")
	// The job's claim takes a batch across tenants, so the Stages other tests left due are leased away from it.
	_, err := admin(t).Exec(context.Background(), `UPDATE stage SET engine_next_attempt_at = now() + interval '1 hour'
		WHERE engine_next_attempt_at <= now() AND tender_id <> $1`, tender)
	require.NoError(t, err)
	stage := insertStage(t, id.TenantID, tender, "bid_preparation", false)
	engine := lifecycleResumeEngineFor(map[uuid.UUID]error{stage: nil})
	retry := lifecycleResumeRetry(t, engine)
	svc.WithEngine(retry)

	resumed, _, err := svc.Resume(asTenant(id.TenantID), id, &write.Key{Value: "resume", Fingerprint: "r"}, tender, "client is back")
	require.NoError(t, err)
	assert.Equal(t, lifecycle.StateAssessing, resumed.State)
	assert.Empty(t, engine.made(), "the inline settle makes no start: a Stage without an instance is left to the job")
	assert.Nil(t, readStage(t, stage).instance)

	_, err = retry.RunOnce(context.Background())
	require.NoError(t, err)
	row := readStage(t, stage)
	require.NotNil(t, row.instance, "the job's start records the instance id")
	assert.Equal(t, engine.started[stage], *row.instance)
	assert.Equal(t, "running", row.applied)
}

func TestEngineStoreAnswersAMissingTenderAndRefusesUnencodableFailureInputs(t *testing.T) {
	tenant, tender := acceptedTender(t)
	stage := insertStage(t, tenant, tender, "bid_preparation", false)
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	ctx := asTenant(tenant)

	_, err := store.LockEngineStage(ctx, tenant, uuid.New(), stage)
	assert.ErrorIs(t, err, lifecycle.ErrNotFound, "a Stage is not locked under a Tender that does not exist")
	locked, err := store.LockEngineStage(ctx, tenant, tender, stage)
	require.NoError(t, err)
	assert.Equal(t, stage, locked.ID)

	err = store.InsertTerminalFailure(ctx, portlc.TerminalFailure{
		ID: uuid.New(), TenantID: tenant, Operation: "stage_start", Inputs: map[string]any{"unencodable": func() {}}, ErrorCode: "X", At: time.Now(),
	})
	assert.Error(t, err)
	var rows int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM terminal_failure WHERE tenant_id = $1`, tenant).Scan(&rows))
	assert.Zero(t, rows, "nothing is recorded for inputs that cannot be encoded")
}

func TestStageStartReturnsEveryStoreAndPeerFailure(t *testing.T) {
	const parked = "a failed start is recorded for the next attempt, and the job keeps its own error log (§7.1.20)"
	cases := []struct {
		name   string
		engine func(stage uuid.UUID) error
		ok     bool
	}{
		{"a start the engine accepts", func(uuid.UUID) error { return nil }, true},
		{"a start the engine refuses", func(uuid.UUID) error {
			return &portlc.EngineError{Kind: portlc.EngineRefused, Code: "ASSIGNEE_INELIGIBLE"}
		}, false},
		{"a start the engine answers late", func(uuid.UUID) error { return &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"} }, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
				tenant, tender := acceptedTender(t)
				stage := insertStage(t, tenant, tender, "bid_preparation", false)
				engine := &fakeEngine{starts: map[uuid.UUID]error{stage: c.engine(stage)}, started: map[uuid.UUID]uuid.UUID{}}
				job := stageRetryWith(t, engine, f)
				return failureScenario{writes: tenderWrites(t, tender), steps: true, run: func() error {
					outcome := job.StartInline(context.Background(), tenant, tender, stage, 5*time.Second)
					row := readStage(t, stage)
					if outcome != "" && row.state != "cancelled" {
						return fmt.Errorf("a refused start (%s) left the Stage %s", outcome, row.state)
					}
					if row.instance != nil && row.applied != "running" {
						return fmt.Errorf("a started Stage has applied %q", row.applied)
					}
					return nil
				}}
			}, map[string]string{"Tx": parked, "Store": parked, "Evidence": parked, "Outbox": parked, "Engine": parked}, nil)
		})
	}
}
