//go:build integration

package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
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
	assert.True(t, listed[0].Overdue, "an open question past its task's due time is overdue")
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

func TestParticipationNoOnBehalfAndTheStepJob(t *testing.T) {
	e := newParticipationEnv(t)
	got, _, err := e.answer(e.id, "n1", false, e.question.RecordVersion)
	require.NoError(t, err, "a Tender Admin answers in the department's place (§7.3.29 step 10)")
	assert.Equal(t, authoring.QuestionDeclined, got.State)
	assert.Nil(t, got.DeliverableID)
	var onBehalf bool
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT (payload ->> 'on_behalf')::boolean FROM evidence_log
		WHERE chain_key = $1 AND entry_type = 'DepartmentDeclined'`, e.tender).Scan(&onBehalf))
	assert.True(t, onBehalf)

	_, err = admin(t).Exec(context.Background(), `UPDATE participation_question SET step_completed_at = NULL,
		answered_at = now() - interval '1 minute' WHERE id = $1`, e.question.ID)
	require.NoError(t, err)
	task := uuid.New()
	e.engine.steps = append(e.engine.steps, portlc.Step{ID: task, InstanceID: e.instance, NodeKey: "Fin/Ask", Status: "READY",
		RecordVersion: 1, Holders: []uuid.UUID{e.id.UserID}})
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
