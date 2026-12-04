package sealing

import (
	"context"
	"errors"
	"slices"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

const opDecisionStep = "decision_step_completion"

// RetryStep is a later attempt at the step completion of a sealed decision, run with the decider's identity (§7.4.9
// step 8). It answers true when the step is confirmed completed.
func (s *Decisions) RetryStep(ctx context.Context, who identity.Identity, decisionID uuid.UUID) (bool, error) {
	d, err := s.d.Store.Decision(ctx, who.TenantID, decisionID)
	if err != nil {
		return false, err
	}
	return s.completeStep(ctx, who, d), nil
}

// completeStep is the inline attempt of §7.4.9 steps 1 to 7: it completes the sealed decision's workflow step with
// the decider's identity and records the confirmed completion. It answers true only when the step is confirmed
// completed. Any other end leaves the decision sealed for the next attempt, or records a terminal failure.
func (s *Decisions) completeStep(ctx context.Context, who identity.Identity, d sealing.Decision) bool {
	resultKey, ok := sealing.StepResultKey(d.Kind)
	if !ok || d.State != sealing.DecisionSealed || d.StageID == nil || d.StepKey == nil || d.StepCompletedAt != nil {
		return false
	}
	stage, err := s.d.Tenders.Stage(ctx, d.TenantID, d.TenderID, *d.StageID)
	if err != nil || stage.InstanceID == nil {
		return false
	}
	open, err := s.d.Engine.OpenSteps(ctx, who, stage.InstanceID, nil)
	if err != nil {
		return false
	}
	i := slices.IndexFunc(open, func(o portlc.Step) bool { return o.NodeKey == *d.StepKey })
	if i < 0 {
		return s.stepGone(ctx, who, d)
	}
	step := open[i]
	if !s.rememberTask(ctx, d, step.ID) {
		return false
	}
	task := portlc.Task{ID: step.ID, RecordVersion: step.RecordVersion}
	if err := s.d.Steps.CompleteTask(ctx, who, task, map[string]any{resultKey: d.Outcome}, "decision-step-"+d.ID.String()); err != nil {
		return s.stepRefused(ctx, who, d, task, err)
	}
	back, err := s.d.Steps.Task(ctx, who, step.ID)
	if err != nil || !back.CompletedBy(d.AccountableID) {
		return false
	}
	return s.stepDone(ctx, d)
}

// rememberTask stores the open task's id on the decision before the completion, so a later attempt that finds the step
// no longer open can read the task (§7.4.9 step 6).
func (s *Decisions) rememberTask(ctx context.Context, d sealing.Decision, task uuid.UUID) bool {
	if d.StepTaskID != nil {
		return true
	}
	err := s.d.Tx.RunInTenantTx(ctx, d.TenantID, func(ctx context.Context) error {
		return s.d.Store.SetStepTask(ctx, d.TenantID, d.ID, task)
	})
	return err == nil
}

// stepGone handles a step that is no longer open: a stored task the decider completed completes the step, any other
// end is the terminal failure (§7.4.9 step 6).
func (s *Decisions) stepGone(ctx context.Context, who identity.Identity, d sealing.Decision) bool {
	if d.StepTaskID != nil {
		if back, err := s.d.Steps.Task(ctx, who, *d.StepTaskID); err == nil && back.CompletedBy(d.AccountableID) {
			return s.stepDone(ctx, d)
		}
	}
	return s.stepFailed(ctx, d, "INVALID_TASK_STATE")
}

// stepDone records the confirmed completion of the decision's step.
func (s *Decisions) stepDone(ctx context.Context, d sealing.Decision) bool {
	err := s.d.Tx.RunInTenantTx(ctx, d.TenantID, func(ctx context.Context) error {
		return s.d.Store.SetStepCompleted(ctx, d.TenantID, d.ID, s.now())
	})
	return err == nil
}

// stepRefused handles the engine's refusal of a completion: a task the decider already completed completes the step,
// a task moved by someone else or gone ends the retries, any other answer leaves the decision for the next attempt
// (§7.4.9 steps 6 and 7).
func (s *Decisions) stepRefused(ctx context.Context, who identity.Identity, d sealing.Decision, task portlc.Task, err error) bool {
	var e *portlc.EngineError
	if !errors.As(err, &e) {
		return false
	}
	switch e.Code {
	case "INVALID_TASK_STATE", "TASK_NOT_FOUND", "NOT_ASSIGNEE":
		back, err := s.d.Steps.Task(ctx, who, task.ID)
		if err == nil && back.CompletedBy(d.AccountableID) {
			return s.stepDone(ctx, d)
		}
		if e.Code != "NOT_ASSIGNEE" || (err == nil && back.Status == "COMPLETED") {
			return s.stepFailed(ctx, d, e.Code)
		}
	}
	return false
}

// stepFailed writes the terminal-failure record that stops the retries of the decision's step completion.
func (s *Decisions) stepFailed(ctx context.Context, d sealing.Decision, code string) bool {
	tenderID, decisionID := d.TenderID, d.ID
	_ = s.d.Tx.RunInTenantTx(ctx, d.TenantID, func(ctx context.Context) error {
		return s.d.Failures.Record(ctx, portlc.TerminalFailure{
			ID: s.newID(), TenantID: d.TenantID, TenderID: &tenderID, Operation: opDecisionStep, SubjectID: &decisionID,
			Inputs:   map[string]any{"decision_id": d.ID, "kind": string(d.Kind), "step_key": *d.StepKey, "accountable_user_id": d.AccountableID},
			Attempts: 1, ErrorCode: code, At: s.now(),
		})
	})
	return false
}
