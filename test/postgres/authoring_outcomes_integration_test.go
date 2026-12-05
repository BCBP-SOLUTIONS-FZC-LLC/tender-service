//go:build integration

package postgres_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// record records an outcome with the given service and key, reading the Section's current record version first.
func (e *reviewEnv) record(t *testing.T, svc *svcauth.Authoring, id identity.Identity, key string, section, version uuid.UUID, tier authoring.Tier, approve bool,
	more ...svcauth.ReturnedSection,
) (svcauth.OutcomeResult, bool, error) {
	t.Helper()
	s, err := e.reads.Section(e.ctx, e.id, e.tender, section)
	require.NoError(t, err)
	in := svcauth.OutcomeInput{Tier: tier, Approve: approve, ContentVersionID: version, SectionRecordVersion: s.RecordVersion, AdditionalReturns: more}
	if !approve {
		in.Comments = []svcauth.CommentInput{{Body: "Add the programme."}}
	}
	return svc.RecordOutcome(e.ctx, id, &write.Key{Value: key, Fingerprint: key[:min(len(key), 6)]}, e.tender, section, in)
}

// twoReviewed makes both Sections declare the review tier and submits them, leaving the Deliverable In review.
func (e *reviewEnv) twoReviewed(t *testing.T) (scope, method, scopeVersion, methodVersion uuid.UUID) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `UPDATE section SET tiers = '{1,2}' WHERE deliverable_id = $1 AND skeleton_entry_key = 'method'`, e.deliverable)
	require.NoError(t, err)
	scope, scopeVersion = e.prepared(t)
	method = e.section(t, "method")
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT current_content_version_id FROM section WHERE id = $1`, method).Scan(&methodVersion))
	return scope, method, scopeVersion, methodVersion
}

func TestApprovalsFailWholeOnAnyDependencyFailure(t *testing.T) {
	e := newReviewEnv(t)
	scope, method, scopeVersion, methodVersion := e.twoReviewed(t)
	f := newArmedFaults(t)
	svc := e.failing(f)

	// An approve while another Section still waits for review records the outcome and moves no task.
	failed := sweepInSubtest(t, "pending", f, e.id.TenantID, func(attempt int) error {
		_, _, err := e.record(t, svc, e.reviewer, fmt.Sprintf("pending-%d", attempt), scope, scopeVersion, authoring.TierReview, true)
		return err
	})
	for _, call := range []string{"Reads.TwoPersonRule", "Store.HasApprove", "Reads.EarlierActors", "Store.PendingReview", "Store.LockSection", "Store.InsertOutcome",
		"Store.MoveSection", "Evidence.Append", "Outbox.Enqueue"} {
		assert.Contains(t, failed, call)
	}
	s, err := e.reads.Section(e.ctx, e.id, e.tender, scope)
	require.NoError(t, err)
	assert.Equal(t, authoring.SectionApproved, s.State)

	// The last approve completes the review step and moves the Deliverable.
	var res svcauth.OutcomeResult
	failed = e.failEveryStepCall(t, f, "last", func(attempt int) error {
		var err error
		res, _, err = e.record(t, svc, e.reviewer, fmt.Sprintf("last-%d", attempt), method, methodVersion, authoring.TierReview, true)
		return err
	})
	for _, call := range []string{"Steps.CompleteTask", "Steps.Task", "Store.LockDeliverable", "Store.MoveDeliverable"} {
		assert.Contains(t, failed, call)
	}
	assert.Equal(t, authoring.DeliverableApproved, res.DeliverableState)
	assert.Equal(t, svcauth.StepCompleted, res.StepAction)

	// A repeat of the key answers from the stored outcome, re-reading the Section and the Deliverable.
	fr := newArmedFaults(t)
	svcR := e.failing(fr)
	var replayed bool
	failed = sweepInSubtest(t, "replay", fr, e.id.TenantID, func(int) error {
		var err error
		_, replayed, err = e.record(t, svcR, e.reviewer, fmt.Sprintf("last-%d", len(failed)+1), method, methodVersion, authoring.TierReview, true)
		return err
	})
	assert.True(t, replayed)
}

func TestReturnsFailWholeOnAnyDependencyFailure(t *testing.T) {
	e := newReviewEnv(t)
	scope, method, scopeVersion, methodVersion := e.twoReviewed(t)
	e.engine.afterDefer = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
	f := newArmedFaults(t)
	// A Section that cannot be read is answered as not found, which is checked on its own below.
	f.spare("Reads.Section")
	svc := e.failing(f)

	var res svcauth.OutcomeResult
	failed := e.failEveryStepCall(t, f, "return", func(attempt int) error {
		var err error
		res, _, err = e.record(t, svc, e.reviewer, fmt.Sprintf("return-%d", attempt), scope, scopeVersion, authoring.TierReview, false,
			svcauth.ReturnedSection{SectionID: method, ContentVersionID: methodVersion, Comments: []svcauth.CommentInput{{Body: "And the method."}}})
		return err
	})
	for _, call := range []string{"Steps.DeferTask", "Store.InsertOutcome", "Store.InsertComment", "Store.MoveSection", "Store.MoveDeliverable", "Crypto.Encrypt"} {
		assert.Contains(t, failed, call)
	}
	assert.Equal(t, svcauth.StepDeferred, res.StepAction)
	assert.Len(t, res.Outcomes, 2, "each returned Section has its outcome")
	assert.Equal(t, authoring.DeliverableInPreparation, res.DeliverableState)
}

func TestApproveNodeOutcomesFailWholeOnAnyDependencyFailure(t *testing.T) {
	e := newApproveNodeEnv(t)
	scope, version := e.prepared(t)
	e.engine.afterComplete = []portlc.Step{e.step("Eng/Approve", e.approver.UserID)}
	f := newArmedFaults(t)
	svc := e.failing(f)

	// The last review approve renders the artifact before the step completes and records it with the move.
	var res svcauth.OutcomeResult
	failed := e.failEveryStepCall(t, f, "review", func(attempt int) error {
		var err error
		res, _, err = e.record(t, svc, e.reviewer, fmt.Sprintf("review-%d", attempt), scope, version, authoring.TierReview, true)
		return err
	})
	for _, call := range []string{"Artifacts.Render", "Artifacts.Record", "Objects.Get", "Steps.CompleteTask"} {
		assert.Contains(t, failed, call)
	}
	require.NotNil(t, res.ArtifactID)
	assert.Equal(t, authoring.DeliverableAwaitingApproval, res.DeliverableState)

	// A return at the approve tier voids the rendered artifact and goes back to the review node.
	e.engine.afterDefer = []portlc.Step{e.step("Eng/Review", e.reviewer.UserID)}
	back := e.failEveryStepCall(t, f, "return", func(attempt int) error {
		_, _, err := e.record(t, svc, e.approver, fmt.Sprintf("return-%d", attempt), scope, version, authoring.TierApprove, false)
		return err
	})
	assert.Contains(t, back, "Artifacts.Void")
	var state string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM artifact WHERE id = $1`, *res.ArtifactID).Scan(&state))
	assert.Equal(t, "voided", state)
}

func TestOutcomeRefusalsWriteNothing(t *testing.T) {
	e := newReviewEnv(t)
	scope, method, scopeVersion, methodVersion := e.twoReviewed(t)
	tenant := e.id.TenantID
	before := tenantRows(t, tenant)
	record := func(id identity.Identity, section, version uuid.UUID, tier authoring.Tier, approve bool, more ...svcauth.ReturnedSection) string {
		_, _, err := e.record(t, e.svc, id, "refusal-"+uuid.NewString(), section, version, tier, approve, more...)
		return codeName(t, err)
	}

	assert.Equal(t, "TIER_THREE_APPROVE_NOT_ALLOWED", codeName(t, func() error {
		_, _, err := e.svc.RecordOutcome(e.ctx, e.approver, &write.Key{Value: "t3", Fingerprint: "t3"}, e.tender, scope,
			svcauth.OutcomeInput{Tier: authoring.TierApprove, Approve: true, ContentVersionID: scopeVersion})
		return err
	}()), "an approve at tier 3 is the approval route's")
	assert.Equal(t, "RETURN_COMMENT_REQUIRED", codeName(t, func() error {
		_, _, err := e.svc.RecordOutcome(e.ctx, e.reviewer, &write.Key{Value: "nc", Fingerprint: "nc"}, e.tender, scope,
			svcauth.OutcomeInput{Tier: authoring.TierReview, ContentVersionID: scopeVersion})
		return err
	}()), "a return has a comment")
	assert.Equal(t, "RETURN_COMMENT_REQUIRED", record(e.reviewer, scope, scopeVersion, authoring.TierReview, false,
		svcauth.ReturnedSection{SectionID: method, ContentVersionID: methodVersion}), "and so has each further Section returned with it")

	otherVersion := uuid.New()
	assert.Equal(t, "CONTENT_VERSION_NOT_CURRENT", record(e.reviewer, scope, otherVersion, authoring.TierReview, true), "an outcome names the current version (§7.3.9 step 6)")
	assert.Equal(t, "SECTION_NOT_FOUND", record(e.reviewer, scope, scopeVersion, authoring.TierReview, false,
		svcauth.ReturnedSection{SectionID: uuid.New(), ContentVersionID: methodVersion, Comments: []svcauth.CommentInput{{Body: "x"}}}), "a further Section of the Deliverable")
	assert.Equal(t, "TIER_NOT_DECLARED", record(e.approver, scope, scopeVersion, authoring.TierApprove, false), "the Section declares no tier 3")
	assert.Equal(t, before, tenantRows(t, tenant), "no refusal wrote a row")
}

func TestOutcomeOfADeliverableNotInReviewIsRefused(t *testing.T) {
	e := newReviewEnv(t)
	scope := e.section(t, "scope")
	got, _, err := e.submitDraft(t, scope, "Scope, with liquidated damages.", "s1")
	require.NoError(t, err)
	e.engine.steps = append(e.engine.steps, e.step("Eng/Review", e.reviewer.UserID))
	before := tenantRows(t, e.id.TenantID)
	_, _, err = e.record(t, e.svc, e.reviewer, "early", scope, got.Version.ID, authoring.TierReview, true)
	assert.Equal(t, "SECTION_STATE_CONFLICT", codeName(t, err), "the Deliverable is still In preparation (§7.3.9 step 3)")
	assert.Equal(t, before, tenantRows(t, e.id.TenantID))
}

func TestReplayedOutcomeAnswersTheArtifact(t *testing.T) {
	e := newApproveNodeEnv(t)
	scope, version := e.prepared(t)
	e.engine.afterComplete = []portlc.Step{e.step("Eng/Approve", e.approver.UserID)}

	first, replayed, err := e.record(t, e.svc, e.reviewer, "approve-artifact", scope, version, authoring.TierReview, true)
	require.NoError(t, err)
	require.False(t, replayed)
	require.NotNil(t, first.ArtifactID, "the review that reaches Awaiting approval renders an artifact (§5.2.3.2.9)")

	again, replayed, err := e.record(t, e.svc, e.reviewer, "approve-artifact", scope, version, authoring.TierReview, true)
	require.NoError(t, err)
	require.True(t, replayed)
	assert.Equal(t, first.ArtifactID, again.ArtifactID, "a replay answers as the first request did (§10.3 rule 4)")
}

func TestReplayedOutcomeAnswersTheFirstAnswer(t *testing.T) {
	ids := func(res svcauth.OutcomeResult) (outcomes, sections []uuid.UUID) {
		for _, o := range res.Outcomes {
			outcomes = append(outcomes, o.ID)
		}
		for _, s := range res.Sections {
			sections = append(sections, s.ID)
		}
		return outcomes, sections
	}
	replays := func(e *reviewEnv, name, key string, section, version uuid.UUID, approve bool, more ...svcauth.ReturnedSection) {
		first, replayed, err := e.record(t, e.svc, e.reviewer, key, section, version, authoring.TierReview, approve, more...)
		require.NoError(t, err, name)
		require.False(t, replayed, name)
		again, replayed, err := e.record(t, e.svc, e.reviewer, key, section, version, authoring.TierReview, approve, more...)
		require.NoError(t, err, name)
		require.True(t, replayed, name)
		firstOutcomes, firstSections := ids(first)
		againOutcomes, againSections := ids(again)
		assert.NotEmpty(t, firstOutcomes, name)
		assert.Equal(t, firstOutcomes, againOutcomes, name)
		assert.Equal(t, firstSections, againSections, name)
		assert.Equal(t, first.StepAction, again.StepAction, name)
		assert.Equal(t, first.DeliverableState, again.DeliverableState, name)
	}

	e := newReviewEnv(t)
	scope, method, scopeVersion, methodVersion := e.twoReviewed(t)
	replays(e, "an approve with another Section pending", "plain-approve", scope, scopeVersion, true)
	replays(e, "the approve that completes the review step", "completing-approve", method, methodVersion, true)

	r := newReviewEnv(t)
	scope, method, scopeVersion, methodVersion = r.twoReviewed(t)
	r.engine.afterDefer = []portlc.Step{r.step("Eng/Prep", r.preparator.UserID)}
	replays(r, "a return of two Sections", "return-two", scope, scopeVersion, false,
		svcauth.ReturnedSection{SectionID: method, ContentVersionID: methodVersion, Comments: []svcauth.CommentInput{{Body: "And the method."}}})
}

func TestLastApproveRacingAnotherApproveCompletesTheReview(t *testing.T) {
	e := newReviewEnv(t)
	scope, method, scopeVersion, methodVersion := e.twoReviewed(t)
	raced := false
	deps := e.deps
	deps.Tenders = &lockHook{TenderAccess: e.deps.Tenders, before: func() {
		raced = true
		_, _, err := e.record(t, e.svc, e.reviewer, "method-approve", method, methodVersion, authoring.TierReview, true)
		require.NoError(t, err)
	}}

	res, _, err := e.record(t, svcauth.New(deps), e.reviewer, "scope-approve", scope, scopeVersion, authoring.TierReview, true)
	require.NoError(t, err)
	require.True(t, raced, "the other approve committed between the first request's count and its lock")
	assert.Equal(t, svcauth.StepCompleted, res.StepAction, "the request that approves the last Section completes the review step (§7.3.9 step 8)")
	assert.Equal(t, authoring.DeliverableApproved, res.DeliverableState)
	var state string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM deliverable WHERE id = $1`, e.deliverable).Scan(&state))
	assert.Equal(t, "approved", state)
}

func TestReturnChecksTheRecordVersionOfTheNamedSection(t *testing.T) {
	tests := []struct {
		name string
		// version is the record version sent for the named Section, given the Sections' real versions.
		version func(named, other int64) int64
		want    string
	}{
		{"the named Section's version returns both", func(named, _ int64) int64 { return named }, ""},
		{"another Section's version is stale for the named Section", func(_, other int64) int64 { return other }, "OPTIMISTIC_LOCK_CONFLICT"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newReviewEnv(t)
			scope, method, scopeVersion, methodVersion := e.twoReviewed(t)
			e.engine.afterDefer = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
			for range 2 {
				_, err := admin(t).Exec(context.Background(), `UPDATE section SET updated_at = now() WHERE id = $1`, scope)
				require.NoError(t, err)
			}
			named, err := e.reads.Section(e.ctx, e.id, e.tender, method)
			require.NoError(t, err)
			other, err := e.reads.Section(e.ctx, e.id, e.tender, scope)
			require.NoError(t, err)
			require.Greater(t, named.Position, other.Position)
			require.NotEqual(t, named.RecordVersion, other.RecordVersion)

			_, _, err = e.svc.RecordOutcome(e.ctx, e.reviewer, &write.Key{Value: "return", Fingerprint: "return"}, e.tender, method, svcauth.OutcomeInput{
				Tier: authoring.TierReview, ContentVersionID: methodVersion, SectionRecordVersion: tt.version(named.RecordVersion, other.RecordVersion),
				Comments:          []svcauth.CommentInput{{Body: "Add the programme."}},
				AdditionalReturns: []svcauth.ReturnedSection{{SectionID: scope, ContentVersionID: scopeVersion, Comments: []svcauth.CommentInput{{Body: "And the scope."}}}},
			})
			if tt.want == "" {
				require.NoError(t, err)
				return
			}
			assert.Equal(t, tt.want, codeName(t, err))
		})
	}
}
