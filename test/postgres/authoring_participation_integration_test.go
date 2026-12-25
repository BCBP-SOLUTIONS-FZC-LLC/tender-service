//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	authoringhttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// participationEnv holds the "hse" question the Stage start asked of the finance department, with its open task.
type participationEnv struct {
	*reviewEnv
	question authoring.Question
	holder   identity.Identity
	task     uuid.UUID
}

func newParticipationEnv(t *testing.T) *participationEnv {
	t.Helper()
	e := newReviewEnv(t)
	qs, _, err := e.svc.Questions(e.ctx, e.id, e.tender, portauth.QuestionFilter{Limit: 10})
	require.NoError(t, err)
	require.Len(t, qs, 1)
	holder := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{finDept: identity.LevelPreparator}}
	task := uuid.New()
	past := time.Now().Add(-time.Hour)
	e.engine.steps = append(e.engine.steps, portlc.Step{ID: task, InstanceID: e.instance, NodeKey: "Fin/Ask", Status: "READY",
		RecordVersion: 1, DueAt: &past, Holders: []uuid.UUID{holder.UserID}})
	return &participationEnv{reviewEnv: e, question: qs[0].Question, holder: holder, task: task}
}

func (e *participationEnv) answer(id identity.Identity, key string, yes bool, rv int64) (svcauth.QuestionView, string, error) {
	return e.svc.AnswerQuestion(e.ctx, id, &write.Key{Value: key, Fingerprint: key}, e.tender, e.question.ID, yes, rv)
}

func TestParticipationYesCreatesTheDeliverable(t *testing.T) {
	e := newParticipationEnv(t)
	listed, _, err := e.svc.Questions(e.ctx, e.id, e.tender, portauth.QuestionFilter{Limit: 10})
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, e.task, *listed[0].TaskID, "the open participation task is joined from the engine (§7.3.29 step 2)")
	require.NotNil(t, listed[0].Overdue)
	assert.True(t, *listed[0].Overdue, "an open question past its task's due time is overdue")
	assert.Equal(t, "HSE plan", listed[0].Plan.Title)

	_, _, err = e.answer(e.preparator, "a0", true, e.question.RecordVersion)
	assert.Equal(t, "NOT_STEP_HOLDER", codeName(t, err), "an assignee of the task or a Tender Admin answers (§7.3.29 step 5)")
	_, _, err = e.answer(e.holder, "a1", true, e.question.RecordVersion+1)
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err))

	got, completion, err := e.answer(e.holder, "a2", true, e.question.RecordVersion)
	require.NoError(t, err)
	assert.Equal(t, authoring.QuestionYes, got.State)
	require.NotNil(t, got.DeliverableID, "a yes creates the Deliverable from the question's plan (§7.3.29 step 8)")
	assert.Equal(t, svcauth.StepCompleted, completion, "the task completion is read back (§7.3.29 step 12)")
	assert.Equal(t, e.holder.UserID, e.engine.completed[e.task])
	assert.Empty(t, e.engine.systemCompleted, "an assignee completes the task on the person's route")
	d, err := e.reads.Deliverable(e.ctx, e.id, e.tender, *got.DeliverableID)
	require.NoError(t, err)
	assert.Equal(t, "hse", d.Key)
	assert.Equal(t, finDept, d.OwningDepartmentID)
	assert.Equal(t, 2, count(outboxTypes(t, e.tender.String()), "TenderDepartmentsChanged"), "the Stage start's and the yes")

	again, completion, err := e.answer(e.holder, "a2", true, e.question.RecordVersion)
	require.NoError(t, err, "the same key replays the answer")
	assert.Equal(t, got.ID, again.ID)
	assert.Equal(t, svcauth.StepCompleted, completion)
	_, _, err = e.answer(e.holder, "a3", false, got.RecordVersion)
	assert.Equal(t, "PARTICIPATION_ALREADY_ANSWERED", codeName(t, err))
}

// authoringParticipationEngine runs afterOpen once, after the first read of an instance's open steps and before the
// caller sees the answer.
type authoringParticipationEngine struct {
	portlc.WorkflowEngine
	mu        sync.Mutex
	afterOpen func()
}

func (g *authoringParticipationEngine) OpenSteps(ctx context.Context, id identity.Identity, instance *uuid.UUID, node *uuid.UUID) ([]portlc.Step, error) {
	steps, err := g.WorkflowEngine.OpenSteps(ctx, id, instance, node)
	g.mu.Lock()
	hook := g.afterOpen
	g.afterOpen = nil
	g.mu.Unlock()
	if hook != nil {
		hook()
	}
	return steps, err
}

func TestAnswerQuestion_SameKeyCompletedBetweenTheChecksAndTheClaim_AnswersTheStoredQuestion(t *testing.T) {
	e := newParticipationEnv(t)
	key := "twice"
	var first svcauth.QuestionView
	var firstErr error
	ran := 0
	d := e.deps
	d.Engine = &authoringParticipationEngine{WorkflowEngine: e.deps.Engine, afterOpen: func() {
		ran++
		first, _, firstErr = e.answer(e.holder, key, true, e.question.RecordVersion)
	}}

	got, completion, err := e.holderAnswerWith(svcauth.New(d), key, true)

	require.Equal(t, 1, ran, "the first request completed after the second read the open steps and before its claim")
	require.NoError(t, firstErr)
	require.NoError(t, err)
	assert.Equal(t, first.ID, got.ID, "the duplicate answers the question the first request stored")
	assert.Equal(t, authoring.QuestionYes, got.State)
	require.NotNil(t, got.DeliverableID)
	assert.Equal(t, svcauth.StepCompleted, completion)
	assert.Equal(t, 1, authoringForceCount(t, `SELECT count(*) FROM deliverable WHERE tender_id = $1 AND deliverable_key = 'hse'`, e.tender), "the yes created one Deliverable")
}

func (e *participationEnv) holderAnswerWith(svc *svcauth.Authoring, key string, yes bool) (svcauth.QuestionView, string, error) {
	return svc.AnswerQuestion(e.ctx, e.holder, &write.Key{Value: key, Fingerprint: key}, e.tender, e.question.ID, yes, e.question.RecordVersion)
}

func TestParticipationNoOnBehalfAndTheStepJob(t *testing.T) {
	e := newParticipationEnv(t)
	got, _, err := e.answer(e.id, "n1", false, e.question.RecordVersion)
	require.NoError(t, err, "a Tender Admin answers in the department's place (§7.3.29 step 10)")
	assert.Equal(t, authoring.QuestionDeclined, got.State)
	assert.Nil(t, got.DeliverableID)
	declined := authoringIssueJSONRows(t, `SELECT payload::text FROM evidence_log WHERE chain_key = $1 AND entry_type = 'DepartmentDeclined'`, e.tender)
	require.Len(t, declined, 1)
	assert.Subset(t, declined[0], map[string]any{"question_id": e.question.ID.String(), "stage_id": e.question.StageID.String(), "package_id": nil,
		"deliverable_key": e.question.DeliverableKey, "department_id": e.question.DepartmentID.String(), "answered_by": e.id.UserID.String(),
		"on_behalf": true})
	assert.Equal(t, []uuid.UUID{e.task}, e.engine.systemCompleted, "a Tender Admin who holds no assignment completes through the internal route (§7.3.29 step 12)")
	assert.Equal(t, e.id.UserID, e.engine.completed[e.task], "recorded as the person who answered")

	_, err = admin(t).Exec(context.Background(), `UPDATE participation_question SET step_completed_at = NULL,
		answered_at = now() - interval '1 minute' WHERE id = $1`, e.question.ID)
	require.NoError(t, err)
	task := uuid.New()
	e.engine.steps = append(e.engine.steps, portlc.Step{ID: task, InstanceID: e.instance, NodeKey: "Fin/Ask", Status: "READY",
		RecordVersion: 1, Holders: []uuid.UUID{e.holder.UserID}})
	loop := tenantPool(t, postgres.RoleLoop)
	store := pgauth.NewStore(loop)
	job := svcauth.New(svcauth.Deps{
		Tx: postgres.NewTransactor(loop), Store: store, Reads: store, Tenders: svclc.NewLockGate(pglc.NewStore(loop)), Engine: e.engine,
		Steps: e.engine, Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(),
	})
	n, err := job.ParticipationStepsPass(context.Background(), 10, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "the job repeats an unconfirmed completion with the answerer's identity (§7.3.29 step 13)")
	assert.Equal(t, e.id.UserID, e.engine.completed[task])
	assert.Equal(t, []uuid.UUID{e.task, task}, e.engine.systemCompleted, "the job completes a step the answerer does not hold through the internal route too")
	q, err := e.store.Question(e.ctx, e.id.TenantID, e.question.ID)
	require.NoError(t, err)
	assert.NotNil(t, q.StepCompletedAt)
}

func TestDraftingPreferencesAreTheCallersOwn(t *testing.T) {
	e := newReviewEnv(t)
	p, err := e.svc.SetPreference(e.ctx, e.preparator, "offer_db", true)
	require.NoError(t, err)
	assert.True(t, p.Automation)
	p, err = e.svc.SetPreference(e.ctx, e.preparator, "offer_db", false)
	require.NoError(t, err, "an upsert on tenant, user and capability (§7.3.23 step 1)")
	assert.False(t, p.Automation)
	_, err = e.svc.SetPreference(e.ctx, e.reviewer, "offer_db", true)
	require.NoError(t, err)
	mine, _, err := e.svc.Preferences(e.ctx, e.preparator, nil, uuid.Nil, 10)
	require.NoError(t, err)
	require.Len(t, mine, 1, "the list returns the caller's rows only (§7.3.23 step 5)")
	assert.Equal(t, e.preparator.UserID, mine[0].UserID)

	require.NoError(t, e.svc.RemovePreference(e.ctx, e.preparator, "offer_db"))
	assert.Equal(t, "PREFERENCE_NOT_FOUND", codeName(t, e.svc.RemovePreference(e.ctx, e.preparator, "offer_db")))
	require.NoError(t, postgres.NewTransactor(tenantPool(t, postgres.RoleApp)).RunInTx(e.ctx, func(ctx context.Context) error {
		return e.svc.MembershipRevoked(ctx, e.id.TenantID, e.reviewer.UserID)
	}))
	left, _, err := e.svc.Preferences(e.ctx, e.reviewer, nil, uuid.Nil, 10)
	require.NoError(t, err)
	assert.Empty(t, left, "MembershipRevoked deletes the user's preferences (§6.2.3.13)")
}

func TestDraftingPreferences_SameUserAndCapabilityInTwoTenants_KeepSeparateRows(t *testing.T) {
	a := newReviewEnv(t)
	b := newReviewEnv(t)
	user := uuid.New()
	inA := identity.Identity{TenantID: a.id.TenantID, UserID: user}
	inB := identity.Identity{TenantID: b.id.TenantID, UserID: user}

	pa, err := a.svc.SetPreference(a.ctx, inA, "offer_db", true)
	require.NoError(t, err)
	pb, err := b.svc.SetPreference(b.ctx, inB, "offer_db", false)
	require.NoError(t, err)

	assert.NotEqual(t, pa.ID, pb.ID)
	assert.Equal(t, int64(1), pb.RecordVersion, "the second tenant's upsert inserted a row of its own")
	rows, err := admin(t).Query(context.Background(), `SELECT tenant_id, automation FROM drafting_preference
		WHERE user_id = $1 AND capability = 'offer_db'`, user)
	require.NoError(t, err)
	got := map[uuid.UUID]bool{}
	for rows.Next() {
		var tenant uuid.UUID
		var automation bool
		require.NoError(t, rows.Scan(&tenant, &automation))
		got[tenant] = automation
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, map[uuid.UUID]bool{a.id.TenantID: true, b.id.TenantID: false}, got)
	mineA, _, err := a.svc.Preferences(a.ctx, inA, nil, uuid.Nil, 10)
	require.NoError(t, err)
	require.Len(t, mineA, 1)
	assert.True(t, mineA[0].Automation, "each tenant reads only its own row")
}

func TestDraftingPreferences_TwoConcurrentOppositeUpserts_BothSucceedAndOneRowRemains(t *testing.T) {
	e := newReviewEnv(t)
	start := make(chan struct{})
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i, automation := range []bool{true, false} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, errs[i] = e.svc.SetPreference(e.ctx, e.preparator, "offer_db", automation)
		}()
	}
	close(start)
	wg.Wait()

	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	var n int
	var stored bool
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*), bool_and(automation) FROM drafting_preference
		WHERE tenant_id = $1 AND user_id = $2 AND capability = 'offer_db'`, e.id.TenantID, e.preparator.UserID).Scan(&n, &stored))
	assert.Equal(t, 1, n, "the unique key on tenant, user and capability leaves one row")
	mine, _, err := e.svc.Preferences(e.ctx, e.preparator, nil, uuid.Nil, 10)
	require.NoError(t, err)
	require.Len(t, mine, 1)
	assert.Equal(t, stored, mine[0].Automation, "the surviving row holds the value one of the two writers sent")
}

func TestAddendumQueueIsForTenderAdmins(t *testing.T) {
	e := newVersionsEnv(t)
	tid := e.tender(t)
	v := e.record(t, tid, "addendum.pdf", []byte("%PDF-1.7 addendum"))
	_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET addendum_reasons = ARRAY['deadline_moved'] WHERE id = $1`, v.ID)
	require.NoError(t, err)
	svc := svcauth.New(svcauth.Deps{Store: pgauth.NewStore(tenantPool(t, postgres.RoleApp))})
	member := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New()}
	_, _, err = svc.AddendumQueue(e.ctx, member, nil, svcauth.AddendumCursor{}, 10)
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err), "the queue is the Tender Admin's (§5.2.3.7.1)")
	adminID := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	items, next, err := svc.AddendumQueue(e.ctx, adminID, &tid, svcauth.AddendumCursor{}, 10)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Nil(t, next)
	assert.Equal(t, v.ID, items[0].VersionID)
	assert.Equal(t, []string{"deadline_moved"}, items[0].Reasons)
	assert.NotEmpty(t, items[0].TenderTitle)
}

// clone makes another open question of the Stage with an open task of its own for the holder, so that a test can answer
// several questions.
func (e *participationEnv) clone(t *testing.T, key string) authoring.Question {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO participation_question (id, tenant_id, tender_id, stage_id, package_id,
		deliverable_key, department_id, node_key, profile_version, plan)
		SELECT $2, tenant_id, tender_id, stage_id, package_id, $3, department_id, node_key, profile_version, plan
		FROM participation_question WHERE id = $1`, e.question.ID, id, key)
	require.NoError(t, err)
	e.engine.mu.Lock()
	e.engine.steps = append(e.engine.steps, portlc.Step{ID: uuid.New(), InstanceID: e.instance, NodeKey: "Fin/Ask", Status: "READY",
		RecordVersion: 1, Holders: []uuid.UUID{e.holder.UserID}})
	e.engine.mu.Unlock()
	q, err := e.store.Question(e.ctx, e.id.TenantID, id)
	require.NoError(t, err)
	return q
}

// confirmSteps marks every answered question of the tenant as having its task confirmed, so that the step job of a
// later test finds none of this test's questions.
func (e *participationEnv) confirmSteps(t *testing.T) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `UPDATE participation_question SET step_completed_at = now()
		WHERE tenant_id = $1 AND state <> 'open' AND step_completed_at IS NULL`, e.id.TenantID)
	require.NoError(t, err)
}

// failNamedCall fails the first call named target that op makes, once every earlier call has succeeded, and returns
// op's result. A run that fails an earlier call first ends in the injected error.
func failNamedCall(t *testing.T, f *armedFaults, target string, op func() error) error {
	t.Helper()
	return failNamedCallAs(t, f, target, true, op)
}

// failNamedCallAs is failNamedCall for a failure that the earlier calls turn into other errors, when earlier is false.
func failNamedCallAs(t *testing.T, f *armedFaults, target string, earlier bool, op func() error) error {
	t.Helper()
	for call := 1; call <= 200; call++ {
		f.arm(call)
		err := op()
		name, fired := f.result()
		f.arm(0)
		require.True(t, fired, "%s is called", target)
		if name == target {
			return err
		}
		if earlier {
			assert.ErrorIs(t, err, f.err, "a failed %s ends the operation", name)
		}
	}
	require.Fail(t, "the operation made more than 200 dependency calls")
	return nil
}

func TestParticipationAnswersFailWholeOnAnyDependencyFailure(t *testing.T) {
	e := newParticipationEnv(t)
	tenant := e.id.TenantID
	// The task completion after the commit is swallowed into a pending completion, so it is spared in the sweeps and
	// failed on its own below.
	f, fr := newArmedFaults(t), newArmedFaults(t)
	f.spare("Steps.CompleteTask", "Engine.SystemTask", "Tx.RunInTenantTx", "Store.SetQuestionStepCompleted")
	svc, svcR := e.failing(f), e.failing(fr)
	declined := e.clone(t, "second")

	fr.spare("Engine.OpenSteps")
	var page []svcauth.QuestionView
	var next *uuid.UUID
	failed := sweepInSubtest(t, "list", fr, tenant, func(int) error {
		var err error
		page, next, err = svcR.Questions(e.ctx, e.id, e.tender, portauth.QuestionFilter{Limit: 1})
		return err
	})
	assert.Contains(t, failed, "Store.Questions")
	require.Len(t, page, 1)
	require.NotNil(t, next, "a second question follows the first")
	fe := newArmedFaults(t)
	var views []svcauth.QuestionView
	err := failNamedCall(t, fe, "Engine.OpenSteps", func() error {
		var err error
		views, _, err = e.failing(fe).Questions(e.ctx, e.id, e.tender, portauth.QuestionFilter{Limit: 10})
		return err
	})
	require.NoError(t, err, "a failed engine read leaves the task fields empty and the list intact")
	require.Len(t, views, 2)
	for _, v := range views {
		assert.Nil(t, v.TaskID)
	}

	var got svcauth.QuestionView
	var completion string
	failed = sweepInSubtest(t, "decline", f, tenant, func(attempt int) error {
		var err error
		got, completion, err = svc.AnswerQuestion(e.ctx, e.holder, &write.Key{Value: fmt.Sprintf("no-%d", attempt), Fingerprint: "no"}, e.tender,
			declined.ID, false, declined.RecordVersion)
		return err
	})
	assert.Contains(t, failed, "Engine.OpenSteps")
	assert.Contains(t, failed, "Tenders.Lock")
	assert.Contains(t, failed, "Store.LockQuestion")
	assert.Contains(t, failed, "Store.AnswerQuestion")
	assert.Contains(t, failed, "Evidence.Append")
	assert.Equal(t, authoring.QuestionDeclined, got.State)
	assert.Equal(t, svcauth.StepCompleted, completion)

	failed = sweepInSubtest(t, "accept", f, tenant, func(attempt int) error {
		var err error
		got, completion, err = svc.AnswerQuestion(e.ctx, e.holder, &write.Key{Value: fmt.Sprintf("yes-%d", attempt), Fingerprint: "yes"}, e.tender,
			e.question.ID, true, e.question.RecordVersion)
		return err
	})
	assert.Contains(t, failed, "Store.AnswerQuestion")
	assert.Contains(t, failed, "Store.InsertDeliverable", "a yes creates the Deliverable in the same transaction")
	assert.Contains(t, failed, "Outbox.Enqueue")
	require.NotNil(t, got.DeliverableID)
	yesKey := fmt.Sprintf("yes-%d", len(failed)+1)
	var again svcauth.QuestionView
	fr.spare()
	failed = sweepInSubtest(t, "replay", fr, tenant, func(int) error {
		var err error
		again, completion, err = svcR.AnswerQuestion(e.ctx, e.holder, &write.Key{Value: yesKey, Fingerprint: "yes"}, e.tender,
			e.question.ID, true, e.question.RecordVersion)
		return err
	})
	assert.Contains(t, failed, "Store.Question")
	assert.Equal(t, got.ID, again.ID)
	assert.Equal(t, svcauth.StepCompleted, completion, "the replay reads the confirmed completion")
	e.confirmSteps(t)
}

// unconfirmedTask reads every task back as still open.
type unconfirmedTask struct{ portlc.WorkflowEngine }

func (unconfirmedTask) SystemTask(_ context.Context, _ uuid.UUID, taskID uuid.UUID) (portlc.Task, error) {
	return portlc.Task{ID: taskID, Status: "READY"}, nil
}

func TestParticipationTaskCompletionAfterTheCommit(t *testing.T) {
	e := newParticipationEnv(t)
	tenant := e.id.TenantID
	// The answer is committed before the task is completed; a completion that fails or is not read back leaves the
	// answer in place and reports the completion as pending for the step job (§7.3.29 steps 12 and 13).
	after := []string{"Steps.CompleteTask", "Engine.SystemTask", "Tx.RunInTenantTx", "Store.SetQuestionStepCompleted"}
	for i, target := range after {
		t.Run(target, func(t *testing.T) {
			ft := newArmedFaults(t)
			ft.spare(after[:i]...)
			q := e.clone(t, "after-"+target)
			key := &write.Key{Value: "after-" + target, Fingerprint: "no"}
			var view svcauth.QuestionView
			var completion string
			err := failNamedCall(t, ft, target, func() error {
				var err error
				view, completion, err = e.failing(ft).AnswerQuestion(e.ctx, e.holder, key, e.tender, q.ID, false, q.RecordVersion)
				return err
			})
			require.NoError(t, err, "the answer stands")
			assert.Equal(t, authoring.QuestionDeclined, view.State)
			assert.Equal(t, svcauth.StepPending, completion)
			row, err := e.store.Question(e.ctx, tenant, q.ID)
			require.NoError(t, err)
			assert.Nil(t, row.StepCompletedAt)
			again, completion, err := e.svc.AnswerQuestion(e.ctx, e.holder, key, e.tender, q.ID, false, q.RecordVersion)
			require.NoError(t, err)
			assert.Equal(t, view.ID, again.ID)
			assert.Equal(t, svcauth.StepPending, completion, "a repeat of the key reports the completion that is still pending")
			e.confirmSteps(t)
		})
	}
	t.Run("not read back", func(t *testing.T) {
		q := e.clone(t, "unread")
		deps := e.deps
		deps.Engine = unconfirmedTask{e.deps.Engine}
		_, completion, err := svcauth.New(deps).AnswerQuestion(e.ctx, e.holder, &write.Key{Value: "unread", Fingerprint: "no"}, e.tender, q.ID, false, q.RecordVersion)
		require.NoError(t, err)
		assert.Equal(t, svcauth.StepPending, completion, "a task still open when read back is not a confirmed completion")
		e.confirmSteps(t)
	})
}

func TestParticipationAnswerRefusals(t *testing.T) {
	e := newParticipationEnv(t)
	tenant := e.id.TenantID
	fr := newArmedFaults(t)
	svcR := e.failing(fr)
	answer := func(svc *svcauth.Authoring, key string, q authoring.Question) error {
		_, _, err := svc.AnswerQuestion(e.ctx, e.holder, &write.Key{Value: key, Fingerprint: "no"}, e.tender, q.ID, false, q.RecordVersion)
		return err
	}

	sweepRefusal(t, "unknown", fr, tenant, "PARTICIPATION_QUESTION_NOT_FOUND", func(attempt int) error {
		_, _, err := svcR.AnswerQuestion(e.ctx, e.holder, &write.Key{Value: fmt.Sprintf("unknown-%d", attempt), Fingerprint: "no"}, e.tender, uuid.New(), false, 1)
		return err
	})

	q := e.clone(t, "no-task")
	e.engine.mu.Lock()
	open := e.engine.steps
	e.engine.steps = nil
	e.engine.mu.Unlock()
	assert.Equal(t, "STEP_NOT_OPEN", codeName(t, answer(e.svc, "no-task", q)), "a question whose task is not open takes no answer")
	e.engine.mu.Lock()
	e.engine.steps = open
	e.engine.mu.Unlock()

	// A writer that changes the question between the checks and the lock is refused with nothing written.
	raced := e.clone(t, "raced")
	deps := e.deps
	deps.Tenders = &lockHook{TenderAccess: e.deps.Tenders, before: func() {
		_, err := admin(t).Exec(context.Background(), `UPDATE participation_question SET record_version = record_version + 1 WHERE id = $1`, raced.ID)
		require.NoError(t, err)
	}}
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, answer(svcauth.New(deps), "raced", raced)))
	row, err := e.store.Question(e.ctx, tenant, raced.ID)
	require.NoError(t, err)
	assert.Equal(t, authoring.QuestionOpen, row.State)

	// A store that finds no row at the write answers the same conflict.
	missed := e.clone(t, "missed")
	fm := newArmedFaults(t)
	fm.err = authoring.ErrNotFound
	err = failNamedCallAs(t, fm, "Store.AnswerQuestion", false, func() error { return answer(e.failing(fm), "missed", missed) })
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err))

	// A key used with another body is refused before anything else.
	done := e.clone(t, "done")
	require.NoError(t, answer(e.svc, "reused", done))
	_, _, err = e.svc.AnswerQuestion(e.ctx, e.holder, &write.Key{Value: "reused", Fingerprint: "another body"}, e.tender, done.ID, false, done.RecordVersion)
	assert.Equal(t, "IDEMPOTENCY_KEY_REUSED", codeName(t, err))
	listed, _, err := e.svc.Questions(e.ctx, e.id, e.tender, portauth.QuestionFilter{Limit: 10})
	require.NoError(t, err)
	var answered int
	for _, v := range listed {
		if v.ID == done.ID {
			answered++
			assert.Nil(t, v.TaskID, "an answered question has no open task")
		}
	}
	assert.Equal(t, 1, answered)

	// An ended Stage, a Tender on hold and a closed Tender take no answer.
	var state string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM tender WHERE id = $1`, e.tender).Scan(&state))
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := admin(t).Exec(context.Background(), query, args...)
		require.NoError(t, err)
	}
	unstarted := e.clone(t, "unstarted")
	exec(`UPDATE participation_question SET stage_id = $2 WHERE id = $1`, unstarted.ID, insertStage(t, tenant, e.tender, "generic", false))
	unstarted, err = e.store.Question(e.ctx, tenant, unstarted.ID)
	require.NoError(t, err)
	assert.Equal(t, "STEP_NOT_OPEN", codeName(t, answer(e.svc, "unstarted", unstarted)), "a question of a Stage with no workflow instance has no task")
	exec(`UPDATE stage SET ended_at = clock_timestamp() WHERE id = $1`, raced.StageID)
	assert.Equal(t, "STAGE_ENDED", codeName(t, answer(e.svc, "ended", row)))
	exec(`UPDATE stage SET ended_at = NULL WHERE id = $1`, raced.StageID)
	exec(`UPDATE tender SET state = 'on_hold' WHERE id = $1`, e.tender)
	assert.Equal(t, "TENDER_ON_HOLD", codeName(t, answer(e.svc, "hold", row)))
	exec(`UPDATE tender SET state = $2::tender_state WHERE id = $1`, e.tender, state)
	closeTender(t, e.tender)
	assert.Equal(t, "TENDER_CLOSED", codeName(t, answer(e.svc, "closed", row)))
	e.confirmSteps(t)
}

// ownClaims limits the claim of the step job to the tenant of the test; the claim itself reads every tenant.
type ownClaims struct {
	portauth.Store
	tenant uuid.UUID
}

func (c ownClaims) ClaimParticipationSteps(ctx context.Context, lease time.Duration, batch int) ([]portauth.Ref, error) {
	refs, err := c.Store.ClaimParticipationSteps(ctx, lease, batch)
	return slices.DeleteFunc(refs, func(r portauth.Ref) bool { return r.TenantID != c.tenant }), err
}

func TestParticipationStepJobFailuresAndRecovery(t *testing.T) {
	e := newParticipationEnv(t)
	tenant := e.id.TenantID
	loop := tenantPool(t, postgres.RoleLoop)
	store := pgauth.NewStore(loop)
	jobDeps := svcauth.Deps{
		Tx: postgres.NewTransactor(loop), Store: ownClaims{Store: store, tenant: tenant}, Reads: store,
		Tenders: svclc.NewLockGate(pglc.NewStore(loop)), Engine: e.engine, Steps: e.engine, Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(),
	}
	// unconfirmed answers a clone with the engine refusing the completion, so the answer stands with its task open,
	// and dates the answer past the job's grace.
	unconfirmed := func(t *testing.T, key string) authoring.Question {
		t.Helper()
		q := e.clone(t, key)
		e.engine.mu.Lock()
		e.engine.completeErr = errors.New("the engine is down")
		e.engine.mu.Unlock()
		_, completion, err := e.svc.AnswerQuestion(e.ctx, e.holder, &write.Key{Value: key, Fingerprint: "no"}, e.tender, q.ID, false, q.RecordVersion)
		e.engine.mu.Lock()
		e.engine.completeErr = nil
		e.engine.mu.Unlock()
		require.NoError(t, err)
		require.Equal(t, svcauth.StepPending, completion)
		_, err = admin(t).Exec(context.Background(), `UPDATE participation_question SET answered_at = clock_timestamp() - interval '1 minute' WHERE id = $1`, q.ID)
		require.NoError(t, err)
		return q
	}
	confirmed := func(t *testing.T, id uuid.UUID) bool {
		t.Helper()
		q, err := e.store.Question(e.ctx, tenant, id)
		require.NoError(t, err)
		return q.StepCompletedAt != nil
	}
	// pass runs the job with the given call failed.
	pass := func(t *testing.T, f *armedFaults, target string) (int, error) {
		var n int
		run := func() error {
			var err error
			n, err = svcauth.New(faultyAuthoringDeps(f, jobDeps)).ParticipationStepsPass(context.Background(), 100, 0)
			return err
		}
		if target == "" {
			return n, run()
		}
		err := failNamedCall(t, f, target, run)
		return n, err
	}

	t.Run("failed calls leave the answer unconfirmed until a pass completes it", func(t *testing.T) {
		q := unconfirmed(t, "failing")
		for _, target := range []string{"Store.ClaimParticipationSteps", "Tx.RunInTenantTx", "Store.Question"} {
			ff := newArmedFaults(t)
			_, err := pass(t, ff, target)
			assert.ErrorIs(t, err, ff.err, target)
			assert.False(t, confirmed(t, q.ID), "a failed %s confirms nothing", target)
		}
		fo := newArmedFaults(t)
		n, err := pass(t, fo, "Engine.Instance")
		require.NoError(t, err, "a failed engine read leaves the question for the next pass")
		assert.Zero(t, n)
		assert.False(t, confirmed(t, q.ID))
		n, err = pass(t, newArmedFaults(t), "")
		require.NoError(t, err)
		assert.Equal(t, 1, n, "the next pass completes the task with the answerer's identity")
		assert.True(t, confirmed(t, q.ID))
		e.engine.mu.Lock()
		assert.Contains(t, slices.Collect(maps.Values(e.engine.completed)), e.holder.UserID, "the job completed a task as the answerer")
		e.engine.mu.Unlock()
	})

	t.Run("a task that is no longer open is recorded as done", func(t *testing.T) {
		q := unconfirmed(t, "gone")
		e.engine.mu.Lock()
		e.engine.steps = slices.DeleteFunc(e.engine.steps, func(s portlc.Step) bool { return s.NodeKey == q.NodeKey })
		e.engine.mu.Unlock()
		ff := newArmedFaults(t)
		ff.spare("Engine.Instance")
		_, err := pass(t, ff, "Store.SetQuestionStepCompleted")
		assert.ErrorIs(t, err, ff.err)
		assert.False(t, confirmed(t, q.ID), "a failed write leaves the question for the next pass")
		n, err := pass(t, newArmedFaults(t), "")
		require.NoError(t, err)
		assert.Equal(t, 1, n)
		assert.True(t, confirmed(t, q.ID))
	})

	t.Run("a question of a Stage with no workflow instance is left alone", func(t *testing.T) {
		q := unconfirmed(t, "no-instance")
		_, err := admin(t).Exec(context.Background(), `UPDATE participation_question SET stage_id = $2 WHERE id = $1`, q.ID,
			insertStage(t, tenant, e.tender, "generic", false))
		require.NoError(t, err)
		n, err := pass(t, newArmedFaults(t), "")
		require.NoError(t, err)
		assert.Zero(t, n)
		assert.False(t, confirmed(t, q.ID))
	})
	e.confirmSteps(t)
}

func TestDraftingPreferenceReadsAndMembershipFailWholeOnAnyDependencyFailure(t *testing.T) {
	e := newReviewEnv(t)
	tenant := e.id.TenantID
	f := newArmedFaults(t)
	svc := e.failing(f)
	_, err := e.svc.SetPreference(e.ctx, e.preparator, "offer_db", true)
	require.NoError(t, err)
	_, err = e.svc.SetPreference(e.ctx, e.preparator, "tender_db", false)
	require.NoError(t, err)

	var page []authoring.Preference
	var next *uuid.UUID
	failed := sweepInSubtest(t, "list", f, tenant, func(int) error {
		var err error
		page, next, err = svc.Preferences(e.ctx, e.preparator, nil, uuid.Nil, 1)
		return err
	})
	assert.Contains(t, failed, "Store.Preferences")
	require.Len(t, page, 1)
	require.NotNil(t, next, "a second preference follows the first")
	rest, last, err := e.svc.Preferences(e.ctx, e.preparator, nil, *next, 1)
	require.NoError(t, err)
	assert.Len(t, rest, 1)
	assert.NotEqual(t, page[0].ID, rest[0].ID, "the cursor moves past the first row")
	assert.Nil(t, last)

	failed = sweepInSubtest(t, "membership", f, tenant, func(int) error {
		return postgres.NewTransactor(tenantPool(t, postgres.RoleApp)).RunInTx(e.ctx, func(ctx context.Context) error {
			return svc.MembershipRevoked(ctx, tenant, e.preparator.UserID)
		})
	})
	assert.Contains(t, failed, "Store.DeletePreferencesOfUser")
	assert.Contains(t, failed, "Store.RemoveRunRecipient")
	left, _, err := e.svc.Preferences(e.ctx, e.preparator, nil, uuid.Nil, 10)
	require.NoError(t, err)
	assert.Empty(t, left, "the run that no failure reached deleted the preferences")
}

// grantedPairs allows the users it holds on every Tender.
type grantedPairs map[uuid.UUID]bool

func (g grantedPairs) Check(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, bool) (access.Grant, error) {
	return access.Grant{}, nil
}

func (g grantedPairs) BatchCheck(_ context.Context, _ uuid.UUID, pairs []port.GrantPair) ([]access.Grant, error) {
	out := make([]access.Grant, len(pairs))
	for i, p := range pairs {
		if g[p.UserID] {
			out[i] = access.Grant{Level: access.LevelView}
		}
	}
	return out, nil
}

func TestAddendumQueuePagingAndRestrictedTenders(t *testing.T) {
	e := newVersionsEnv(t)
	tenant := e.id.TenantID
	open, restricted := e.tender(t), e.tender(t)
	oldest := e.record(t, open, "first.pdf", []byte("%PDF-1.7 first"))
	hidden := e.record(t, restricted, "second.pdf", []byte("%PDF-1.7 second"))
	newest := e.record(t, open, "third.pdf", []byte("%PDF-1.7 third"))
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, restricted)
	require.NoError(t, err)
	base := time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC)
	for i, v := range []documents.Version{oldest, hidden, newest} {
		_, err := unguarded(t).Exec(context.Background(), `UPDATE document_version SET addendum_reasons = ARRAY['deadline_moved'], received_at = $2 WHERE id = $1`,
			v.ID, base.Add(time.Duration(i)*time.Hour))
		require.NoError(t, err)
	}
	adminID := identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	store := pgauth.NewStore(tenantPool(t, postgres.RoleApp))
	svc := func(grants port.Grants) *svcauth.Authoring {
		return svcauth.New(svcauth.Deps{Store: store, Grants: grants})
	}
	ids := func(items []authoring.AddendumItem) []uuid.UUID {
		out := make([]uuid.UUID, len(items))
		for i, it := range items {
			out[i] = it.VersionID
		}
		return out
	}

	items, next, err := svc(grantedPairs{}).AddendumQueue(e.ctx, adminID, nil, svcauth.AddendumCursor{}, 10)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{oldest.ID, newest.ID}, ids(items), "a restricted Tender's item stays out of the queue of a user it does not grant")
	assert.Nil(t, next)
	items, _, err = svc(grantedPairs{adminID.UserID: true}).AddendumQueue(e.ctx, adminID, nil, svcauth.AddendumCursor{}, 10)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{oldest.ID, hidden.ID, newest.ID}, ids(items), "a granted user sees it, oldest first")

	items, next, err = svc(grantedPairs{adminID.UserID: true}).AddendumQueue(e.ctx, adminID, nil, svcauth.AddendumCursor{}, 2)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{oldest.ID, hidden.ID}, ids(items))
	require.NotNil(t, next, "a third item follows")
	assert.Equal(t, hidden.ID, next.ID)
	rest, _, err := svc(grantedPairs{adminID.UserID: true}).AddendumQueue(e.ctx, adminID, nil, *next, 2)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{newest.ID}, ids(rest), "the cursor continues after the last item of the page")

	// A failed grant check hides the restricted items and leaves the rest; a failed read fails the call.
	f := newArmedFaults(t)
	failing := svcauth.New(faultyAuthoringDeps(f, svcauth.Deps{Store: store, Grants: grantedPairs{adminID.UserID: true}}))
	err = failNamedCall(t, f, "Grants.BatchCheck", func() error {
		var err error
		items, _, err = failing.AddendumQueue(e.ctx, adminID, nil, svcauth.AddendumCursor{}, 10)
		return err
	})
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{oldest.ID, newest.ID}, ids(items))
	fr := newArmedFaults(t)
	fr.spare("Grants.BatchCheck")
	failed := sweepInSubtest(t, "read", fr, tenant, func(int) error {
		_, _, err := svcauth.New(faultyAuthoringDeps(fr, svcauth.Deps{Store: store, Grants: grantedPairs{adminID.UserID: true}})).
			AddendumQueue(e.ctx, adminID, nil, svcauth.AddendumCursor{}, 10)
		return err
	})
	assert.Equal(t, []string{"Store.AddendumQueue"}, failed)
}

func TestMembershipRevokedLeavesRunRecipients(t *testing.T) {
	e := newAutomationEnv(t, nil)
	revoked, kept := uuid.New(), uuid.New()
	v, _, err := e.svc.StartRun(e.ctx, e.preparator, &write.Key{Value: "r1", Fingerprint: "r1"}, e.tender, e.deliverable, svcauth.RunStart{
		Recipients: []authoring.Recipient{{Kind: "user", ID: revoked}, {Kind: "user", ID: kept}, {Kind: "department", ID: revoked}},
	})
	require.NoError(t, err)
	require.NoError(t, postgres.NewTransactor(tenantPool(t, postgres.RoleApp)).RunInTx(e.ctx, func(ctx context.Context) error {
		return e.svc.MembershipRevoked(ctx, e.id.TenantID, revoked)
	}))
	r, err := e.store.Run(e.ctx, e.id.TenantID, v.ID)
	require.NoError(t, err)
	assert.Equal(t, []authoring.Recipient{{Kind: "user", ID: kept}, {Kind: "department", ID: revoked}}, r.Recipients,
		"the user leaves the recipients of every live run (§6.2.1.32)")
}

func TestParticipationQuestionList_StateAndStageFilters_NarrowTheList(t *testing.T) {
	e := newParticipationEnv(t)
	tenant := e.id.TenantID
	declined := e.question
	_, _, err := e.answer(e.id, "authoring-filter-declined", false, declined.RecordVersion)
	require.NoError(t, err)
	openHere := e.clone(t, "authoring-open-here")
	openElsewhere := e.clone(t, "authoring-open-elsewhere")
	otherStage := insertStage(t, tenant, e.tender, "generic", false)
	_, err = admin(t).Exec(context.Background(), `UPDATE participation_question SET stage_id = $2 WHERE id = $1`, openElsewhere.ID, otherStage)
	require.NoError(t, err)

	open, decl := authoring.QuestionOpen, authoring.QuestionDeclined
	here := declined.StageID
	cases := []struct {
		name   string
		filter portauth.QuestionFilter
		want   []uuid.UUID
	}{
		{name: "no filter lists every question of the Tender", want: []uuid.UUID{declined.ID, openHere.ID, openElsewhere.ID}},
		{name: "a state alone", filter: portauth.QuestionFilter{State: &open}, want: []uuid.UUID{openHere.ID, openElsewhere.ID}},
		{name: "another state alone", filter: portauth.QuestionFilter{State: &decl}, want: []uuid.UUID{declined.ID}},
		{name: "a Stage alone", filter: portauth.QuestionFilter{StageID: &here}, want: []uuid.UUID{declined.ID, openHere.ID}},
		{name: "another Stage alone", filter: portauth.QuestionFilter{StageID: &otherStage}, want: []uuid.UUID{openElsewhere.ID}},
		{name: "a state and a Stage together", filter: portauth.QuestionFilter{State: &open, StageID: &here}, want: []uuid.UUID{openHere.ID}},
		{name: "a state and a Stage that share no question", filter: portauth.QuestionFilter{State: &decl, StageID: &otherStage}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.filter.Limit = 10
			got, _, err := e.svc.Questions(e.ctx, e.id, e.tender, tc.filter)
			require.NoError(t, err)
			ids := make([]uuid.UUID, len(got))
			for i, v := range got {
				ids[i] = v.ID
			}
			assert.ElementsMatch(t, tc.want, ids)
		})
	}
}

func TestParticipationQuestionList_OtherTenantsTender_IsNotFound(t *testing.T) {
	owner := newParticipationEnv(t)
	stranger := newReviewEnv(t)
	require.NotEqual(t, owner.id.TenantID, stranger.id.TenantID)
	api := newHTTPAPI(t, authoringhttp.Routes(authoringhttp.Services{Authoring: owner.svc}))
	path := "/api/v1/tenders/" + owner.tender.String() + "/participation-questions"

	own := api.do(owner.id, http.MethodGet, path, nil).ok(t, http.StatusOK).Items(t)
	require.Len(t, own, 1, "the owning tenant lists its question")
	api.do(stranger.id, http.MethodGet, path, nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
}

func TestAddendumQueue_TenderFilterAndTenant_ScopeTheQueue(t *testing.T) {
	mine, theirs := newVersionsEnv(t), newVersionsEnv(t)
	require.NotEqual(t, mine.id.TenantID, theirs.id.TenantID)
	flag := func(e *versionsEnv, tender uuid.UUID, name string) documents.Version {
		v := e.record(t, tender, name, []byte("%PDF-1.7 "+name))
		_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET addendum_reasons = ARRAY['deadline_moved'] WHERE id = $1`, v.ID)
		require.NoError(t, err)
		return v
	}
	tenderA, tenderB, foreign := mine.tender(t), mine.tender(t), theirs.tender(t)
	inA, inB := flag(mine, tenderA, "authoring-a.pdf"), flag(mine, tenderB, "authoring-b.pdf")
	foreignVersion := flag(theirs, foreign, "authoring-foreign.pdf")
	svc := svcauth.New(svcauth.Deps{Store: pgauth.NewStore(tenantPool(t, postgres.RoleApp))})
	adminOf := func(e *versionsEnv) identity.Identity {
		return identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	}
	list := func(e *versionsEnv, tender *uuid.UUID) []uuid.UUID {
		items, _, err := svc.AddendumQueue(e.ctx, adminOf(e), tender, svcauth.AddendumCursor{}, 100)
		require.NoError(t, err)
		out := make([]uuid.UUID, len(items))
		for i, it := range items {
			out[i] = it.VersionID
		}
		return out
	}

	assert.ElementsMatch(t, []uuid.UUID{inA.ID, inB.ID}, list(mine, nil), "the queue holds the caller's tenant only")
	assert.Equal(t, []uuid.UUID{foreignVersion.ID}, list(theirs, nil))
	assert.Equal(t, []uuid.UUID{inA.ID}, list(mine, &tenderA), "a Tender filter lists that Tender's versions only")
	assert.Empty(t, list(mine, &foreign), "another tenant's Tender gives an empty list")
	unknown := uuid.New()
	assert.Empty(t, list(mine, &unknown), "an unknown Tender gives an empty list")
}

func authoringAnswerPath(tender, question uuid.UUID) string {
	return "/api/v1/tenders/" + tender.String() + "/participation-questions/" + question.String() + "/answer"
}

func authoringAnswerBody(yes bool, rv int64) map[string]any {
	return map[string]any{"input_required": yes, "record_version": rv}
}

func authoringAnswerAPI(t *testing.T, svc *svcauth.Authoring) *httpAPI {
	t.Helper()
	return newHTTPAPI(t, authoringhttp.Routes(authoringhttp.Services{Authoring: svc}))
}

// authoringAnswerRestrictedService restricts the Tender and has its gate answer the Admin's grant check with the grant.
func authoringAnswerRestrictedService(t *testing.T, e *participationEnv, grant access.Grant) *svcauth.Authoring {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	require.NoError(t, err)
	ctrl := gomock.NewController(t)
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().Check(gomock.Any(), e.id.TenantID, e.tender, e.id.UserID, true).Return(grant, nil)
	depts := mocks.NewMockSystemDepartments(ctrl)
	depts.EXPECT().Resolve(gomock.Any(), e.id.TenantID).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	d := e.deps
	d.Tenders = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(depts, grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(), e.writes, openCrypto{}))
	return svcauth.New(d)
}

func TestAnswerQuestionRoute_QuestionOfAnotherTender_Returns404AndChangesNothing(t *testing.T) {
	e := newParticipationEnv(t)
	var other uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `INSERT INTO tender (id, tenant_id, title, received_at)
		VALUES (gen_random_uuid(), $1, 'Second works', now()) RETURNING id`, e.id.TenantID).Scan(&other))
	before := tenantRows(t, e.id.TenantID)
	steps := e.engine.state()

	authoringAnswerAPI(t, e.svc).keyed(e.id, http.MethodPost, authoringAnswerPath(other, e.question.ID), authoringAnswerBody(false, e.question.RecordVersion)).
		refused(t, http.StatusNotFound, "PARTICIPATION_QUESTION_NOT_FOUND")

	assert.Equal(t, before, tenantRows(t, e.id.TenantID), "the question of the other Tender is not answered and nothing is written")
	assert.Equal(t, steps, e.engine.state(), "no task is completed")
	row, err := e.store.Question(e.ctx, e.id.TenantID, e.question.ID)
	require.NoError(t, err)
	assert.Equal(t, authoring.QuestionOpen, row.State)
	e.confirmSteps(t)
}

func TestAnswerQuestionRoute_RestrictedTenderWithoutEditGrant_RefusesAndChangesNothing(t *testing.T) {
	cases := []struct {
		name   string
		grant  access.Grant
		status int
		code   string
	}{
		{name: "a view grant only", grant: access.Grant{Level: access.LevelView}, status: http.StatusForbidden, code: "GRANT_LEVEL_INSUFFICIENT"},
		{name: "no grant", status: http.StatusNotFound, code: "TENDER_NOT_FOUND"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newParticipationEnv(t)
			svc := authoringAnswerRestrictedService(t, e, tc.grant)
			before := tenantRows(t, e.id.TenantID)
			steps := e.engine.state()

			authoringAnswerAPI(t, svc).keyed(e.id, http.MethodPost, authoringAnswerPath(e.tender, e.question.ID), authoringAnswerBody(false, e.question.RecordVersion)).
				refused(t, tc.status, tc.code)

			assert.Equal(t, before, tenantRows(t, e.id.TenantID), "nothing is written for the tenant")
			assert.Equal(t, steps, e.engine.state(), "no task is completed")
			e.confirmSteps(t)
		})
	}
}

func TestAnswerQuestionRoute_NoOnQuestionWithoutPackage_Answers200AndLogsNullPackage(t *testing.T) {
	e := newParticipationEnv(t)
	_, err := admin(t).Exec(context.Background(), `UPDATE participation_question SET package_id = NULL WHERE id = $1`, e.question.ID)
	require.NoError(t, err)

	got := authoringAnswerAPI(t, e.svc).keyed(e.holder, http.MethodPost, authoringAnswerPath(e.tender, e.question.ID), authoringAnswerBody(false, e.question.RecordVersion)).
		ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, string(authoring.QuestionDeclined), got["state"])
	assert.Contains(t, got, "package_id")
	assert.Nil(t, got["package_id"])
	var kind string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT jsonb_typeof(payload::jsonb -> 'package_id') FROM evidence_log
		WHERE chain_key = $1 AND entry_type = 'DepartmentDeclined'`, e.tender).Scan(&kind))
	assert.Equal(t, "null", kind, "the DepartmentDeclined entry carries package_id as null, not a zero id")
	e.confirmSteps(t)
}

func TestParticipationQuestionsRoute_NoTaskShown_CarriesNullTaskAndDueAndNoOverdueKey(t *testing.T) {
	cases := []struct {
		name  string
		serve func(e *participationEnv) svcauth.Deps
	}{
		{"the engine read fails", func(e *participationEnv) svcauth.Deps {
			d := e.deps
			d.Engine = authoringFileDownEngine{e.engine}
			return d
		}},
		{"the engine shows no task of the question's node", func(e *participationEnv) svcauth.Deps {
			e.engine.steps = nil
			return e.deps
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newParticipationEnv(t)
			api := authoringAnswerAPI(t, svcauth.New(tc.serve(e)))

			list := api.do(e.id, http.MethodGet, "/api/v1/tenders/"+e.tender.String()+"/participation-questions", nil).ok(t, http.StatusOK).Items(t)

			require.Len(t, list, 1)
			assert.Equal(t, string(authoring.QuestionOpen), list[0]["state"])
			assert.Contains(t, list[0], "task_id")
			assert.Nil(t, list[0]["task_id"])
			assert.Nil(t, list[0]["due_at"])
			assert.NotContains(t, list[0], "overdue", "whether the question is overdue is unknown")
		})
	}
}

func TestParticipationQuestionsRoute_TaskShownWithNoDueTime_CarriesOverdueFalse(t *testing.T) {
	e := newParticipationEnv(t)
	for i := range e.engine.steps {
		if e.engine.steps[i].ID == e.task {
			e.engine.steps[i].DueAt = nil
		}
	}

	list := authoringAnswerAPI(t, e.svc).do(e.id, http.MethodGet, "/api/v1/tenders/"+e.tender.String()+"/participation-questions", nil).ok(t, http.StatusOK).Items(t)

	require.Len(t, list, 1)
	assert.Equal(t, false, list[0]["overdue"])
}

func TestAnswerQuestionRoute_AnsweredQuestion_CarriesNoOverdueKey(t *testing.T) {
	cases := []struct {
		name string
		yes  bool
	}{
		{name: "a yes", yes: true},
		{name: "a no", yes: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newParticipationEnv(t)
			api := authoringAnswerAPI(t, e.svc)
			list := api.do(e.id, http.MethodGet, "/api/v1/tenders/"+e.tender.String()+"/participation-questions", nil).ok(t, http.StatusOK).Items(t)
			require.Len(t, list, 1)
			require.Equal(t, true, list[0]["overdue"], "the open question is overdue, so the key is absent below because of the answer")

			got := api.keyed(e.holder, http.MethodPost, authoringAnswerPath(e.tender, e.question.ID), authoringAnswerBody(tc.yes, e.question.RecordVersion)).
				ok(t, http.StatusOK).JSON(t)

			assert.NotEqual(t, string(authoring.QuestionOpen), got["state"])
			assert.NotContains(t, got, "overdue")
			e.confirmSteps(t)
			answered := api.do(e.id, http.MethodGet, "/api/v1/tenders/"+e.tender.String()+"/participation-questions", nil).ok(t, http.StatusOK).Items(t)
			require.Len(t, answered, 1)
			assert.Subset(t, answered[0], map[string]any{"task_id": nil, "due_at": nil, "answered_by_user_id": e.holder.UserID.String()})
			assert.NotEmpty(t, answered[0]["answered_at"])
			assert.NotContains(t, answered[0], "overdue")
		})
	}
}

// pstepLog keeps the warning lines the step job logs.
type pstepLog struct {
	nopLog
	mu    sync.Mutex
	warns []string
}

func (l *pstepLog) Warn(msg string, _ map[string]any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.warns = append(l.warns, msg)
}

func (l *pstepLog) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.warns)
}

func TestParticipationStepJobEndsTheRetriesAfterTwentyFourHours(t *testing.T) {
	e := newParticipationEnv(t)
	tenant := e.id.TenantID
	loop := tenantPool(t, postgres.RoleLoop)
	store := pgauth.NewStore(loop)
	log := &pstepLog{}
	job := svcauth.New(svcauth.Deps{
		Tx: postgres.NewTransactor(loop), Store: ownClaims{Store: store, tenant: tenant}, Reads: store,
		Tenders: svclc.NewLockGate(pglc.NewStore(loop)), Engine: e.engine, Steps: e.engine, Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(),
		Failures: svclc.NewRecorder(pglc.NewStore(loop), pgevidence.NewLog(), "decision_step"), Log: log,
	})
	answeredAgo := func(age string) {
		t.Helper()
		_, err := admin(t).Exec(context.Background(), `UPDATE participation_question SET answered_at = clock_timestamp() - $2::interval WHERE id = $1`, e.question.ID, age)
		require.NoError(t, err)
	}
	failures := func() []string {
		t.Helper()
		rows, err := admin(t).Query(context.Background(), `SELECT error_code FROM terminal_failure WHERE subject_id = $1 AND operation = 'participation_step_completion'`, e.question.ID)
		require.NoError(t, err)
		defer rows.Close()
		var codes []string
		for rows.Next() {
			var c string
			require.NoError(t, rows.Scan(&c))
			codes = append(codes, c)
		}
		return codes
	}

	e.engine.mu.Lock()
	e.engine.completeErr = errors.New("the engine refuses the answerer")
	e.engine.mu.Unlock()
	_, completion, err := e.answer(e.holder, "p24", false, e.question.RecordVersion)
	require.NoError(t, err)
	require.Equal(t, svcauth.StepPending, completion)

	answeredAgo("1 minute")
	n, err := job.ParticipationStepsPass(context.Background(), 100, 0)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Equal(t, 1, log.count(), "each failed attempt is logged")
	assert.Empty(t, failures(), "an answer younger than 24 hours is retried without a record")

	answeredAgo("25 hours")
	n, err = job.ParticipationStepsPass(context.Background(), 100, 0)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Equal(t, 2, log.count())
	assert.Equal(t, []string{"RETRY_WINDOW_ELAPSED"}, failures(), "a completion still failing 24 hours after the answer gets the record (§7.3.29 step 13)")

	e.engine.mu.Lock()
	e.engine.completeErr = nil
	e.engine.mu.Unlock()
	n, err = job.ParticipationStepsPass(context.Background(), 100, 0)
	require.NoError(t, err)
	assert.Zero(t, n, "the job skips the question from then on")
	assert.Len(t, failures(), 1)
	q, err := e.store.Question(e.ctx, tenant, e.question.ID)
	require.NoError(t, err)
	assert.Nil(t, q.StepCompletedAt)
}
