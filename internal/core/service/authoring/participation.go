package authoring

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	resultQuestion   = "participation_question"
	StepPending      = "pending"
	participationJob = "decision_step"
	// participationRetryWindow is how long after the answer the step job retries a completion (§7.3.29 step 13).
	participationRetryWindow = 24 * time.Hour
	codeRetryWindowElapsed   = "RETRY_WINDOW_ELAPSED"
)

var errTaskNotCompleted = errors.New("the participation task is not completed after the completion")

// QuestionView is a participation question with its open task, when the engine shows one.
type QuestionView struct {
	authoring.Question
	TaskID *uuid.UUID
	DueAt  *time.Time
	// Overdue is set only when the engine showed the question's task.
	Overdue *bool
}

// Questions lists a Tender's participation questions with the open participation task of each, read from the engine
// with the caller's identity (§7.3.29 step 2). An engine failure leaves the task fields empty.
func (a *Authoring) Questions(ctx context.Context, id identity.Identity, tenderID uuid.UUID, f portauth.QuestionFilter) ([]QuestionView, *uuid.UUID, error) {
	if _, err := a.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return nil, nil, err
	}
	limit := f.Limit
	f.Limit++
	rows, err := a.d.Store.Questions(ctx, id.TenantID, tenderID, f)
	if err != nil {
		return nil, nil, err
	}
	var next *uuid.UUID
	if len(rows) > limit {
		rows = rows[:limit]
		next = &rows[limit-1].ID
	}
	steps := map[uuid.UUID][]portlc.Step{}
	out := make([]QuestionView, len(rows))
	for i, q := range rows {
		out[i] = QuestionView{Question: q}
		if q.InstanceID == nil || q.State != authoring.QuestionOpen {
			continue
		}
		open, ok := steps[*q.InstanceID]
		if !ok {
			open, _ = a.d.Engine.OpenSteps(ctx, id, q.InstanceID, nil)
			steps[*q.InstanceID] = open
		}
		if s, found := questionStep(open, q); found {
			out[i].TaskID, out[i].DueAt = &s.ID, s.DueAt
			overdue := s.DueAt != nil && s.DueAt.Before(a.now())
			out[i].Overdue = &overdue
		}
	}
	return out, next, nil
}

func questionStep(steps []portlc.Step, q authoring.Question) (portlc.Step, bool) {
	i := slices.IndexFunc(steps, func(s portlc.Step) bool {
		return s.NodeKey == q.NodeKey && (s.Status == "READY" || s.Status == "IN_PROGRESS")
	})
	if i < 0 {
		return portlc.Step{}, false
	}
	return steps[i], true
}

// answerable refuses a Tender on hold or closed and a question that is not open, of another version or of an ended
// Stage (§7.3.29 steps 3 and 4).
func answerable(t lifecycle.Tender, q authoring.Question, recordVersion int64) error {
	switch {
	case t.State == lifecycle.StateOnHold:
		return errcode.New(errcode.TenderOnHold, "")
	case t.TerminalAt != nil || t.State.Closed():
		return errcode.New(errcode.TenderClosed, "")
	case q.State != authoring.QuestionOpen:
		return errcode.New(errcode.ParticipationAlreadyAnswered, "")
	case q.RecordVersion != recordVersion:
		return errcode.New(errcode.OptimisticLockConflict, "").With("current_record_version", q.RecordVersion)
	case q.StageEnded:
		return errcode.New(errcode.StageEnded, "")
	}
	return nil
}

// AnswerQuestion records a department's answer: a yes creates the Deliverable from the question's plan, a no appends
// DepartmentDeclined. After the commit the participation task is completed and read back (§7.3.29 steps 3 to 12).
func (a *Authoring) AnswerQuestion(ctx context.Context, id identity.Identity, key *write.Key, tenderID, questionID uuid.UUID, yes bool, recordVersion int64) (QuestionView, string, error) {
	if res, done, err := a.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return QuestionView{}, "", err
		}
		if err := a.replayVisible(ctx, id, tenderID); err != nil {
			return QuestionView{}, "", err
		}
		return a.answered(ctx, id.TenantID, res.ID)
	}
	t, err := a.d.Tenders.Load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return QuestionView{}, "", err
	}
	q, err := a.d.Store.Question(ctx, id.TenantID, questionID)
	if errors.Is(err, authoring.ErrNotFound) || (err == nil && q.TenderID != tenderID) {
		return QuestionView{}, "", errcode.New(errcode.ParticipationQuestionNotFound, "")
	}
	if err != nil {
		return QuestionView{}, "", err
	}
	if err := answerable(t, q, recordVersion); err != nil {
		return QuestionView{}, "", err
	}
	if q.InstanceID == nil {
		return QuestionView{}, "", errcode.New(errcode.StepNotOpen, "")
	}
	open, err := a.d.Engine.OpenSteps(ctx, id, q.InstanceID, nil)
	if err != nil {
		return QuestionView{}, "", engineReadError(err)
	}
	step, found := questionStep(open, q)
	if !found {
		return QuestionView{}, "", errcode.New(errcode.StepNotOpen, "")
	}
	holder := slices.Contains(step.Holders, id.UserID)
	if !holder && !id.HasRole(identity.RoleTenderAdmin) {
		return QuestionView{}, "", errcode.New(errcode.NotStepHolder, "")
	}
	var out authoring.Question
	res, replayed, err := a.d.Writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		res := idempotency.Result{Status: 200, Type: resultQuestion, ID: q.ID}
		locked, err := a.d.Tenders.Lock(ctx, id.TenantID, tenderID)
		if err != nil {
			return res, err
		}
		lq, err := a.d.Store.LockQuestion(ctx, id.TenantID, tenderID, questionID)
		if err != nil {
			return res, err
		}
		if err := answerable(locked, lq, recordVersion); err != nil {
			return res, err
		}
		out, err = a.answer(ctx, id, lq, yes, !holder)
		return res, err
	})
	if err != nil {
		return QuestionView{}, "", err
	}
	if replayed {
		return a.answered(ctx, id.TenantID, res.ID)
	}
	return QuestionView{Question: out}, a.completeParticipation(ctx, id, out, step), nil
}

func (a *Authoring) answer(ctx context.Context, id identity.Identity, q authoring.Question, yes, onBehalf bool) (authoring.Question, error) {
	if !yes {
		out, err := a.d.Store.AnswerQuestion(ctx, q, authoring.QuestionDeclined, id.UserID, nil)
		if err != nil {
			return out, lockConflict(err)
		}
		_, err = a.append(ctx, id, q.TenderID, authoring.EntryDepartmentDeclined, map[string]any{
			"question_id": q.ID, "stage_id": q.StageID, "package_id": optID(q.PackageID), "deliverable_key": q.DeliverableKey,
			"department_id": q.DepartmentID, "answered_by": id.UserID, "on_behalf": onBehalf,
		})
		return out, err
	}
	st := NewStages(a.d.Store, a.d.Tenders, a.d.Evidence, a.d.Outbox)
	d, seq, err := st.create(ctx, person(id), id.RequestID, id.TenantID, q.TenderID, q.StageID, q.PackageID, q.ProfileVersion, q.Plan)
	if err != nil {
		return authoring.Question{}, err
	}
	if err := st.departmentsChanged(ctx, id.TenantID, q.TenderID, seq); err != nil {
		return authoring.Question{}, err
	}
	out, err := a.d.Store.AnswerQuestion(ctx, q, authoring.QuestionYes, id.UserID, &d.ID)
	return out, lockConflict(err)
}

// staleAt is the conflict of a write whose record version no longer matches: it names the current one (§10.3).
func staleAt(current int64) error {
	return errcode.New(errcode.OptimisticLockConflict, "").With("current_record_version", current)
}

func lockConflict(err error) error {
	if errors.Is(err, authoring.ErrNotFound) {
		return errcode.New(errcode.OptimisticLockConflict, "")
	}
	return err
}

// completeParticipation completes the participation task with the answer, reads it back, and records the confirmed
// completion. An unconfirmed completion is pending for the decision step job (§7.3.29 steps 12 and 13).
func (a *Authoring) completeParticipation(ctx context.Context, id identity.Identity, q authoring.Question, step portlc.Step) string {
	if a.confirmParticipationStep(ctx, id, q, step) != nil {
		return StepPending
	}
	return StepCompleted
}

func (a *Authoring) confirmParticipationStep(ctx context.Context, id identity.Identity, q authoring.Question, step portlc.Step) error {
	task := portlc.Task{ID: step.ID, RecordVersion: step.RecordVersion}
	result := map[string]any{"input_required": q.State == authoring.QuestionYes}
	k := "participation-step-" + q.ID.String()
	complete := a.d.Steps.CompleteTask
	if !slices.Contains(step.Holders, id.UserID) {
		// A Tender Admin who answered in the department's place holds no assignment, so the person's route would refuse
		// them (§7.3.29 steps 10 and 12).
		complete = a.d.Steps.CompleteTaskAs
	}
	if err := complete(ctx, id, task, result, k); err != nil {
		return err
	}
	// The reader may be a Tender Admin or the job, who hold no assignment at the task, so the read is the system
	// caller's (§7.3.29 step 12, §16.2.1).
	var back portlc.Task
	ended, err := a.d.Writes.ReadBack(ctx, func(ctx context.Context) (bool, error) {
		var err error
		back, err = a.d.Engine.SystemTask(ctx, id.TenantID, step.ID)
		return err == nil && !back.Open(), err
	})
	if err != nil {
		return err
	}
	if !ended || back.Status != "COMPLETED" {
		return errTaskNotCompleted
	}
	return a.d.Tx.RunInTenantTx(ctx, id.TenantID, func(ctx context.Context) error {
		return a.d.Store.SetQuestionStepCompleted(ctx, id.TenantID, q.ID)
	})
}

func (a *Authoring) answered(ctx context.Context, tenantID, questionID uuid.UUID) (QuestionView, string, error) {
	q, err := a.d.Store.Question(ctx, tenantID, questionID)
	if err != nil {
		return QuestionView{}, "", err
	}
	if q.StepCompletedAt != nil {
		return QuestionView{Question: q}, StepCompleted, nil
	}
	return QuestionView{Question: q}, StepPending, nil
}

// ParticipationStepsPass repeats the completion of answered questions whose task completion was not confirmed, with
// the answering person's identity (§7.3.29 step 13). A question whose task is no longer open is recorded as done.
func (a *Authoring) ParticipationStepsPass(ctx context.Context, batch int, lease time.Duration) (int, error) {
	refs, err := a.d.Store.ClaimParticipationSteps(ctx, lease, batch)
	if err != nil {
		return 0, err
	}
	done := 0
	for _, ref := range refs {
		var q authoring.Question
		if err := a.d.Tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) error {
			var err error
			q, err = a.d.Store.Question(ctx, ref.TenantID, ref.ID)
			return err
		}); err != nil {
			return done, err
		}
		if q.AnsweredBy == nil || q.InstanceID == nil {
			continue
		}
		who := identity.Identity{TenantID: ref.TenantID, UserID: *q.AnsweredBy, RequestID: participationJob}
		inst, err := a.d.Engine.Instance(ctx, ref.TenantID, *q.InstanceID)
		if err != nil {
			a.participationAttemptFailed(ctx, q, err)
			continue
		}
		open := inst.Tasks
		state := StepCompleted
		if step, found := questionStep(open, q); found {
			if cerr := a.confirmParticipationStep(ctx, who, q, step); cerr != nil {
				state = StepPending
				a.participationAttemptFailed(ctx, q, cerr)
			}
		} else if err := a.d.Tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) error {
			return a.d.Store.SetQuestionStepCompleted(ctx, ref.TenantID, q.ID)
		}); err != nil {
			return done, err
		}
		if state == StepCompleted {
			done++
		}
	}
	return done, nil
}

// participationAttemptFailed logs a failed attempt of the step job and, once the answer is 24 hours old, writes the
// terminal-failure record that stops the claims (§7.3.29 step 13).
func (a *Authoring) participationAttemptFailed(ctx context.Context, q authoring.Question, cause error) {
	if a.d.Log != nil {
		a.d.Log.Warn("participation step completion failed", map[string]any{
			"cronjob": participationJob, "question_id": q.ID, "tender_id": q.TenderID, "error": cause.Error(),
		})
	}
	if q.AnsweredAt == nil || a.now().Sub(*q.AnsweredAt) < participationRetryWindow {
		return
	}
	err := a.d.Tx.RunInTenantTx(ctx, q.TenantID, func(ctx context.Context) error {
		return a.d.Failures.Record(ctx, portlc.TerminalFailure{
			ID: a.newID(), TenantID: q.TenantID, TenderID: &q.TenderID, Operation: OpParticipationStep, SubjectID: &q.ID,
			Inputs:   map[string]any{"question_id": q.ID, "deliverable_key": q.DeliverableKey, "department_id": q.DepartmentID, "answered_by": q.AnsweredBy},
			Attempts: 1, ErrorCode: codeRetryWindowElapsed, At: a.now(),
		})
	})
	if err != nil && a.d.Log != nil {
		a.d.Log.Error("participation step failure record not written", map[string]any{"cronjob": participationJob, "question_id": q.ID, "error": err.Error()})
	}
}

// Preferences lists the caller's own drafting preferences (§7.3.23 step 5).
func (a *Authoring) Preferences(ctx context.Context, id identity.Identity, capability *string, after uuid.UUID, limit int) ([]authoring.Preference, *uuid.UUID, error) {
	rows, err := a.d.Store.Preferences(ctx, id.TenantID, id.UserID, capability, after, limit+1)
	if err != nil {
		return nil, nil, err
	}
	var next *uuid.UUID
	if len(rows) > limit {
		rows = rows[:limit]
		next = &rows[limit-1].ID
	}
	return rows, next, nil
}

// SetPreference stores the caller's preference for a capability, keyed by the caller's own id (§7.3.23 step 1).
func (a *Authoring) SetPreference(ctx context.Context, id identity.Identity, capability string, automation bool) (authoring.Preference, error) {
	return a.d.Store.UpsertPreference(ctx, authoring.Preference{
		ID: a.newID(), TenantID: id.TenantID, UserID: id.UserID, Capability: capability, Automation: automation,
	})
}

// RemovePreference deletes the caller's preference, unlogged; a missing one answers PREFERENCE_NOT_FOUND (§7.3.23
// step 3).
func (a *Authoring) RemovePreference(ctx context.Context, id identity.Identity, capability string) error {
	deleted, err := a.d.Store.DeletePreference(ctx, id.TenantID, id.UserID, capability)
	if err == nil && !deleted {
		return errcode.New(errcode.PreferenceNotFound, "")
	}
	return err
}

// MembershipRevoked deletes the user's drafting preferences, removes the user from the recipients of every live
// Automation run of the tenant and takes the user off the Deliverables they own, in the inbox transaction (§6.2.3.13,
// §6.2.1.32).
func (a *Authoring) MembershipRevoked(ctx context.Context, tenantID, userID uuid.UUID) error {
	if err := a.d.Store.DeletePreferencesOfUser(ctx, tenantID, userID); err != nil {
		return err
	}
	if err := a.d.Store.RemoveRunRecipient(ctx, tenantID, userID); err != nil {
		return err
	}
	return a.clearOwner(ctx, tenantID, userID)
}

// AddendumCursor is the keyset position of the addendum queue.
type AddendumCursor struct {
	At time.Time
	ID uuid.UUID
}

// AddendumQueue lists the flagged versions awaiting a decision, oldest first, for a Tender Admin. A restricted
// Tender's item is kept only when the batch grant check allows the caller; a failed check omits them. Rows are read
// until the page holds limit kept items or the rows end, so next_cursor is null only at the end of the queue
// (§5.2.3.7.1).
func (a *Authoring) AddendumQueue(ctx context.Context, id identity.Identity, tenderID *uuid.UUID, after AddendumCursor, limit int) ([]authoring.AddendumItem, *AddendumCursor, error) {
	if !id.HasRole(identity.RoleTenderAdmin) {
		return nil, nil, errcode.New(errcode.RoleInsufficient, "")
	}
	var shown []authoring.AddendumItem
	for {
		rows, err := a.d.Store.AddendumQueue(ctx, id.TenantID, tenderID, after.At, after.ID, limit+1)
		if err != nil {
			return nil, nil, err
		}
		allowed := a.viewableRestricted(ctx, id, rows)
		for _, r := range rows {
			if r.Restricted && !allowed[r.TenderID] {
				continue
			}
			if len(shown) == limit {
				last := shown[limit-1]
				return shown, &AddendumCursor{At: last.ReceivedAt, ID: last.VersionID}, nil
			}
			shown = append(shown, r)
		}
		if len(rows) < limit+1 {
			return shown, nil, nil
		}
		last := rows[len(rows)-1]
		after = AddendumCursor{At: last.ReceivedAt, ID: last.VersionID}
	}
}

// viewableRestricted names the restricted Tenders of the rows on which the caller holds a view grant. A failed batch
// check names none.
func (a *Authoring) viewableRestricted(ctx context.Context, id identity.Identity, rows []authoring.AddendumItem) map[uuid.UUID]bool {
	var pairs []port.GrantPair
	seen := map[uuid.UUID]bool{}
	for _, r := range rows {
		if r.Restricted && !seen[r.TenderID] {
			seen[r.TenderID] = true
			pairs = append(pairs, port.GrantPair{TenderID: r.TenderID, UserID: id.UserID})
		}
	}
	allowed := map[uuid.UUID]bool{}
	if len(pairs) == 0 {
		return allowed
	}
	if grants, err := batchCheck(ctx, a.d.Grants, id.TenantID, pairs); err == nil {
		for i, g := range grants {
			if i < len(pairs) && g.Allows(access.LevelView, a.now()) {
				allowed[pairs[i].TenderID] = true
			}
		}
	}
	return allowed
}
