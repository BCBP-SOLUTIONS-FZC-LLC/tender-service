//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// The engine fake's step actions: a completion removes the task and records who completed it; a deferral moves the
// open tasks to afterDefer.

func (e *fakeEngine) Task(_ context.Context, _ identity.Identity, taskID uuid.UUID) (portlc.Task, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.taskErr != nil {
		return portlc.Task{}, e.taskErr
	}
	if by, ok := e.completed[taskID]; ok {
		return portlc.Task{ID: taskID, Status: "COMPLETED", Assignments: []portlc.Assignment{{UserID: by, CompletedAt: new(time.Now())}}}, nil
	}
	for _, s := range e.steps {
		if s.ID == taskID {
			t := portlc.Task{ID: taskID, InstanceID: s.InstanceID, NodeKey: s.NodeKey, Status: "READY", RecordVersion: s.RecordVersion}
			for _, h := range s.Holders {
				t.Assignments = append(t.Assignments, portlc.Assignment{UserID: h, Active: true})
			}
			return t, nil
		}
	}
	return portlc.Task{ID: taskID, Status: "READY"}, nil
}

func (e *fakeEngine) CompleteTask(_ context.Context, caller identity.Identity, task portlc.Task, _ map[string]any, _ string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.completeErr != nil {
		return e.completeErr
	}
	if e.completed == nil {
		e.completed = map[uuid.UUID]uuid.UUID{}
	}
	by := caller.UserID
	if e.completeAs != nil {
		by = *e.completeAs
	}
	e.completed[task.ID] = by
	e.steps = slices.DeleteFunc(e.steps, func(s portlc.Step) bool { return s.ID == task.ID })
	e.steps = append(e.steps, e.afterComplete...)
	return nil
}

func (e *fakeEngine) DeferTask(_ context.Context, _ identity.Identity, _ portlc.Task, _, _ string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.steps = e.afterDefer
	return nil
}

func (e *fakeEngine) InstanceView(_ context.Context, _ identity.Identity, instanceID uuid.UUID) (portlc.InstanceView, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	v := portlc.InstanceView{ID: instanceID, Status: "RUNNING", RecordVersion: 1}
	for _, s := range e.steps {
		if s.InstanceID == instanceID {
			v.LiveNodes = append(v.LiveNodes, s.NodeKey)
		}
	}
	return v, nil
}

func (e *fakeEngine) ForceBack(context.Context, identity.Identity, portlc.InstanceView, string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.steps = e.afterForce
	return nil
}

func (e *fakeEngine) ForceForward(context.Context, identity.Identity, portlc.InstanceView, string, string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.steps = e.afterForce
	return nil
}

type reviewEnv struct {
	*authoringEnv
	reviewer identity.Identity
	approver identity.Identity
}

func newReviewEnv(t *testing.T) *reviewEnv {
	t.Helper()
	e := newAuthoringEnv(t)
	pool := tenantPool(t, postgres.RoleApp)
	e.deps = svcauth.Deps{
		Tx: postgres.NewTransactor(pool), Store: e.store, Reads: e.store, Tenders: svclc.NewGate(e.tenders), Engine: e.engine,
		Steps: e.engine, Failures: svclc.NewRecorder(pglc.NewStore(pool), pgevidence.NewLog(), "authoring"), Grants: e.grants,
		Profiles: e.profiles, Objects: e.objects, Crypto: openCrypto{}, Cache: e.cache, Evidence: pgevidence.NewLog(),
		Outbox: postgres.NewOutbox(), Writes: e.writes, Lease: 10 * time.Second, FileMaxBytes: 1 << 30,
		Artifacts: svcseal.NewArtifacts(pgseal.NewStore(pool), e.objects, openCrypto{}, pgevidence.NewLog()),
	}
	e.svc = svcauth.New(e.deps)
	return &reviewEnv{
		authoringEnv: e,
		reviewer:     identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{engDept: identity.LevelReviewer}},
		approver:     identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{engDept: identity.LevelApprover}},
	}
}

func (e *reviewEnv) step(node string, holder uuid.UUID) portlc.Step {
	return portlc.Step{ID: uuid.New(), InstanceID: e.instance, NodeKey: node, Status: "READY", RecordVersion: 1, Holders: []uuid.UUID{holder}}
}

// prepared submits both Sections and the Deliverable for review, leaving the review step with the reviewer.
func (e *reviewEnv) prepared(t *testing.T) (scope uuid.UUID, version uuid.UUID) {
	t.Helper()
	scope = e.section(t, "scope")
	got, _, err := e.submitDraft(t, scope, "Scope, with liquidated damages.", "s1")
	require.NoError(t, err)
	_, _, err = e.submitDraft(t, e.section(t, "method"), "Method.", "s2")
	require.NoError(t, err)
	e.engine.afterComplete = []portlc.Step{e.step("Eng/Review", e.reviewer.UserID)}
	d, err := e.reads.Deliverable(e.ctx, e.id, e.tender, e.deliverable)
	require.NoError(t, err)
	m, _, err := e.svc.SubmitForReview(e.ctx, e.preparator, &write.Key{Value: "review", Fingerprint: "r"}, e.tender, e.deliverable, d.RecordVersion)
	require.NoError(t, err)
	require.Equal(t, authoring.DeliverableInReview, m.State, "a review node makes the target In review (§7.3.8 step 4)")
	e.engine.afterComplete = nil
	return scope, got.Version.ID
}

func (e *reviewEnv) outcome(id identity.Identity, key string, section, version uuid.UUID, tier authoring.Tier, approve bool) (svcauth.OutcomeResult, bool, error) {
	s, err := e.reads.Section(e.ctx, e.id, e.tender, section)
	if err != nil {
		return svcauth.OutcomeResult{}, false, err
	}
	in := svcauth.OutcomeInput{Tier: tier, Approve: approve, ContentVersionID: version, SectionRecordVersion: s.RecordVersion}
	if !approve {
		in.Comments = []svcauth.CommentInput{{Body: "Add the programme."}}
	}
	return e.svc.RecordOutcome(e.ctx, id, &write.Key{Value: key, Fingerprint: key}, e.tender, section, in)
}

func TestReviewSubmissionRefusals(t *testing.T) {
	e := newReviewEnv(t)
	d, err := e.reads.Deliverable(e.ctx, e.id, e.tender, e.deliverable)
	require.NoError(t, err)
	_, _, err = e.svc.SubmitForReview(e.ctx, e.preparator, &write.Key{Value: "k", Fingerprint: "k"}, e.tender, e.deliverable, d.RecordVersion)
	assert.Equal(t, "DELIVERABLE_STATE_CONFLICT", codeName(t, err), "a Deliverable not In preparation (§7.3.8 step 2)")

	_, _, err = e.submitDraft(t, e.section(t, "method"), "Method.", "s1")
	require.NoError(t, err)
	d, err = e.reads.Deliverable(e.ctx, e.id, e.tender, e.deliverable)
	require.NoError(t, err)
	_, _, err = e.svc.SubmitForReview(e.ctx, e.preparator, &write.Key{Value: "k2", Fingerprint: "k2"}, e.tender, e.deliverable, d.RecordVersion)
	assert.Equal(t, "MANDATORY_SECTIONS_NOT_SUBMITTED", codeName(t, err), "the mandatory scope is Not started (§7.3.8 step 3)")
}

func TestReviewApproveCompletesTheReviewStep(t *testing.T) {
	e := newReviewEnv(t)
	scope, version := e.prepared(t)

	_, _, err := e.outcome(e.preparator, "self", scope, version, authoring.TierReview, true)
	assert.Equal(t, "NOT_STEP_HOLDER", codeName(t, err))
	e.engine.steps = append(e.engine.steps, e.step("Eng/Review", e.preparator.UserID))
	_, _, err = e.outcome(e.preparator, "self", scope, version, authoring.TierReview, true)
	assert.Equal(t, "TWO_PERSON_RULE_VIOLATION", codeName(t, err), "the author may not review (§7.3.24 rule 3)")

	res, _, err := e.outcome(e.reviewer, "approve", scope, version, authoring.TierReview, true)
	require.NoError(t, err)
	assert.Equal(t, svcauth.StepCompleted, res.StepAction, "the last tier 2 approve completes the review step (§7.3.9 step 8)")
	assert.Equal(t, authoring.DeliverableApproved, res.DeliverableState, "no approve node: In review to Approved (§7.3.9 step 13)")
	require.Len(t, res.Sections, 1)
	assert.Equal(t, authoring.SectionApproved, res.Sections[0].State)
	assert.Contains(t, outboxTypes(t, e.tender.String()), "TenderSectionReviewed")

	_, replayed, err := e.outcome(e.reviewer, "approve", scope, version, authoring.TierReview, true)
	require.NoError(t, err)
	assert.True(t, replayed)
}

func TestReturnSendsTheWorkBack(t *testing.T) {
	e := newReviewEnv(t)
	scope, version := e.prepared(t)
	e.engine.afterDefer = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}

	res, _, err := e.outcome(e.reviewer, "return", scope, version, authoring.TierReview, false)
	require.NoError(t, err)
	assert.Equal(t, svcauth.StepDeferred, res.StepAction)
	assert.Equal(t, authoring.DeliverableInPreparation, res.DeliverableState, "a return at tier 2 goes back to preparation (§7.3.9 step 18)")
	require.Len(t, res.Sections, 1)
	assert.Equal(t, authoring.SectionDrafting, res.Sections[0].State)
	assert.Equal(t, authoring.Tier(0), res.Sections[0].TierReached)
	require.Len(t, res.Outcomes, 1)
	assert.Equal(t, "Eng/Prep", *res.Outcomes[0].ReturnTargetNodeKey)
	types := outboxTypes(t, e.tender.String())
	assert.Contains(t, types, "TenderSectionReturned")
	assert.Contains(t, entryTypes(t, e.tender), "CommentAdded")
}

func TestReturnToAnUnalignedStepIsRefused(t *testing.T) {
	e := newReviewEnv(t)
	scope, version := e.prepared(t)
	e.engine.afterDefer = []portlc.Step{e.step("Eng/Other", e.preparator.UserID)}

	_, _, err := e.outcome(e.reviewer, "return", scope, version, authoring.TierReview, false)
	assert.Equal(t, "DELIVERABLE_STEP_MISALIGNED", codeName(t, err), "the target node is not live (§7.3.9 step 16)")
	var failures int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM terminal_failure WHERE subject_id = $1
		AND operation = 'force_back_unaligned'`, e.deliverable).Scan(&failures))
	assert.Equal(t, 1, failures)
	_, replayed, err := e.outcome(e.reviewer, "return", scope, version, authoring.TierReview, false)
	assert.True(t, replayed)
	assert.Equal(t, "DELIVERABLE_STEP_MISALIGNED", codeName(t, err), "the refusal is the stored answer of the key")
}

func TestApproveNodeRendersAndAReturnVoids(t *testing.T) {
	e := newReviewEnv(t)
	_, err := admin(t).Exec(context.Background(), `UPDATE deliverable SET approve_node_key = 'Eng/Approve' WHERE id = $1`, e.deliverable)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE section SET tiers = '{1,2,3}' WHERE deliverable_id = $1 AND skeleton_entry_key = 'scope'`, e.deliverable)
	require.NoError(t, err)
	scope, version := e.prepared(t)
	e.engine.afterComplete = []portlc.Step{e.step("Eng/Approve", e.approver.UserID)}

	res, _, err := e.outcome(e.reviewer, "approve", scope, version, authoring.TierReview, true)
	require.NoError(t, err)
	assert.Equal(t, authoring.DeliverableAwaitingApproval, res.DeliverableState)
	require.NotNil(t, res.ArtifactID, "the artifact is rendered before the approver (§7.3.9 step 11)")
	var state, template string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text, rendering_template FROM artifact WHERE id = $1`,
		*res.ArtifactID).Scan(&state, &template))
	assert.Equal(t, "rendered", state)
	assert.Equal(t, "builtin:plain", template)

	e.engine.afterDefer = []portlc.Step{e.step("Eng/Review", e.reviewer.UserID)}
	back, _, err := e.outcome(e.approver, "return-3", scope, version, authoring.TierApprove, false)
	require.NoError(t, err)
	assert.Equal(t, authoring.DeliverableInReview, back.DeliverableState, "a tier 3 return goes to the review node (§7.3.9 step 18)")
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM artifact WHERE id = $1`, *res.ArtifactID).Scan(&state))
	assert.Equal(t, "voided", state, "a return voids the rendered artifact")
	assert.Contains(t, entryTypes(t, e.tender), "ArtifactVoided")
}

// state names the engine fake's open and completed tasks, to tell whether a step action reached it.
func (e *fakeEngine) state() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	ids := make([]string, 0, len(e.steps)+len(e.completed))
	for _, s := range e.steps {
		ids = append(ids, "open:"+s.ID.String())
	}
	for id := range e.completed {
		ids = append(ids, "done:"+id.String())
	}
	slices.Sort(ids)
	return strings.Join(ids, ",")
}

// checkpoint records the engine fake's open and completed tasks and returns the function that puts them back.
func (e *fakeEngine) checkpoint() func() {
	e.mu.Lock()
	defer e.mu.Unlock()
	steps, completed := slices.Clone(e.steps), maps.Clone(e.completed)
	return func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.steps, e.completed = slices.Clone(steps), maps.Clone(completed)
	}
}

// failEveryStepCall is failEveryDependency for an operation that moves a workflow task. A failure before the engine moved
// the task leaves every row as it was. A failure after it rolls the transaction back and records the unapplied step
// (§7.3.1 rule 11): one terminal failure and its log entries are all that is written then.
func (e *reviewEnv) failEveryStepCall(t *testing.T, f *armedFaults, name string, op func(attempt int) error) []string {
	t.Helper()
	restore := e.engine.checkpoint()
	var failed []string
	t.Run(name, func(t *testing.T) {
		tenant := e.id.TenantID
		before := tenantRows(t, tenant)
		engineBefore := e.engine.state()
		for call := 1; call <= 300; call++ {
			f.arm(call)
			err := op(call)
			failedCall, fired := f.result()
			f.arm(0)
			if !fired {
				require.NoError(t, err, "no call was failed, so the operation completes")
				return
			}
			failed = append(failed, failedCall)
			require.Error(t, err, "a failed %s must refuse the operation", failedCall)
			assert.ErrorIs(t, err, f.err, "a failed %s is the cause", failedCall)
			// A failed read-back of the task or of the instance is no unapplied step: the retry reads it back (§7.3.1 rule 8).
			moved := e.engine.state() != engineBefore && failedCall != "Steps.Task" && failedCall != "Steps.InstanceView"
			restore()
			var failures int
			require.NoError(t, digestConn(t).QueryRow(context.Background(), `SELECT count(*) FROM terminal_failure WHERE tenant_id = $1`, tenant).Scan(&failures))
			after := tenantRows(t, tenant)
			logged := map[string]bool{"terminal_failure": true, "evidence_log": true, "chain_head": true, "evidence_entry_text": true, "outbox_events": true}
			for table, digest := range before {
				if moved && logged[table] {
					continue
				}
				assert.Equal(t, digest, after[table], "a failed %s leaves nothing written to %s", failedCall, table)
			}
			if moved {
				assert.Equal(t, 1, failures, "a failed %s after the engine moved the step records it as unapplied", failedCall)
				_, derr := digestConn(t).Exec(context.Background(), `DELETE FROM terminal_failure WHERE tenant_id = $1`, tenant)
				require.NoError(t, derr)
				before = tenantRows(t, tenant)
			} else {
				assert.Zero(t, failures, "a failed %s before the engine moved the step records nothing", failedCall)
			}
		}
		require.Fail(t, "the operation made more than 300 dependency calls")
	})
	return failed
}

// approveNodeEnv is a review environment whose Deliverable has an approve node, so that a review renders the artifact.
func newApproveNodeEnv(t *testing.T) *reviewEnv {
	t.Helper()
	e := newReviewEnv(t)
	_, err := admin(t).Exec(context.Background(), `UPDATE deliverable SET approve_node_key = 'Eng/Approve' WHERE id = $1`, e.deliverable)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE section SET tiers = '{1,2,3}' WHERE deliverable_id = $1 AND skeleton_entry_key = 'scope'`, e.deliverable)
	require.NoError(t, err)
	return e
}

func TestSubmitForReviewFailsWholeOnAnyDependencyFailure(t *testing.T) {
	for _, c := range []struct {
		name    string
		approve bool
		state   authoring.DeliverableState
		calls   []string
	}{
		{"to review", false, authoring.DeliverableInReview, []string{"Steps.CompleteTask", "Steps.Task", "Store.LockDeliverable", "Evidence.Append", "Outbox.Enqueue"}},
		{"to approval", true, authoring.DeliverableAwaitingApproval, []string{"Artifacts.Render", "Artifacts.Record", "Objects.Get", "Crypto.Decrypt", "Reads.ContentVersionsByID"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newReviewEnv(t)
			if c.approve {
				e = newApproveNodeEnv(t)
				_, err := admin(t).Exec(context.Background(), `UPDATE deliverable SET review_node_key = NULL WHERE id = $1`, e.deliverable)
				require.NoError(t, err)
				_, err = admin(t).Exec(context.Background(), `UPDATE section SET tiers = '{1,3}' WHERE deliverable_id = $1 AND skeleton_entry_key = 'scope'`, e.deliverable)
				require.NoError(t, err)
			}
			scope := e.section(t, "scope")
			_, _, err := e.submitDraft(t, scope, "Scope, with liquidated damages.", "s1")
			require.NoError(t, err)
			_, _, err = e.submitDraft(t, e.section(t, "method"), "Method.", "s2")
			require.NoError(t, err)
			next := "Eng/Review"
			holder := e.reviewer.UserID
			if c.approve {
				next, holder = "Eng/Approve", e.approver.UserID
			}
			e.engine.afterComplete = []portlc.Step{e.step(next, holder)}
			d, err := e.reads.Deliverable(e.ctx, e.id, e.tender, e.deliverable)
			require.NoError(t, err)
			f := newArmedFaults(t)
			svc := e.failing(f)

			var moved svcauth.Moved
			failed := e.failEveryStepCall(t, f, "submit", func(attempt int) error {
				var err error
				moved, _, err = svc.SubmitForReview(e.ctx, e.preparator, &write.Key{Value: fmt.Sprintf("review-%d", attempt), Fingerprint: "r"}, e.tender,
					e.deliverable, d.RecordVersion)
				return err
			})
			for _, call := range c.calls {
				assert.Contains(t, failed, call)
			}
			assert.Equal(t, c.state, moved.State)
			assert.Equal(t, c.approve, moved.ArtifactID != nil)
		})
	}
}

func TestSubmitForReviewReplaysAndRefuses(t *testing.T) {
	e := newReviewEnv(t)
	scope, _ := e.prepared(t)
	var recordVersion int64
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT record_version FROM deliverable WHERE id = $1`, e.deliverable).Scan(&recordVersion))
	require.NotZero(t, scope)

	// The key of the submission in prepared answers with the Deliverable as it is now.
	f := newArmedFaults(t)
	svc := e.failing(f)
	var moved svcauth.Moved
	var replayed bool
	failed := sweepInSubtest(t, "replay", f, e.id.TenantID, func(int) error {
		var err error
		moved, replayed, err = svc.SubmitForReview(e.ctx, e.preparator, &write.Key{Value: "review", Fingerprint: "r"}, e.tender, e.deliverable, recordVersion)
		return err
	})
	assert.Contains(t, failed, "Reads.Deliverable")
	assert.True(t, replayed)
	assert.Equal(t, authoring.DeliverableInReview, moved.State)
}

func TestSubmitForReviewReplayAnswersTheArtifact(t *testing.T) {
	e := newApproveNodeEnv(t)
	_, err := admin(t).Exec(context.Background(), `UPDATE deliverable SET review_node_key = NULL WHERE id = $1`, e.deliverable)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE section SET tiers = '{1,3}' WHERE deliverable_id = $1 AND skeleton_entry_key = 'scope'`, e.deliverable)
	require.NoError(t, err)
	_, _, err = e.submitDraft(t, e.section(t, "scope"), "Scope, with liquidated damages.", "s1")
	require.NoError(t, err)
	_, _, err = e.submitDraft(t, e.section(t, "method"), "Method.", "s2")
	require.NoError(t, err)
	e.engine.afterComplete = []portlc.Step{e.step("Eng/Approve", e.approver.UserID)}
	d, err := e.reads.Deliverable(e.ctx, e.id, e.tender, e.deliverable)
	require.NoError(t, err)
	key := &write.Key{Value: "submit-artifact", Fingerprint: "r"}

	first, replayed, err := e.svc.SubmitForReview(e.ctx, e.preparator, key, e.tender, e.deliverable, d.RecordVersion)
	require.NoError(t, err)
	require.False(t, replayed)
	require.NotNil(t, first.ArtifactID, "a submission that reaches Awaiting approval renders an artifact (§5.2.3.1.7)")

	again, replayed, err := e.svc.SubmitForReview(e.ctx, e.preparator, key, e.tender, e.deliverable, d.RecordVersion)
	require.NoError(t, err)
	require.True(t, replayed)
	assert.Equal(t, first.ArtifactID, again.ArtifactID, "a replay answers as the first request did (§10.3 rule 4)")
}

func TestStepErrorsMapToTheirCodes(t *testing.T) {
	e := newReviewEnv(t)
	scope, version := e.prepared(t)
	e.engine.steps = append(e.engine.steps, e.step("Eng/Review", e.reviewer.UserID))
	for _, c := range []struct {
		name string
		err  error
		want string
	}{
		{"not the holder", &portlc.EngineError{Kind: portlc.EngineForbidden, Code: "NOT_ASSIGNEE"}, "NOT_STEP_HOLDER"},
		{"conflict", &portlc.EngineError{Kind: portlc.EngineInvalidState, Code: "RECORD_VERSION_CONFLICT"}, "WORKFLOW_STEP_CONFLICT"},
		{"missing task", &portlc.EngineError{Kind: portlc.EngineRefused, Code: "TASK_NOT_FOUND"}, "STEP_NOT_FOUND"},
		{"service rights", &portlc.EngineError{Kind: portlc.EngineForbidden, Code: "FORBIDDEN"}, "INTERNAL_ERROR"},
		{"unavailable", &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}, "WORKFLOW_ENGINE_UNAVAILABLE"},
		{"not an engine error", errors.New("connection reset"), "WORKFLOW_ENGINE_UNAVAILABLE"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e.engine.completeErr = c.err
			_, _, err := e.outcome(e.reviewer, "approve-"+c.name, scope, version, authoring.TierReview, true)
			assert.Equal(t, c.want, codeName(t, err))
			var failures int
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM terminal_failure WHERE tenant_id = $1`, e.id.TenantID).Scan(&failures))
			assert.Zero(t, failures, "a task the engine did not move is no unapplied step")
		})
	}
	e.engine.completeErr = nil
	e.engine.completeAs = new(uuid.New())
	_, _, err := e.outcome(e.reviewer, "approve-by-another", scope, version, authoring.TierReview, true)
	assert.Equal(t, "WORKFLOW_STEP_CONFLICT", codeName(t, err), "a task the engine shows completed by someone else is no completion of the caller's")
}
