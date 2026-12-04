//go:build integration

package postgres_test

import (
	"context"
	"slices"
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
