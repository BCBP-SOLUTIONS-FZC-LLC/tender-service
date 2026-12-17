package consumer

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
)

// workflowEvent is the part of a Workflow Engine event the handlers read. business_key is the Stage id and
// subject_id the Tender id; actor_user_id is absent on an event the engine raised itself.
type workflowEvent struct {
	BusinessKey     string      `json:"business_key"`
	SubjectID       string      `json:"subject_id"`
	InstanceID      uuid.UUID   `json:"workflow_instance_id"`
	AssigneeUserIDs []uuid.UUID `json:"assignee_user_ids"`
	OldUserID       *uuid.UUID  `json:"old_user_id"`
	NewUserID       *uuid.UUID  `json:"new_user_id"`
}

// connectorEvent is the part of a WorkflowTaskCompleted event of a connector step that the Submission record reads
// (§6.2.4.7). The engine leaves mapped_outputs out of an event above 200 KB.
type connectorEvent struct {
	workflowEvent
	TaskID        uuid.UUID       `json:"task_id"`
	NodeKey       string          `json:"node_key"`
	ConnectorType string          `json:"connector_type"`
	MappedOutputs json.RawMessage `json:"mapped_outputs"`
	CompletedBy   *uuid.UUID      `json:"completed_by_user_id"`
}

// connectorPrepared is what a connector step's handler carries from its read before the transaction to the transaction.
type connectorPrepared struct {
	step     svcseal.ConnectorStep
	prepared *svcseal.PreparedConnector
}

// ConnectorHandlers record what a connector send step sent (§6.2.4.7, §7.4.17). An event with no connector type, or an
// unmapped node, is left alone.
func ConnectorHandlers(c *svcseal.ConnectorIntake) map[string][]Handler {
	return map[string][]Handler{"WorkflowTaskCompleted": {{
		Prepare: func(ctx context.Context, ev Event) (any, error) {
			in, err := Decode[connectorEvent](ev)
			if err != nil || ev.TenantID == uuid.Nil {
				return nil, ErrPoison
			}
			stageID, tenderID, ok := in.stage()
			if in.ConnectorType == "" || !ok || in.TaskID == uuid.Nil {
				return nil, nil
			}
			step := svcseal.ConnectorStep{TenantID: ev.TenantID, TenderID: tenderID, StageID: stageID, TaskID: in.TaskID, NodeKey: in.NodeKey,
				ConnectorType: in.ConnectorType, Outputs: in.MappedOutputs, CompletedBy: in.CompletedBy, At: ev.Time}
			p, err := c.Prepare(ctx, step)
			if err != nil || p == nil {
				return nil, err
			}
			return &connectorPrepared{step: step, prepared: p}, nil
		},
		Apply: func(ctx context.Context, _ Event, prepared any) ([]string, error) {
			p, ok := prepared.(*connectorPrepared)
			if !ok || p == nil {
				return nil, nil
			}
			return nil, c.Apply(ctx, p.step, p.prepared)
		},
	}}}
}

// taskTypes are the task events whose named users get their dashboard rebuilt.
var taskTypes = []string{
	"WorkflowTaskCreated", "WorkflowTaskCompleted", "WorkflowTaskSuperseded", "WorkflowTaskReassigned",
	"WorkflowTaskFailed", "WorkflowTaskSlaWarning", "WorkflowTaskSlaBreached",
}

// WorkflowHandlers are the Lifecycle handlers of the wf_workflow queue (§6.2.1.30).
func WorkflowHandlers(s *svclc.WorkflowEvents) map[string][]Handler {
	out := map[string][]Handler{"WorkflowInstanceForceRouted": {Acknowledge()}}
	for _, eventType := range svclc.InstanceTypes() {
		out[eventType] = []Handler{{Apply: func(ctx context.Context, ev Event, _ any) ([]string, error) {
			in, err := decodeWorkflow(ev)
			if err != nil {
				return nil, err
			}
			stageID, tenderID, ok := in.stage()
			if !ok {
				s.Unmatched(ev.Type, in.BusinessKey)
				return nil, nil
			}
			return nil, s.Instance(ctx, svclc.InstanceEvent{
				Type: ev.Type, TenantID: ev.TenantID, TenderID: tenderID, StageID: stageID, InstanceID: in.InstanceID,
				At: ev.Time,
			})
		}}}
	}
	for _, eventType := range taskTypes {
		out[eventType] = []Handler{{Apply: func(_ context.Context, ev Event, _ any) ([]string, error) {
			in, err := decodeWorkflow(ev)
			if err != nil {
				return nil, err
			}
			return dashboardKeys(ev.TenantID, in.users()), nil
		}}}
	}
	return out
}

// GrantCheckHandlers are the after-commit grant checks of the wf_workflow and membership queues: a task reassigned on a
// restricted Tender, and the open tasks of a revoked member (§6.2.1.30, §6.2.1.32).
func GrantCheckHandlers(g *svclc.GrantChecks) (workflow, membership map[string][]Handler) {
	reassigned := Handler{After: func(ctx context.Context, ev Event, _ any) error {
		in, err := Decode[struct {
			workflowEvent
			TaskID uuid.UUID `json:"task_id"`
		}](ev)
		if err != nil || in.NewUserID == nil || ev.TenantID == uuid.Nil {
			return err
		}
		stageID, tenderID, ok := in.stage()
		if !ok {
			return nil
		}
		return g.Reassigned(ctx, ev.TenantID, tenderID, stageID, in.TaskID, *in.NewUserID)
	}}
	revoked := Handler{After: func(ctx context.Context, ev Event, _ any) error {
		in, err := Decode[struct {
			UserID uuid.UUID `json:"user_id"`
		}](ev)
		if err != nil || in.UserID == uuid.Nil || ev.TenantID == uuid.Nil {
			return err
		}
		return g.MembershipRevoked(ctx, ev.TenantID, in.UserID)
	}}
	return map[string][]Handler{"WorkflowTaskReassigned": {reassigned}}, map[string][]Handler{"MembershipRevoked": {revoked}}
}

// MembershipHandlers are the Lifecycle handlers of the membership queue (§6.2.1.31).
func MembershipHandlers() map[string][]Handler {
	return map[string][]Handler{"MembershipRevoked": {{Apply: func(_ context.Context, ev Event, _ any) ([]string, error) {
		in, err := Decode[struct {
			UserID uuid.UUID `json:"user_id"`
		}](ev)
		if err != nil || in.UserID == uuid.Nil || ev.TenantID == uuid.Nil {
			return nil, ErrPoison
		}
		return dashboardKeys(ev.TenantID, []uuid.UUID{in.UserID}), nil
	}}}}
}

// stage reads the Stage and Tender ids; an event about another kind of subject names none.
func (w workflowEvent) stage() (stageID, tenderID uuid.UUID, ok bool) {
	stageID, errStage := uuid.Parse(w.BusinessKey)
	tenderID, errTender := uuid.Parse(w.SubjectID)
	return stageID, tenderID, errStage == nil && errTender == nil
}

// users names the assignees, the old user and the new user of a task event.
func (w workflowEvent) users() []uuid.UUID {
	users := append([]uuid.UUID{}, w.AssigneeUserIDs...)
	for _, u := range []*uuid.UUID{w.OldUserID, w.NewUserID} {
		if u != nil {
			users = append(users, *u)
		}
	}
	return users
}

func decodeWorkflow(ev Event) (workflowEvent, error) {
	if ev.TenantID == uuid.Nil {
		return workflowEvent{}, ErrPoison
	}
	return Decode[workflowEvent](ev)
}

func dashboardKeys(tenantID uuid.UUID, users []uuid.UUID) []string {
	keys := make([]string, 0, len(users))
	for _, u := range users {
		keys = append(keys, svclc.DashboardKey(tenantID, u))
	}
	return keys
}
