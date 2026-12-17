//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

// failingStages builds the Stages hooks of an environment on dependencies that fail at the armed call.
func (e *reviewEnv) failingStages(f *armedFaults) *svcauth.Stages {
	c := f.ctrl
	return svcauth.NewStages(
		faulty[portauth.Store](f, "Store", authoringmocks.NewMockStore(c), portauth.Store(e.store)),
		faulty[portlc.TenderAccess](f, "Tenders", lifecyclemocks.NewMockTenderAccess(c), svclc.NewGate(e.tenders)),
		faulty[port.EvidenceLog](f, "Evidence", mocks.NewMockEvidenceLog(c), e.deps.Evidence),
		faulty[port.Outbox](f, "Outbox", mocks.NewMockOutbox(c), e.deps.Outbox),
	).WithArtifacts(faulty[portauth.Artifacts](f, "Artifacts", authoringmocks.NewMockArtifacts(c), e.deps.Artifacts))
}

func TestStageEndFailsWholeOnAnyDependencyFailure(t *testing.T) {
	e := newReviewEnv(t)
	scope, _ := e.prepared(t)
	f := newArmedFaults(t)
	stages := e.failingStages(f)
	end := portauth.StageEnd{
		TenantID: e.id.TenantID, TenderID: e.tender, StageID: e.stage, Cause: "The Stage was cancelled.",
		Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: e.id.UserID}, TraceID: "stage-end",
	}

	failed := sweepInSubtest(t, "end", f, e.id.TenantID, func(int) error {
		return e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error { return stages.Ended(ctx, end) })
	})
	for _, call := range []string{"Store.LockOpenDeliverablesOfStage", "Store.LockSections", "Store.MoveSection", "Store.DeleteDrafts", "Store.MoveDeliverable",
		"Artifacts.Void", "Evidence.Append", "Outbox.Enqueue", "Tenders.DepartmentsChanged"} {
		assert.Contains(t, failed, call)
	}
	d, err := e.reads.Deliverable(e.ctx, e.id, e.tender, e.deliverable)
	require.NoError(t, err)
	assert.Equal(t, authoring.DeliverableAbandoned, d.State, "the Deliverables of an ended Stage are abandoned")
	s, err := e.reads.Section(e.ctx, e.id, e.tender, scope)
	require.NoError(t, err)
	assert.Equal(t, authoring.SectionAbandoned, s.State)

	before := tenantRows(t, e.id.TenantID)
	require.NoError(t, e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error { return stages.Ended(ctx, end) }))
	assert.Equal(t, before, tenantRows(t, e.id.TenantID), "a Stage with no open Deliverable changes nothing")
}

func TestTenderClosureEndsStartingRunsWholeOrNotAtAll(t *testing.T) {
	e := newAutomationEnv(t, nil)
	e.gen.startErr = errcode.Wrap(errcode.LlmUnavailable, "", errors.New("timeout"))
	run, _, err := e.start(e.preparator, "starting")
	require.NoError(t, err)
	require.Equal(t, authoring.RunStarting, run.State())
	tender, err := svclc.NewGate(e.tenders).Load(e.ctx, e.id, e.tender, 0, false)
	require.NoError(t, err)
	f := newArmedFaults(t)
	stages := e.failingStages(f)

	failed := sweepInSubtest(t, "closure", f, e.id.TenantID, func(int) error {
		return e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error { return stages.OnTenderClosed(ctx, tender) })
	})
	assert.Contains(t, failed, "Store.EndStartingRuns")
	assert.Contains(t, failed, "Evidence.Append")
	ended, err := e.store.Run(e.ctx, e.id.TenantID, run.ID)
	require.NoError(t, err)
	assert.Equal(t, authoring.EndCancelled, *ended.EndReason)
}

// roundFixture gives the review environment's Tender an earlier bid preparation Stage holding two Approved
// Deliverables, offer and annex; offer has an Approved Section and a Drafting one.
func roundFixture(t *testing.T, e *reviewEnv) (stage, offer, annex, approved, drafting uuid.UUID) {
	t.Helper()
	ctx, tenant := context.Background(), e.id.TenantID
	stage = insertStage(t, tenant, e.tender, "bid_preparation", false)
	offer, annex, approved, drafting = uuid.New(), uuid.New(), uuid.New(), uuid.New()
	version, draftVersion := uuid.New(), uuid.New()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title, profile_version, eligibility,
			owning_department_id, prepare_node_key, review_node_key) VALUES
			($1, $3, $4, $5, 'offer', 'Offer', 'v7', 'generatable', $6, 'Old/Prep', 'Old/Review'),
			($2, $3, $4, $5, 'annex', 'Annex', 'v7', 'generatable', $6, 'Old/Prep', 'Old/Review')`,
			[]any{offer, annex, tenant, e.tender, stage, engDept}},
		{`INSERT INTO section (id, tenant_id, deliverable_id, tender_id, position, title, skeleton_entry_key, section_type, tiers)
			VALUES ($1, $3, $4, $5, 1, 'Scope', 'scope', 'descriptive', '{1,2}'),
			       ($2, $3, $4, $5, 2, 'Method', 'method', 'descriptive', '{1,2}')`,
			[]any{approved, drafting, tenant, offer, e.tender}},
		{`INSERT INTO content_version (id, tenant_id, section_id, version_no, object_key, content_hash, author_subject_id)
			VALUES ($1, $2, $3, 1, 'k', 'h', $4), ($5, $2, $6, 1, 'k2', 'h2', $4)`,
			[]any{version, tenant, approved, e.id.UserID, draftVersion, drafting}},
		{`UPDATE section SET state = 'drafting', tier_reached = 1, current_content_version_id = $2 WHERE id = $1`, []any{approved, version}},
		{`UPDATE section SET state = 'in_review' WHERE id = $1`, []any{approved}},
		{`UPDATE section SET state = 'approved', tier_reached = 2 WHERE id = $1`, []any{approved}},
		{`UPDATE section SET state = 'drafting', tier_reached = 1, current_content_version_id = $2 WHERE id = $1`, []any{drafting, draftVersion}},
		{`UPDATE deliverable SET state = 'approved' WHERE id IN ($1, $2)`, []any{offer, annex}},
	} {
		_, err := admin(t).Exec(ctx, q.sql, q.args...)
		require.NoError(t, err, q.sql)
	}
	return stage, offer, annex, approved, drafting
}

func TestStageStartOfARevisedOfferStartsANewRoundOfTheReopenedDeliverables(t *testing.T) {
	e := newReviewEnv(t)
	old, offer, annex, approved, drafting := roundFixture(t, e)
	stage := insertStage(t, e.id.TenantID, e.tender, "bid_preparation", false)
	owner := uuid.New()
	_, err := admin(t).Exec(context.Background(), `UPDATE deliverable SET owner_user_id = $2, due_at = clock_timestamp() WHERE id = $1`, offer, owner)
	require.NoError(t, err)
	before := outboxTypes(t, e.tender.String())
	prep, review := "New/Prep", "New/Review"
	start := portauth.StageStart{
		TenantID: e.id.TenantID, TenderID: e.tender, StageID: stage, ProfileVersion: "v7",
		Set: authoring.Set{Deliverables: []authoring.Plan{
			{Key: "offer", Title: "Offer", Owning: engDept, Nodes: authoring.PlanNodes{Prepare: &prep, Review: &review}},
			{Key: "annex", Title: "Annex", Owning: engDept, Nodes: authoring.PlanNodes{Prepare: &prep, Review: &review}},
			{Key: "fresh", Title: "Fresh", Owning: engDept, Nodes: authoring.PlanNodes{Prepare: &prep}},
		}},
		Reopen: []portauth.Reopened{{DeliverableID: offer, Key: "offer"}},
		Actor:  evidence.Actor{Kind: evidence.ActorPerson, SubjectID: e.id.UserID}, TraceID: "revised-offer",
	}
	stages := svcauth.NewStages(e.store, svclc.NewGate(e.tenders), e.deps.Evidence, e.deps.Outbox)

	require.NoError(t, e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error { return stages.Created(ctx, start) }))

	var state, stageOf, prepKey, reviewKey string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text, stage_id::text, prepare_node_key, review_node_key
		FROM deliverable WHERE id = $1`, offer).Scan(&state, &stageOf, &prepKey, &reviewKey))
	assert.Equal(t, "in_preparation", state, "a reopened Deliverable returns to In preparation (§7.3.30 step 4)")
	assert.Equal(t, stage.String(), stageOf, "it takes the new Stage")
	assert.Equal(t, []string{prep, review}, []string{prepKey, reviewKey}, "and the node keys of the workflow the new Stage runs")
	var keeps, noDue bool
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT owner_user_id = $2, due_at IS NULL FROM deliverable WHERE id = $1`, offer, owner).
		Scan(&keeps, &noDue))
	assert.True(t, keeps, "the owner stays for the new round")
	assert.True(t, noDue, "the due date of the round that ended is cleared")
	sectionState := func(id uuid.UUID) (string, int) {
		var s string
		var tier int
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text, tier_reached FROM section WHERE id = $1`, id).Scan(&s, &tier))
		return s, tier
	}
	s, tier := sectionState(approved)
	assert.Equal(t, "drafting", s, "an Approved Section returns to Drafting (§7.3.30 step 5)")
	assert.Equal(t, 0, tier)
	s, tier = sectionState(drafting)
	assert.Equal(t, "drafting", s, "another Section keeps its state")
	assert.Equal(t, 1, tier)
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text, stage_id::text FROM deliverable WHERE id = $1`, annex).Scan(&state, &stageOf))
	assert.Equal(t, []string{"approved", old.String()}, []string{state, stageOf}, "a Deliverable not named stays Approved in its Stage (§7.3.30 step 8)")
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM deliverable WHERE stage_id = $1`, stage).Scan(&n))
	assert.Equal(t, 1, n, "the set's other Deliverables are not created (§7.1.22 step 7)")
	var cause string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload->>'cause' FROM evidence_log
		WHERE chain_key = $1 AND entry_type = 'DeliverableMoved' ORDER BY seq DESC LIMIT 1`, e.tender).Scan(&cause))
	assert.Equal(t, authoring.CauseNewRound, cause, "DeliverableMoved names the new round (§7.3.30 step 7)")
	assert.Equal(t, []string{authoring.EventDeliverableChanged}, outboxTypes(t, e.tender.String())[len(before):],
		"one TenderDeliverableChanged and no TenderDepartmentsChanged (§7.3.30 steps 7 and 9)")
}
