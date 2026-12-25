//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	authoringhttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/ratelimit"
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
	if by, ok := e.deferred[taskID]; ok {
		return portlc.Task{ID: taskID, Status: "DEFERRED", Assignments: []portlc.Assignment{{UserID: by, CompletedAt: new(time.Now())}}}, nil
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
	return e.complete(caller.UserID, task)
}

// CompleteTaskAs is the internal route: it records the person it is given and no assignee is checked.
func (e *fakeEngine) CompleteTaskAs(_ context.Context, completedBy identity.Identity, task portlc.Task, _ map[string]any, _ string) error {
	if err := e.complete(completedBy.UserID, task); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.systemCompleted = append(e.systemCompleted, task.ID)
	return nil
}

func (e *fakeEngine) complete(caller uuid.UUID, task portlc.Task) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.completeErr != nil {
		// The engine refuses a completion with INVALID_TASK_STATE when the task has ended, so the task reads as ended by
		// someone else unless the test says who completed it.
		var refusal *portlc.EngineError
		if errors.As(e.completeErr, &refusal) && refusal.Code == "INVALID_TASK_STATE" {
			if e.completed == nil {
				e.completed = map[uuid.UUID]uuid.UUID{}
			}
			if _, ended := e.completed[task.ID]; !ended {
				e.completed[task.ID] = uuid.New()
				e.steps = slices.DeleteFunc(e.steps, func(s portlc.Step) bool { return s.ID == task.ID })
			}
		}
		return e.completeErr
	}
	if e.completed == nil {
		e.completed = map[uuid.UUID]uuid.UUID{}
	}
	by := caller
	if e.completeAs != nil {
		by = *e.completeAs
	}
	e.completed[task.ID] = by
	e.steps = slices.DeleteFunc(e.steps, func(s portlc.Step) bool { return s.ID == task.ID })
	e.steps = append(e.steps, e.afterComplete...)
	return nil
}

func (e *fakeEngine) DeferTask(_ context.Context, caller identity.Identity, task portlc.Task, _, _ string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.deferred == nil {
		e.deferred = map[uuid.UUID]uuid.UUID{}
	}
	e.deferred[task.ID] = caller.UserID
	e.steps = e.afterDefer
	e.moves++
	return nil
}

func (e *fakeEngine) InstanceView(_ context.Context, _ identity.Identity, instanceID uuid.UUID) (portlc.InstanceView, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	v := portlc.InstanceView{ID: instanceID, Status: "RUNNING", RecordVersion: 1 + e.moves}
	for _, s := range e.steps {
		if s.InstanceID == instanceID {
			v.LiveNodes = append(v.LiveNodes, s.NodeKey)
		}
	}
	if e.arrives {
		e.steps, e.arrives = e.arriving, false
	}
	return v, nil
}

func (e *fakeEngine) ForceBack(context.Context, identity.Identity, portlc.InstanceView, string) error {
	e.mu.Lock()
	// The engine applies a force-back in steps: the first read after it shows no live node, the next the target.
	e.steps, e.arriving, e.arrives = nil, e.afterForce, true
	e.moves++
	hook := e.onForceBack
	e.mu.Unlock()
	if hook != nil {
		hook()
	}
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
			if c.approve {
				read := newArmedFaults(t)
				svcRead := e.failing(read)
				err := failNamedCall(t, read, "Objects.Get", func() error {
					_, _, err := svcRead.SubmitForReview(e.ctx, e.preparator, &write.Key{Value: uuid.NewString(), Fingerprint: "r"}, e.tender,
						e.deliverable, d.RecordVersion)
					return err
				})
				assert.Equal(t, "OBJECT_STORE_UNAVAILABLE", codeName(t, err))
			}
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

// authoringSteps wraps the engine's step actions with hooks around the task completion and a count of its calls.
type authoringSteps struct {
	portlc.StepActions
	mu             sync.Mutex
	completes      int
	beforeComplete func()
	afterComplete  func()
}

func (s *authoringSteps) CompleteTask(ctx context.Context, caller identity.Identity, task portlc.Task, result map[string]any, key string) error {
	s.mu.Lock()
	s.completes++
	s.mu.Unlock()
	if s.beforeComplete != nil {
		s.beforeComplete()
	}
	err := s.StepActions.CompleteTask(ctx, caller, task, result, key)
	if err == nil && s.afterComplete != nil {
		s.afterComplete()
	}
	return err
}

func (s *authoringSteps) completeCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.completes
}

// authoringDownEngine fails the step listing the way an unreachable Workflow Engine does.
type authoringDownEngine struct{ portlc.WorkflowEngine }

func (authoringDownEngine) OpenSteps(context.Context, identity.Identity, *uuid.UUID, *uuid.UUID) ([]portlc.Step, error) {
	return nil, errors.New("engine unreachable")
}

// authoringNoInstanceReads answers a Stage that has no workflow instance yet.
type authoringNoInstanceReads struct{ portauth.ReadStore }

func (authoringNoInstanceReads) StageInstance(context.Context, uuid.UUID, uuid.UUID) (*uuid.UUID, error) {
	return nil, nil
}

// authoringReviewAPI is the real router over the Authoring service rebuilt on the environment's dependencies, changed by mutate.
func authoringReviewAPI(t *testing.T, e *reviewEnv, mutate func(*svcauth.Deps)) *httpAPI {
	t.Helper()
	d := e.deps
	if mutate != nil {
		mutate(&d)
	}
	return newHTTPAPI(t, authoringhttp.Routes(authoringhttp.Services{Reads: e.reads, Authoring: svcauth.New(d)}))
}

func authoringSubmitPath(e *reviewEnv, deliverable uuid.UUID) string {
	return "/api/v1/tenders/" + e.tender.String() + "/deliverables/" + deliverable.String() + "/review-submission"
}

func authoringDeliverableRV(t *testing.T, e *reviewEnv) int64 {
	t.Helper()
	var rv int64
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT record_version FROM deliverable WHERE id = $1`, e.deliverable).Scan(&rv))
	return rv
}

func authoringDeliverableState(t *testing.T, e *reviewEnv) string {
	t.Helper()
	var s string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM deliverable WHERE id = $1`, e.deliverable).Scan(&s))
	return s
}

func authoringKeyCount(t *testing.T, e *reviewEnv) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM idempotency_key WHERE tenant_id = $1`, e.id.TenantID).Scan(&n))
	return n
}

func authoringExec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), sql, args...)
	require.NoError(t, err)
}

func authoringCount(list []string, want string) int {
	n := 0
	for _, s := range list {
		if s == want {
			n++
		}
	}
	return n
}

// authoringReady submits both Sections of the Deliverable and answers the version the submission has to carry.
func authoringReady(t *testing.T, e *reviewEnv) (scopeVersion uuid.UUID, recordVersion int64) {
	t.Helper()
	got, _, err := e.submitDraft(t, e.section(t, "scope"), "Scope, with liquidated damages.", "ready-scope")
	require.NoError(t, err)
	_, _, err = e.submitDraft(t, e.section(t, "method"), "Method.", "ready-method")
	require.NoError(t, err)
	return got.Version.ID, authoringDeliverableRV(t, e)
}

// authoringApproveEnv is a review environment whose Deliverable goes from preparation straight to approval.
func authoringApproveEnv(t *testing.T) *reviewEnv {
	t.Helper()
	e := newApproveNodeEnv(t)
	authoringExec(t, `UPDATE deliverable SET review_node_key = NULL WHERE id = $1`, e.deliverable)
	authoringExec(t, `UPDATE section SET tiers = '{1,3}' WHERE deliverable_id = $1 AND skeleton_entry_key = 'scope'`, e.deliverable)
	return e
}

// authoringGate is the Tender gate of the environment over a grant source of the test's own.
func authoringGate(t *testing.T, e *reviewEnv, grants *mocks.MockGrants) svclc.Gate {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	depts := mocks.NewMockSystemDepartments(gomock.NewController(t))
	depts.EXPECT().Resolve(gomock.Any(), e.id.TenantID).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
	store := pglc.NewStore(pool)
	tenders := svclc.NewTenders(svclc.NewAccess(depts, grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(), e.writes, openCrypto{})
	return svclc.NewGate(tenders)
}

func TestSubmitForReview_NoReviewOrApproveNode_ApprovesTheDeliverableWithoutAnArtifact(t *testing.T) {
	e := newReviewEnv(t)
	authoringExec(t, `UPDATE deliverable SET review_node_key = NULL WHERE id = $1`, e.deliverable)
	authoringExec(t, `UPDATE section SET tiers = '{1}' WHERE deliverable_id = $1`, e.deliverable)
	_, rv := authoringReady(t, e)
	prepare := e.engine.steps[0].ID

	got := authoringReviewAPI(t, e, nil).keyed(e.preparator, http.MethodPost, authoringSubmitPath(e, e.deliverable), map[string]any{"record_version": rv}).
		ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, "approved", got["state"], "no review and no approve node: Prepare completes straight to Approved (§7.3.8 step 4)")
	assert.Nil(t, got["artifact_id"])
	var artifacts int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM artifact WHERE deliverable_id = $1`, e.deliverable).Scan(&artifacts))
	assert.Zero(t, artifacts, "nothing is rendered")
	assert.Equal(t, e.preparator.UserID, e.engine.completed[prepare], "the Prepare step is still completed at the engine")
}

func TestSubmitForReview_Refused_AnswersTheProblemAndChangesNothing(t *testing.T) {
	type request struct {
		caller      identity.Identity
		deliverable uuid.UUID
	}
	cases := []struct {
		name    string
		status  int
		code    string
		arrange func(t *testing.T, e *reviewEnv, d *svcauth.Deps) request
	}{
		{"a closed Tender", http.StatusConflict, "TENDER_CLOSED", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
			authoringExec(t, `UPDATE tender SET state = 'withdrawn' WHERE id = $1`, e.tender)
			return request{e.preparator, e.deliverable}
		}},
		{"a Tender on hold", http.StatusConflict, "TENDER_ON_HOLD", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
			authoringExec(t, `UPDATE tender SET state = 'on_hold' WHERE id = $1`, e.tender)
			return request{e.preparator, e.deliverable}
		}},
		{"a restricted Tender with a grant below edit", http.StatusForbidden, "GRANT_LEVEL_INSUFFICIENT", func(t *testing.T, e *reviewEnv, d *svcauth.Deps) request {
			authoringExec(t, `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
			grants := mocks.NewMockGrants(gomock.NewController(t))
			grants.EXPECT().Check(gomock.Any(), e.id.TenantID, e.tender, e.preparator.UserID, true).Return(access.Grant{Level: access.LevelView}, nil)
			d.Tenders = authoringGate(t, e, grants)
			return request{e.preparator, e.deliverable}
		}},
		{"a restricted Tender with no grant", http.StatusNotFound, "TENDER_NOT_FOUND", func(t *testing.T, e *reviewEnv, d *svcauth.Deps) request {
			authoringExec(t, `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
			grants := mocks.NewMockGrants(gomock.NewController(t))
			grants.EXPECT().Check(gomock.Any(), e.id.TenantID, e.tender, e.preparator.UserID, true).Return(access.Grant{}, nil)
			d.Tenders = authoringGate(t, e, grants)
			return request{e.preparator, e.deliverable}
		}},
		{"a deliverable that does not exist", http.StatusNotFound, "DELIVERABLE_NOT_FOUND", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
			return request{e.preparator, uuid.New()}
		}},
		{"a deliverable of another tenant", http.StatusNotFound, "DELIVERABLE_NOT_FOUND", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
			return request{e.preparator, newReviewEnv(t).deliverable}
		}},
		{"a caller with no open Prepare step", http.StatusForbidden, "NOT_STEP_HOLDER", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
			e.engine.steps = nil
			return request{e.preparator, e.deliverable}
		}},
		{"a caller who is not the holder of the Prepare step", http.StatusForbidden, "NOT_STEP_HOLDER", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
			other := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: e.preparator.Departments}
			return request{other, e.deliverable}
		}},
		{"a Stage with no workflow instance", http.StatusForbidden, "NOT_STEP_HOLDER", func(t *testing.T, e *reviewEnv, d *svcauth.Deps) request {
			d.Reads = authoringNoInstanceReads{d.Reads}
			return request{e.preparator, e.deliverable}
		}},
		{"a Workflow Engine whose step listing fails", http.StatusServiceUnavailable, "WORKFLOW_ENGINE_UNAVAILABLE", func(t *testing.T, e *reviewEnv, d *svcauth.Deps) request {
			d.Engine = authoringDownEngine{d.Engine}
			return request{e.preparator, e.deliverable}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newReviewEnv(t)
			steps := &authoringSteps{StepActions: e.engine}
			d := e.deps
			d.Steps = steps
			req := tc.arrange(t, e, &d)
			rv := authoringDeliverableRV(t, e)
			engineBefore, keysBefore, stateBefore := e.engine.state(), authoringKeyCount(t, e), authoringDeliverableState(t, e)
			api := authoringReviewAPI(t, e, func(out *svcauth.Deps) { *out = d })

			api.keyed(req.caller, http.MethodPost, authoringSubmitPath(e, req.deliverable), map[string]any{"record_version": rv}).refused(t, tc.status, tc.code)

			assert.Zero(t, steps.completeCalls(), "no step is completed")
			assert.Equal(t, engineBefore, e.engine.state())
			assert.Equal(t, keysBefore, authoringKeyCount(t, e), "no key is claimed")
			assert.Equal(t, stateBefore, authoringDeliverableState(t, e))
		})
	}
}

func TestSubmitForReview_ReadFailsBeforeTheClaim_Answers500AndClaimsNothing(t *testing.T) {
	cases := []struct {
		name    string
		approve bool
		call    string
		nth     int
	}{
		{"the deliverable read", false, "Reads.Deliverable", 1},
		{"the stage instance read", false, "Reads.StageInstance", 1},
		{"the section list read", false, "Reads.Sections", 1},
		{"the section list read of the render", true, "Reads.Sections", 2},
		{"the content version read of the render", true, "Reads.ContentVersionsByID", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newReviewEnv(t)
			if tc.approve {
				e = authoringApproveEnv(t)
			}
			_, rv := authoringReady(t, e)
			f := newArmedFaults(t)
			steps := &authoringSteps{StepActions: e.engine}
			api := authoringReviewAPI(t, e, func(d *svcauth.Deps) {
				d.Steps = steps
				*d = faultyAuthoringDeps(f, *d)
			})
			engineBefore, keysBefore := e.engine.state(), authoringKeyCount(t, e)

			var got *apiResponse
			seen := 0
			for call := 1; got == nil; call++ {
				require.LessOrEqual(t, call, 60, "the request never made the call %s the %dth time", tc.call, tc.nth)
				f.arm(call)
				resp := api.keyed(e.preparator, http.MethodPost, authoringSubmitPath(e, e.deliverable), map[string]any{"record_version": rv})
				name, fired := f.result()
				require.True(t, fired, "the request completed before it reached %s", tc.call)
				if name == tc.call {
					seen++
					if seen == tc.nth {
						got = resp
					}
				}
			}
			f.arm(0)

			got.refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
			assert.Zero(t, steps.completeCalls(), "no step is completed")
			assert.Equal(t, engineBefore, e.engine.state())
			assert.Equal(t, keysBefore, authoringKeyCount(t, e), "no key is claimed")
			assert.Equal(t, "in_preparation", authoringDeliverableState(t, e))
		})
	}
}

func TestSubmitForReview_KeyInsideItsLease_Answers409WithoutASecondCompletion(t *testing.T) {
	e := newReviewEnv(t)
	_, rv := authoringReady(t, e)
	steps := &authoringSteps{StepActions: e.engine}
	e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}
	api := authoringReviewAPI(t, e, func(d *svcauth.Deps) {
		d.Steps = steps
		d.Lease = time.Hour
	})
	path, body := authoringSubmitPath(e, e.deliverable), map[string]any{"record_version": rv}

	api.do(e.preparator, http.MethodPost, path, body, "Idempotency-Key", "lease-key").refused(t, http.StatusServiceUnavailable, "WORKFLOW_ENGINE_UNAVAILABLE")
	api.do(e.preparator, http.MethodPost, path, body, "Idempotency-Key", "lease-key").refused(t, http.StatusConflict, "IDEMPOTENCY_KEY_IN_FLIGHT")

	assert.Equal(t, 1, steps.completeCalls(), "the second request stops at the claim and never reaches the engine")
}

func TestSubmitForReview_KeyWhoseLeaseExpired_TakesOverWithoutRepeatingTheCompletion(t *testing.T) {
	e := newReviewEnv(t)
	_, rv := authoringReady(t, e)
	prepare := e.engine.steps[0]
	steps := &authoringSteps{StepActions: e.engine}
	api := authoringReviewAPI(t, e, func(d *svcauth.Deps) { d.Steps = steps })
	path, body := authoringSubmitPath(e, e.deliverable), map[string]any{"record_version": rv}

	// The engine completes the task, then the read-back fails, so the request leaves its key claimed.
	e.engine.taskErr = errors.New("engine read-back failed")
	api.do(e.preparator, http.MethodPost, path, body, "Idempotency-Key", "takeover-key").refused(t, http.StatusServiceUnavailable, "WORKFLOW_ENGINE_UNAVAILABLE")
	require.Equal(t, 1, steps.completeCalls())
	require.Equal(t, e.preparator.UserID, e.engine.completed[prepare.ID])

	// The engine completed the task, so its listing holds no open task when the lease has passed; a repeated completion
	// would fail here.
	e.engine.taskErr = nil
	e.engine.steps = nil
	e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}
	authoringExec(t, `UPDATE idempotency_key SET lease_until = to_timestamp(0) WHERE tenant_id = $1 AND idempotency_key = 'takeover-key'`, e.id.TenantID)

	got := api.do(e.preparator, http.MethodPost, path, body, "Idempotency-Key", "takeover-key").ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, "in_review", got["state"], "the effect runs on the takeover")
	assert.Equal(t, 1, steps.completeCalls(), "the takeover reads the task back and does not complete it again (§7.3.1 rule 9)")
}

func TestSubmitForReview_TakeoverOfACompletionThatNeverReachedTheEngine_SendsItAgain(t *testing.T) {
	e := newReviewEnv(t)
	_, rv := authoringReady(t, e)
	steps := &authoringSteps{StepActions: e.engine}
	api := authoringReviewAPI(t, e, func(d *svcauth.Deps) { d.Steps = steps })
	path, body := authoringSubmitPath(e, e.deliverable), map[string]any{"record_version": rv}
	e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}
	api.do(e.preparator, http.MethodPost, path, body, "Idempotency-Key", "unsent-key").refused(t, http.StatusServiceUnavailable, "WORKFLOW_ENGINE_UNAVAILABLE")
	e.engine.completeErr = nil
	authoringExec(t, `UPDATE idempotency_key SET lease_until = to_timestamp(0) WHERE tenant_id = $1 AND idempotency_key = 'unsent-key'`, e.id.TenantID)

	got := api.do(e.preparator, http.MethodPost, path, body, "Idempotency-Key", "unsent-key").ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, "in_review", got["state"], "a task still open and held by the caller is completed again (§7.3.1 rule 9)")
	assert.Equal(t, 2, steps.completeCalls())
}

func TestSubmitForReview_KeyCompletedByAnotherRequestBetweenClaimAndEffect_AnswersTheReplay(t *testing.T) {
	e := newReviewEnv(t)
	_, rv := authoringReady(t, e)
	prepare := e.engine.steps[0]
	movedBefore := authoringCount(entryTypes(t, e.tender), authoring.EntryDeliverableMoved)
	steps := &authoringSteps{StepActions: e.engine}
	api := authoringReviewAPI(t, e, func(d *svcauth.Deps) { d.Steps = steps })
	path, body := authoringSubmitPath(e, e.deliverable), map[string]any{"record_version": rv}

	// Once the first request has claimed the key and completed the task, its lease passes and a second request with the
	// same key takes it over and finishes the move.
	var second *apiResponse
	hooks := 0
	steps.afterComplete = func() {
		hooks++
		authoringExec(t, `UPDATE idempotency_key SET lease_until = to_timestamp(0) WHERE tenant_id = $1 AND idempotency_key = 'meanwhile-key'`, e.id.TenantID)
		e.engine.steps = []portlc.Step{prepare}
		second = api.do(e.preparator, http.MethodPost, path, body, "Idempotency-Key", "meanwhile-key")
	}

	first := api.do(e.preparator, http.MethodPost, path, body, "Idempotency-Key", "meanwhile-key").ok(t, http.StatusOK).JSON(t)

	require.Equal(t, 1, hooks, "the second request ran between the claim and the effect of the first")
	second.ok(t, http.StatusOK)
	assert.Equal(t, "in_review", first["state"], "the first request answers the result the second stored")
	assert.Equal(t, 1, authoringCount(entryTypes(t, e.tender), authoring.EntryDeliverableMoved)-movedBefore, "the Deliverable moved once")
	assert.Equal(t, 1, steps.completeCalls())
}

func TestSubmitForReview_ReplayOfADeliverableThatIsGone_Answers404(t *testing.T) {
	e := newReviewEnv(t)
	_, rv := authoringReady(t, e)
	api := authoringReviewAPI(t, e, nil)
	path, body := authoringSubmitPath(e, e.deliverable), map[string]any{"record_version": rv}
	api.do(e.preparator, http.MethodPost, path, body, "Idempotency-Key", "gone-key").ok(t, http.StatusOK)

	authoringExec(t, `UPDATE idempotency_key SET result_id = $3 WHERE tenant_id = $1 AND idempotency_key = $2`, e.id.TenantID, "gone-key", uuid.New())

	api.do(e.preparator, http.MethodPost, path, body, "Idempotency-Key", "gone-key").refused(t, http.StatusNotFound, "DELIVERABLE_NOT_FOUND")
}

func TestSubmitForReview_CompletionNotMadeByTheCaller_Answers409AndMovesNothing(t *testing.T) {
	e := newReviewEnv(t)
	_, rv := authoringReady(t, e)
	e.engine.completeAs = new(uuid.New())

	authoringReviewAPI(t, e, nil).keyed(e.preparator, http.MethodPost, authoringSubmitPath(e, e.deliverable), map[string]any{"record_version": rv}).
		refused(t, http.StatusConflict, "WORKFLOW_STEP_CONFLICT")

	assert.Equal(t, "in_preparation", authoringDeliverableState(t, e), "a task the engine shows completed by someone else is no completion of the caller's (§7.3.1 rule 10)")
}

func TestSubmitForReview_Success_RecordsTheMoveAndOneDeliverableChangedEvent(t *testing.T) {
	e := newReviewEnv(t)
	_, rv := authoringReady(t, e)
	movedBefore := authoringCount(entryTypes(t, e.tender), authoring.EntryDeliverableMoved)
	eventsBefore := authoringCount(outboxTypes(t, e.tender.String()), authoring.EventDeliverableChanged)

	authoringReviewAPI(t, e, nil).keyed(e.preparator, http.MethodPost, authoringSubmitPath(e, e.deliverable), map[string]any{"record_version": rv}).
		ok(t, http.StatusOK)

	assert.Equal(t, 1, authoringCount(entryTypes(t, e.tender), authoring.EntryDeliverableMoved)-movedBefore, "one deliverable-moved entry on the Tender's chain")
	assert.Equal(t, 1, authoringCount(outboxTypes(t, e.tender.String()), authoring.EventDeliverableChanged)-eventsBefore, "one event keyed by the Tender")
	var deliverable, state string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload::jsonb -> 'data' ->> 'deliverable_id', payload::jsonb -> 'data' ->> 'state' FROM outbox_events
		WHERE ordering_key = $1 AND event_type = $2 ORDER BY ordering_seq DESC LIMIT 1`, e.tender.String(), authoring.EventDeliverableChanged).Scan(&deliverable, &state))
	assert.Equal(t, e.deliverable.String(), deliverable)
	assert.Equal(t, "in_review", state)
}

func TestSubmitForReview_StaleRecordVersion_AnswersConflictBeforeTheEngineCompletesTheStep(t *testing.T) {
	e := newReviewEnv(t)
	_, rv := authoringReady(t, e)
	steps := &authoringSteps{StepActions: e.engine}
	api := authoringReviewAPI(t, e, func(d *svcauth.Deps) { d.Steps = steps })

	resp := api.keyed(e.preparator, http.MethodPost, authoringSubmitPath(e, e.deliverable), map[string]any{"record_version": rv + 1})

	resp.refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")
	assert.Contains(t, string(resp.Body), `"current_record_version":`+fmt.Sprint(rv), "the problem names the current version")
	assert.Zero(t, steps.completeCalls(), "a refused request never completes the step")
	assert.Equal(t, "in_preparation", authoringDeliverableState(t, e))
	assert.Zero(t, authoringForceCount(t, `SELECT count(*) FROM terminal_failure WHERE tenant_id = $1`, e.id.TenantID), "no unapplied step is recorded")
}

func TestSubmitForReview_TwoSubmissionsWithDifferentKeys_OneMovesAndTheLoserRecordsAnUnappliedCompletion(t *testing.T) {
	e := newReviewEnv(t)
	_, rv := authoringReady(t, e)
	movedBefore := authoringCount(entryTypes(t, e.tender), authoring.EntryDeliverableMoved)
	steps := &authoringSteps{StepActions: e.engine}
	// Each request waits at its task completion until both have passed their checks, so both go on to the lock.
	arrived := make(chan struct{}, 2)
	release := make(chan struct{})
	steps.beforeComplete = func() {
		arrived <- struct{}{}
		select {
		case <-release:
		case <-time.After(30 * time.Second):
		}
	}
	api := authoringReviewAPI(t, e, func(d *svcauth.Deps) { d.Steps = steps })
	path, body := authoringSubmitPath(e, e.deliverable), map[string]any{"record_version": rv}

	var wg sync.WaitGroup
	results := make([]*apiResponse, 2)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = api.do(e.preparator, http.MethodPost, path, body, "Idempotency-Key", fmt.Sprintf("race-%d", i))
		}()
	}
	for range 2 {
		select {
		case <-arrived:
		case <-time.After(30 * time.Second):
			require.FailNow(t, "a request never reached the task completion")
		}
	}
	close(release)
	wg.Wait()

	statuses := []int{results[0].Status, results[1].Status}
	slices.Sort(statuses)
	require.Equal(t, []int{http.StatusOK, http.StatusInternalServerError}, statuses, "%s / %s", results[0].Body, results[1].Body)
	for _, r := range results {
		if r.Status == http.StatusInternalServerError {
			assert.Equal(t, "INTERNAL_ERROR", r.Code(), "the engine accepted the loser's completion and its transaction then refused (§7.3.1 rule 11)")
		}
	}
	assert.Equal(t, 1, authoringForceCount(t, `SELECT count(*) FROM terminal_failure WHERE tenant_id = $1 AND operation = 'step_completion_unapplied'
		AND subject_id = $2`, e.id.TenantID, e.deliverable), "the loser's unapplied completion is recorded")
	assert.Equal(t, 2, steps.completeCalls(), "both requests were past their checks before either took the lock")
	assert.Equal(t, 1, authoringCount(entryTypes(t, e.tender), authoring.EntryDeliverableMoved)-movedBefore, "the Deliverable moved once")
	assert.Equal(t, "in_review", authoringDeliverableState(t, e))
}

func TestSubmitForReview_ToApproval_RendersTheArtifactFromTheFileVersionAlone(t *testing.T) {
	e := authoringApproveEnv(t)
	authoringExec(t, `UPDATE deliverable SET native_file = true, skeleton_key = NULL, eligibility = 'not_generatable' WHERE id = $1`, e.deliverable)
	scope, method := e.section(t, "scope"), e.section(t, "method")
	// The text version after the file is never read: its object cannot be decrypted.
	file := e.version(t, scope, new("bond.pdf"))
	e.cleanFile(t, file)
	e.version(t, method, nil)
	authoringExec(t, `UPDATE section SET state = 'in_review' WHERE id = $1`, scope)
	authoringExec(t, `UPDATE deliverable SET state = 'in_preparation' WHERE id = $1`, e.deliverable)
	e.engine.afterComplete = []portlc.Step{e.step("Eng/Approve", e.approver.UserID)}

	got := authoringReviewAPI(t, e, nil).keyed(e.preparator, http.MethodPost, authoringSubmitPath(e, e.deliverable), map[string]any{"record_version": authoringDeliverableRV(t, e)}).
		ok(t, http.StatusOK).JSON(t)

	require.Equal(t, "awaiting_approval", got["state"])
	var template string
	var versions []string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT rendering_template, source_versions FROM artifact WHERE id = $1`, got["artifact_id"]).Scan(&template, &versions))
	assert.Equal(t, "native_file", template, "the file version is the artifact (§2.9.1)")
	assert.Equal(t, []string{file.String()}, versions)
}

func TestSubmitForReview_ToApproval_SkipsSectionsWithoutACurrentVersionAndAbandonedOnes(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, e *reviewEnv)
	}{
		{"a Section with no current version", func(t *testing.T, e *reviewEnv) {
			_, _, err := e.submitDraft(t, e.section(t, "scope"), "Scope, with liquidated damages.", "skip-scope")
			require.NoError(t, err)
		}},
		{"an abandoned Section", func(t *testing.T, e *reviewEnv) {
			_, _, err := e.submitDraft(t, e.section(t, "scope"), "Scope, with liquidated damages.", "skip-scope")
			require.NoError(t, err)
			_, _, err = e.submitDraft(t, e.section(t, "method"), "Method.", "skip-method")
			require.NoError(t, err)
			authoringExec(t, `UPDATE section SET state = 'abandoned' WHERE id = $1`, e.section(t, "method"))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := authoringApproveEnv(t)
			tc.setup(t, e)
			var scopeVersion uuid.UUID
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT current_content_version_id FROM section WHERE id = $1`, e.section(t, "scope")).Scan(&scopeVersion))
			e.engine.afterComplete = []portlc.Step{e.step("Eng/Approve", e.approver.UserID)}

			got := authoringReviewAPI(t, e, nil).keyed(e.preparator, http.MethodPost, authoringSubmitPath(e, e.deliverable), map[string]any{"record_version": authoringDeliverableRV(t, e)}).
				ok(t, http.StatusOK).JSON(t)

			require.Equal(t, "awaiting_approval", got["state"])
			var versions []string
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT source_versions FROM artifact WHERE id = $1`, got["artifact_id"]).Scan(&versions))
			assert.Equal(t, []string{scopeVersion.String()}, versions, "only the Section with a current version that is not abandoned feeds the artifact")
		})
	}
}

// authoringRenderCounter answers every count with n and keeps the keys it counted, to tell which limiter was asked.
type authoringRenderCounter struct {
	mu   sync.Mutex
	n    int64
	keys []string
}

func (c *authoringRenderCounter) Incr(_ context.Context, key string, _ time.Duration) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.keys = append(c.keys, key)
	return c.n, nil
}

// counted is how many counts the named limiter has made.
func (c *authoringRenderCounter) counted(limiter string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, k := range c.keys {
		if strings.Contains(k, ":"+limiter+":") {
			n++
		}
	}
	return n
}

// authoringRenderDeps are the env's dependencies with a render limiter of one call per user and tenant that counts n.
func authoringRenderDeps(e *reviewEnv, counter *authoringRenderCounter) svcauth.Deps {
	d := e.deps
	d.Limiter = ratelimit.New(counter)
	d.RenderLimit = ratelimit.Limit{PerUser: 1, PerTenant: 1}
	return d
}

func TestSubmitForReview_ToApproval_RenderCountsAgainstTheRenderLimiter(t *testing.T) {
	cases := []struct {
		name    string
		count   int64
		refused bool
	}{
		{"a render within the limit", 1, false},
		{"a render over the limit", 2, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := authoringApproveEnv(t)
			_, _, err := e.submitDraft(t, e.section(t, "scope"), "Scope.", "lim-scope")
			require.NoError(t, err)
			_, _, err = e.submitDraft(t, e.section(t, "method"), "Method.", "lim-method")
			require.NoError(t, err)
			e.engine.afterComplete = []portlc.Step{e.step("Eng/Approve", e.approver.UserID)}
			counter := &authoringRenderCounter{n: tc.count}
			engineBefore := e.engine.state()
			api := authoringReviewAPI(t, e, func(d *svcauth.Deps) { *d = authoringRenderDeps(e, counter) })

			resp := api.keyed(e.preparator, http.MethodPost, authoringSubmitPath(e, e.deliverable), map[string]any{"record_version": authoringDeliverableRV(t, e)})

			wantCounts := 2
			if tc.refused {
				wantCounts = 1
			}
			assert.Equal(t, wantCounts, counter.counted("render"), "a render within the limit counts the user and the tenant; one over it stops at the user")
			if !tc.refused {
				resp.ok(t, http.StatusOK)
				return
			}
			resp.refused(t, http.StatusTooManyRequests, "RATE_LIMITED")
			assert.Equal(t, engineBefore, e.engine.state(), "the step is not completed")
			assert.Equal(t, "in_preparation", authoringDeliverableState(t, e))
		})
	}
}

func TestSubmitForReview_ToReview_NoRenderIsCounted(t *testing.T) {
	e := newReviewEnv(t)
	_, _, err := e.submitDraft(t, e.section(t, "scope"), "Scope.", "lim-scope")
	require.NoError(t, err)
	_, _, err = e.submitDraft(t, e.section(t, "method"), "Method.", "lim-method")
	require.NoError(t, err)
	e.engine.afterComplete = []portlc.Step{e.step("Eng/Review", e.reviewer.UserID)}
	counter := &authoringRenderCounter{n: 99}
	api := authoringReviewAPI(t, e, func(d *svcauth.Deps) { *d = authoringRenderDeps(e, counter) })

	api.keyed(e.preparator, http.MethodPost, authoringSubmitPath(e, e.deliverable), map[string]any{"record_version": authoringDeliverableRV(t, e)}).ok(t, http.StatusOK)

	assert.Zero(t, counter.counted("render"), "a submission to review renders nothing")
}

func TestSubmitForReview_StepHolderBelowPreparatorInTheOwningDepartment_Returns403(t *testing.T) {
	e := newReviewEnv(t)
	_, _, err := e.submitDraft(t, e.section(t, "scope"), "Scope.", "lvl-scope")
	require.NoError(t, err)
	_, _, err = e.submitDraft(t, e.section(t, "method"), "Method.", "lvl-method")
	require.NoError(t, err)
	holder := identity.Identity{TenantID: e.id.TenantID, UserID: e.preparator.UserID, Roles: []string{identity.RoleTenderAdmin}}
	steps := &authoringSteps{StepActions: e.engine}
	engineBefore, keysBefore := e.engine.state(), authoringKeyCount(t, e)
	api := authoringReviewAPI(t, e, func(d *svcauth.Deps) { d.Steps = steps })

	api.keyed(holder, http.MethodPost, authoringSubmitPath(e, e.deliverable), map[string]any{"record_version": authoringDeliverableRV(t, e)}).
		refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")

	assert.Zero(t, steps.completeCalls(), "no step is completed")
	assert.Equal(t, engineBefore, e.engine.state())
	assert.Equal(t, keysBefore, authoringKeyCount(t, e), "no key is claimed")
}
