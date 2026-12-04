package consumer

import (
	"context"

	"github.com/google/uuid"

	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
)

// forceRouted is the part of WorkflowInstanceForceRouted the alignment reads.
type forceRouted struct {
	workflowEvent
	Direction   string     `json:"direction"`
	ActorUserID *uuid.UUID `json:"actor_user_id"`
}

// taskEvent names the node of a reassigned or superseded task.
type taskEvent struct {
	workflowEvent
	NodeKey string `json:"node_key"`
}

// AuthoringWorkflowHandlers are the Authoring handlers of the wf_workflow queue (§6.2.3.11). A force-back aligns the
// Stage's Deliverables from the live instance read before the claim; a reassigned or superseded task drops the
// cached step holders of its users.
func AuthoringWorkflowHandlers(s *svcauth.Authoring) map[string][]Handler {
	align := Handler{
		Prepare: func(ctx context.Context, ev Event) (any, error) {
			in, err := Decode[forceRouted](ev)
			if err != nil {
				return nil, err
			}
			if in.Direction != "back" || ev.TenantID == uuid.Nil {
				return nil, nil
			}
			return s.LiveNodes(ctx, ev.TenantID, in.InstanceID)
		},
		Apply: func(ctx context.Context, ev Event, prepared any) ([]string, error) {
			live, ok := prepared.([]string)
			if !ok {
				return nil, nil
			}
			in, err := Decode[forceRouted](ev)
			if err != nil {
				return nil, err
			}
			stageID, tenderID, ok := in.stage()
			if !ok {
				return nil, nil
			}
			actor := uuid.Nil
			if in.ActorUserID != nil {
				actor = *in.ActorUserID
			}
			return nil, s.AlignFromEngine(ctx, ev.TenantID, tenderID, stageID, live, actor)
		},
	}
	drop := Handler{Apply: func(ctx context.Context, ev Event, _ any) ([]string, error) {
		in, err := Decode[taskEvent](ev)
		if err != nil || ev.TenantID == uuid.Nil {
			return nil, ErrPoison
		}
		stageID, _, ok := in.stage()
		if !ok {
			return nil, nil
		}
		users := append([]uuid.UUID{}, in.AssigneeUserIDs...)
		for _, u := range []*uuid.UUID{in.OldUserID, in.NewUserID} {
			if u != nil {
				users = append(users, *u)
			}
		}
		return s.StepHolderKeys(ctx, ev.TenantID, stageID, in.NodeKey, users)
	}}
	return map[string][]Handler{
		"WorkflowInstanceForceRouted": {align},
		"WorkflowTaskReassigned":      {drop},
		"WorkflowTaskSuperseded":      {drop},
	}
}

// Merge joins the handler maps of several modules for one queue, each type's handlers in module order.
func Merge(maps ...map[string][]Handler) map[string][]Handler {
	out := map[string][]Handler{}
	for _, m := range maps {
		for t, hs := range m {
			out[t] = append(out[t], hs...)
		}
	}
	return out
}
