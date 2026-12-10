//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRecordConditionalAwardKeepsTheTenderSubmittedAndCallsNoEngine(t *testing.T) {
	e := newRespEnv(t, "active", "submitted")
	award := insertStage(t, e.id.TenantID, e.tender, "post_bid_award", true)
	var instance uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT workflow_instance_id FROM stage WHERE id = $1`, award).Scan(&instance))
	e.engine.live[instance] = []string{"AwaitAward"}
	stageBefore := respStageState(t, award)

	in := respAward(true)
	in.AwardKind = new("conditional_award")
	got, _, err := e.record("conditional", in)
	require.NoError(t, err)
	assert.Equal(t, "submitted", tenderState(t, e.tender), "a conditional award leaves the Tender Submitted (§7.4.18 step 8)")
	assert.Equal(t, stageBefore, respStageState(t, award), "the post_bid_award Stage keeps its state")
	assert.Empty(t, e.engine.calls, "step 12 completes no receive task")
	require.NotNil(t, got.WorkflowCompletion)
	assert.Equal(t, "none", *got.WorkflowCompletion)
	assert.NotContains(t, outboxTypes(t, e.tender.String()), "TenderWon")
	var outcomes int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM tender_outcome WHERE tender_id = $1`, e.tender).Scan(&outcomes))
	assert.Zero(t, outcomes, "no outcome record is written")

	later, _, err := e.record("unconditional", respAward(true))
	require.NoError(t, err, "a later award is a new response, not a correction")
	assert.Nil(t, later.SupersedesID)
	assert.Equal(t, "won", tenderState(t, e.tender), "the later unconditional award moves the Tender to Won")
	assert.Equal(t, "awarded", respStageState(t, award))
	assert.Equal(t, "completed", *later.WorkflowCompletion)
	require.Len(t, e.engine.calls, 1)
	assert.Equal(t, "AwaitAward", e.engine.calls[0].node)
}
