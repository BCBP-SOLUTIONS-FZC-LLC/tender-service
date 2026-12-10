//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/consumer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
)

func TestAuthoringWorkflowHandlers(t *testing.T) {
	e := newReviewEnv(t)
	e.prepared(t)
	e.engine.instanceLive = []string{"Eng/Prep"}
	handlers := consumer.Merge(consumer.AuthoringWorkflowHandlers(e.svc), map[string][]consumer.Handler{"WorkflowInstanceForceRouted": {consumer.Acknowledge()}})
	require.Len(t, handlers["WorkflowInstanceForceRouted"], 2, "merged handlers keep module order")
	tx := postgres.NewTransactor(tenantPool(t, postgres.RoleApp))
	run := func(eventType string, data map[string]any) []string {
		raw, err := json.Marshal(data)
		require.NoError(t, err)
		ev := consumer.Event{Type: eventType, TenantID: e.id.TenantID, Data: raw}
		h := handlers[eventType][0]
		var prepared any
		if h.Prepare != nil {
			prepared, err = h.Prepare(context.Background(), ev)
			require.NoError(t, err)
		}
		var keys []string
		require.NoError(t, tx.RunInTx(e.ctx, func(ctx context.Context) error {
			keys, err = h.Apply(ctx, ev, prepared)
			return err
		}))
		return keys
	}

	run("WorkflowInstanceForceRouted", map[string]any{"business_key": e.stage.String(), "subject_id": e.tender.String(),
		"workflow_instance_id": e.instance.String(), "direction": "forward"})
	d, err := e.reads.Deliverable(e.ctx, e.id, e.tender, e.deliverable)
	require.NoError(t, err)
	assert.Equal(t, authoring.DeliverableInReview, d.State, "direction forward changes nothing (§6.2.3.11)")

	run("WorkflowInstanceForceRouted", map[string]any{"business_key": e.stage.String(), "subject_id": e.tender.String(),
		"workflow_instance_id": e.instance.String(), "direction": "back"})
	d, err = e.reads.Deliverable(e.ctx, e.id, e.tender, e.deliverable)
	require.NoError(t, err)
	assert.Equal(t, authoring.DeliverableInPreparation, d.State, "direction back aligns from the live instance")

	user := uuid.New()
	keys := run("WorkflowTaskReassigned", map[string]any{"business_key": e.stage.String(), "subject_id": e.tender.String(),
		"node_key": "Eng/Prep", "old_user_id": user.String()})
	assert.Equal(t, []string{svcauth.StepHolderKey(e.id.TenantID, e.deliverable, user)}, keys,
		"a reassigned task drops the cached step holder (§6.2.3.11)")
	assert.Empty(t, run("WorkflowTaskSuperseded", map[string]any{"business_key": e.stage.String(), "subject_id": e.tender.String(),
		"node_key": "Other/Node", "assignee_user_ids": []string{user.String()}}), "an unknown node key is skipped")
}
