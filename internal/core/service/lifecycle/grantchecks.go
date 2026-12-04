package lifecycle

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// Grant-required reasons of the inbound handlers (§6.2.1.14).
const (
	ReasonReassignedWithoutGrant = "reassigned_without_grant"
	ReasonMembershipRevoked      = "membership_revoked"
)

// GrantChecks are the after-commit steps of the inbound handlers that tell the Tender Admin a step's holder cannot open
// it: a reassigned task on a restricted Tender, and the open tasks of a revoked member (§6.2.1.30, §6.2.1.32).
type GrantChecks struct {
	tx     port.Transactor
	store  portlc.Store
	grants port.Grants
	engine portlc.WorkflowEngine
	outbox port.Outbox
	now    func() time.Time
}

func NewGrantChecks(tx port.Transactor, store portlc.Store, grants port.Grants, engine portlc.WorkflowEngine, out port.Outbox) *GrantChecks {
	return &GrantChecks{tx: tx, store: store, grants: grants, engine: engine, outbox: out, now: time.Now}
}

// Reassigned reads the new assignee's grant with the strong read when the Tender is restricted, and with no grant at
// edit level publishes TenderGrantRequired with reason reassigned_without_grant in a transaction of its own.
func (g *GrantChecks) Reassigned(ctx context.Context, tenantID, tenderID, stageID, taskID, userID uuid.UUID) error {
	var t lifecycle.Tender
	if err := g.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		var err error
		t, err = g.store.Get(ctx, tenantID, tenderID)
		return err
	}); err != nil || !t.Restricted {
		return err
	}
	grant, err := g.grants.Check(ctx, tenantID, tenderID, userID, true)
	if err != nil {
		return err
	}
	if grant.Allows(access.LevelEdit, g.now()) {
		return nil
	}
	return g.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		return g.outbox.Enqueue(ctx, grantRequired(tenantID, tenderID, stageID, taskID, userID, ReasonReassignedWithoutGrant))
	})
}

// MembershipRevoked reads the revoked user's open tasks from the engine and publishes TenderGrantRequired with reason
// membership_revoked for each, in a transaction of its own, so the Tender Admin reassigns the steps.
func (g *GrantChecks) MembershipRevoked(ctx context.Context, tenantID, userID uuid.UUID) error {
	steps, err := g.engine.OpenSteps(ctx, identity.Identity{TenantID: tenantID, System: true}, nil, &userID)
	if err != nil || len(steps) == 0 {
		return err
	}
	return g.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		instances := make([]uuid.UUID, 0, len(steps))
		for _, s := range steps {
			instances = append(instances, s.InstanceID)
		}
		stages, err := g.store.StagesOfInstances(ctx, tenantID, instances)
		if err != nil {
			return err
		}
		var events []port.Event
		for _, s := range steps {
			if st, ok := stages[s.InstanceID]; ok {
				events = append(events, grantRequired(tenantID, st.TenderID, st.ID, s.ID, userID, ReasonMembershipRevoked))
			}
		}
		if len(events) == 0 {
			return nil
		}
		return g.outbox.Enqueue(ctx, events...)
	})
}

func grantRequired(tenantID, tenderID, stageID, stepID, userID uuid.UUID, reason string) port.Event {
	return port.Event{
		Type: lifecycle.EventGrantRequired, TenantID: tenantID, OrderingKey: tenderID, Subject: tenderID.String(),
		Payload: map[string]any{"tender_id": tenderID, "stage_id": stageID, "step_id": stepID, "user_id": userID, "reason": reason},
	}
}
