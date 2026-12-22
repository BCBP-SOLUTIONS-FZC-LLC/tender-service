//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// record records an outcome with the given service and key, reading the Section's current record version first.
// authoringTwoPersonStore answers one outcome insert as the database's two-person rule does, as when another outcome
// of the same person lands after the check.
type authoringTwoPersonStore struct {
	portauth.Store
	refused *atomic.Bool
}

func (s authoringTwoPersonStore) InsertOutcome(ctx context.Context, o authoring.ReviewOutcome) (authoring.ReviewOutcome, error) {
	if s.refused.CompareAndSwap(false, true) {
		return o, authoring.ErrTwoPersonRule
	}
	return s.Store.InsertOutcome(ctx, o)
}

// The approve here is not the last one, so no step is completed before the refusal.
func TestReviewOutcomeRefusedByTheTwoPersonRuleKeepsNoKey(t *testing.T) {
	e := newReviewEnv(t)
	scope, _, version, _ := e.twoReviewed(t)
	deps := e.deps
	refused := &atomic.Bool{}
	deps.Store = authoringTwoPersonStore{Store: deps.Store, refused: refused}
	svc := svcauth.New(deps)

	_, _, err := e.record(t, svc, e.reviewer, "two-person", scope, version, authoring.TierReview, true)

	assert.Equal(t, "TWO_PERSON_RULE_VIOLATION", codeName(t, err))
	require.True(t, refused.Load())
	_, replayed, err := e.record(t, svc, e.reviewer, "two-person", scope, version, authoring.TierReview, true)
	require.NoError(t, err, "the refused request left no key behind")
	assert.False(t, replayed)
}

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

// leaveOptional makes the method Section an optional one that was never submitted.
func leaveOptional(t *testing.T, deliverable uuid.UUID, tiers string) {
	t.Helper()
	authoringExec(t, `UPDATE section SET mandatory = false, state = 'drafting', tier_reached = 0, tiers = $2
		WHERE deliverable_id = $1 AND skeleton_entry_key = 'method'`, deliverable, tiers)
}

func TestRecordOutcome_OptionalSectionNobodySubmitted_DoesNotHoldTheReviewBack(t *testing.T) {
	e := newReviewEnv(t)
	scope, _, scopeVersion, _ := e.twoReviewed(t)
	leaveOptional(t, e.deliverable, "{1,2}")

	res, _, err := e.record(t, e.svc, e.reviewer, "scope-approve", scope, scopeVersion, authoring.TierReview, true)

	require.NoError(t, err)
	assert.Equal(t, svcauth.StepCompleted, res.StepAction, "the review step is complete (§2.9.3)")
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
	read := newArmedFaults(t)
	svcRead := e.failing(read)
	err := failNamedCall(t, read, "Objects.Get", func() error {
		_, _, err := e.record(t, svcRead, e.reviewer, uuid.NewString(), scope, version, authoring.TierReview, true)
		return err
	})
	assert.Equal(t, "OBJECT_STORE_UNAVAILABLE", codeName(t, err))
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

// authoringOutcomeSteps wraps the engine's step actions: it counts the deferrals and keeps their reasons, fails the
// instance read-back when viewErr is set, and runs beforeDefer ahead of each deferral.
type authoringOutcomeSteps struct {
	portlc.StepActions
	mu          sync.Mutex
	reasons     []string
	viewErr     error
	beforeDefer func()
	// deferErr answers a deferral that never reaches the engine.
	deferErr error
}

func (s *authoringOutcomeSteps) DeferTask(ctx context.Context, caller identity.Identity, task portlc.Task, reason, key string) error {
	if s.deferErr != nil {
		return s.deferErr
	}
	if s.beforeDefer != nil {
		s.beforeDefer()
	}
	err := s.StepActions.DeferTask(ctx, caller, task, reason, key)
	s.mu.Lock()
	s.reasons = append(s.reasons, reason)
	s.mu.Unlock()
	return err
}

func (s *authoringOutcomeSteps) InstanceView(ctx context.Context, caller identity.Identity, instanceID uuid.UUID) (portlc.InstanceView, error) {
	s.mu.Lock()
	err := s.viewErr
	s.mu.Unlock()
	if err != nil {
		return portlc.InstanceView{}, err
	}
	return s.StepActions.InstanceView(ctx, caller, instanceID)
}

func (s *authoringOutcomeSteps) setViewErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.viewErr = err
}

func (s *authoringOutcomeSteps) deferrals() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.reasons...)
}

// authoringOutcomeGate is the Tender gate of the environment over a grant source of the test's own.
func authoringOutcomeGate(t *testing.T, e *reviewEnv, grants *mocks.MockGrants) svclc.Gate {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	depts := mocks.NewMockSystemDepartments(gomock.NewController(t))
	depts.EXPECT().Resolve(gomock.Any(), e.id.TenantID).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
	store := pglc.NewStore(pool)
	return svclc.NewGate(svclc.NewTenders(svclc.NewAccess(depts, grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(), e.writes, openCrypto{}))
}

func authoringOutcomeCount(t *testing.T, section uuid.UUID) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM review_outcome WHERE section_id = $1`, section).Scan(&n))
	return n
}

func authoringOutcomeRecordVersion(t *testing.T, section uuid.UUID) int64 {
	t.Helper()
	rv := int64(1)
	err := admin(t).QueryRow(context.Background(), `SELECT record_version FROM section WHERE id = $1`, section).Scan(&rv)
	if err != nil {
		rv = 1
	}
	return rv
}

func TestRecordOutcome_Refused_AnswersTheProblemAndWritesNothing(t *testing.T) {
	type sections struct{ scope, method, scopeVersion, methodVersion uuid.UUID }
	type request struct {
		caller           identity.Identity
		section, version uuid.UUID
		tier             authoring.Tier
		approve          bool
		more             []svcauth.ReturnedSection
	}
	grantOf := func(t *testing.T, e *reviewEnv, d *svcauth.Deps, caller identity.Identity, level access.Level) {
		authoringExec(t, `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
		grants := mocks.NewMockGrants(gomock.NewController(t))
		grants.EXPECT().Check(gomock.Any(), e.id.TenantID, e.tender, caller.UserID, true).Return(access.Grant{Level: level}, nil)
		d.Tenders = authoringOutcomeGate(t, e, grants)
	}
	cases := []struct {
		name    string
		status  int
		code    string
		arrange func(t *testing.T, e *reviewEnv, d *svcauth.Deps, s sections) request
	}{
		{"a section that is not in any Tender", http.StatusNotFound, "SECTION_NOT_FOUND", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps, s sections) request {
			return request{e.reviewer, uuid.New(), s.scopeVersion, authoring.TierReview, false, nil}
		}},
		{"a section of another tenant", http.StatusNotFound, "SECTION_NOT_FOUND", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps, s sections) request {
			return request{e.reviewer, newReviewEnv(t).section(t, "scope"), s.scopeVersion, authoring.TierReview, false, nil}
		}},
		{"a tier 2 return with a view grant on a restricted Tender", http.StatusForbidden, "GRANT_LEVEL_INSUFFICIENT", func(t *testing.T, e *reviewEnv, d *svcauth.Deps, s sections) request {
			grantOf(t, e, d, e.reviewer, access.LevelView)
			return request{e.reviewer, s.scope, s.scopeVersion, authoring.TierReview, false, nil}
		}},
		{"a tier 3 return with an edit grant on a restricted Tender", http.StatusForbidden, "GRANT_LEVEL_INSUFFICIENT", func(t *testing.T, e *reviewEnv, d *svcauth.Deps, s sections) request {
			grantOf(t, e, d, e.approver, access.LevelEdit)
			return request{e.approver, s.scope, s.scopeVersion, authoring.TierApprove, false, nil}
		}},
		{"a tier 3 return by a caller below Approver in the owning department", http.StatusForbidden, "ROLE_INSUFFICIENT", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps, s sections) request {
			return request{e.reviewer, s.scope, s.scopeVersion, authoring.TierApprove, false, nil}
		}},
		{"a closed Tender", http.StatusConflict, "TENDER_CLOSED", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps, s sections) request {
			authoringExec(t, `UPDATE tender SET state = 'withdrawn' WHERE id = $1`, e.tender)
			return request{e.reviewer, s.scope, s.scopeVersion, authoring.TierReview, false, nil}
		}},
		{"a Tender on hold", http.StatusConflict, "TENDER_ON_HOLD", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps, s sections) request {
			authoringExec(t, `UPDATE tender SET state = 'on_hold' WHERE id = $1`, e.tender)
			return request{e.reviewer, s.scope, s.scopeVersion, authoring.TierReview, false, nil}
		}},
		{"a section that is not in review", http.StatusConflict, "SECTION_STATE_CONFLICT", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps, s sections) request {
			authoringExec(t, `UPDATE section SET state = 'drafting' WHERE id = $1`, s.scope)
			return request{e.reviewer, s.scope, s.scopeVersion, authoring.TierReview, false, nil}
		}},
		{"a section whose tier reached is not the tier below", http.StatusConflict, "SECTION_STATE_CONFLICT", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps, s sections) request {
			authoringExec(t, `UPDATE section SET tier_reached = 0 WHERE id = $1`, s.scope)
			return request{e.reviewer, s.scope, s.scopeVersion, authoring.TierReview, false, nil}
		}},
		{"an additional section that is not in review", http.StatusConflict, "SECTION_STATE_CONFLICT", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps, s sections) request {
			authoringExec(t, `UPDATE section SET state = 'drafting' WHERE id = $1`, s.method)
			return request{e.reviewer, s.scope, s.scopeVersion, authoring.TierReview, false,
				[]svcauth.ReturnedSection{{SectionID: s.method, ContentVersionID: s.methodVersion, Comments: []svcauth.CommentInput{{Body: "And the method."}}}}}
		}},
		{"an approve of a content version that already has one at the tier", http.StatusConflict, "OUTCOME_ALREADY_RECORDED", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps, s sections) request {
			_, _, err := e.record(t, e.svc, e.reviewer, "first-approve", s.scope, s.scopeVersion, authoring.TierReview, true)
			require.NoError(t, err)
			authoringExec(t, `UPDATE section SET state = 'in_review', tier_reached = 1 WHERE id = $1`, s.scope)
			return request{e.reviewer, s.scope, s.scopeVersion, authoring.TierReview, true, nil}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newApproveNodeEnv(t)
			scope, method, scopeVersion, methodVersion := e.twoReviewed(t)
			d := e.deps
			req := tc.arrange(t, e, &d, sections{scope, method, scopeVersion, methodVersion})
			before := tenantRows(t, e.id.TenantID)
			in := svcauth.OutcomeInput{
				Tier: req.tier, Approve: req.approve, ContentVersionID: req.version, SectionRecordVersion: authoringOutcomeRecordVersion(t, req.section),
				AdditionalReturns: req.more,
			}
			if !req.approve {
				in.Comments = []svcauth.CommentInput{{Body: "Add the programme."}}
			}

			_, _, err := svcauth.New(d).RecordOutcome(e.ctx, req.caller, &write.Key{Value: "refused-" + uuid.NewString(), Fingerprint: "refused"}, e.tender, req.section, in)

			got, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, tc.code, got.Code.Name())
			assert.Equal(t, tc.status, got.Code.Status())
			assert.Equal(t, before, tenantRows(t, e.id.TenantID), "a refusal writes nothing")
		})
	}
}

func TestRecordOutcome_ReturnWithALongFirstCommentLine_CutsTheDeferralReasonToFiveHundredRunes(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"501 characters are cut to 500", strings.Repeat("a", 501), strings.Repeat("a", 500)},
		{"500 characters are kept whole", strings.Repeat("a", 500), strings.Repeat("a", 500)},
		{"multi-byte characters count as runes", strings.Repeat("é", 600), strings.Repeat("é", 500)},
		{"only the text before the first newline is the reason", "Short reason.\n" + strings.Repeat("a", 600), "Short reason."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newReviewEnv(t)
			scope, version := e.prepared(t)
			e.engine.afterDefer = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
			steps := &authoringOutcomeSteps{StepActions: e.engine}
			d := e.deps
			d.Steps = steps

			_, _, err := svcauth.New(d).RecordOutcome(e.ctx, e.reviewer, &write.Key{Value: "reason", Fingerprint: "reason"}, e.tender, scope, svcauth.OutcomeInput{
				Tier: authoring.TierReview, ContentVersionID: version, SectionRecordVersion: authoringOutcomeRecordVersion(t, scope),
				Comments: []svcauth.CommentInput{{Body: tc.body}},
			})

			require.NoError(t, err)
			assert.Equal(t, []string{tc.want}, steps.deferrals())
		})
	}
}

func TestRecordOutcome_RestrictedTenderWhoseBatchGrantCheckFails_NamesNoRecipients(t *testing.T) {
	cases := []struct {
		name  string
		batch func(other uuid.UUID) ([]access.Grant, error)
		want  func(other uuid.UUID) []map[string]string
	}{
		{"the check fails", func(uuid.UUID) ([]access.Grant, error) { return nil, errors.New("grant service unavailable") },
			func(uuid.UUID) []map[string]string { return []map[string]string{} }},
		{"the check confirms the holder", func(uuid.UUID) ([]access.Grant, error) { return []access.Grant{{Level: access.LevelView}}, nil },
			func(other uuid.UUID) []map[string]string {
				return []map[string]string{{"kind": "user", "id": other.String()}}
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newReviewEnv(t)
			scope, version := e.prepared(t)
			other := uuid.New()
			e.engine.steps = append(e.engine.steps, e.step("Eng/Prep", other))
			e.engine.afterDefer = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
			authoringExec(t, `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
			grants := mocks.NewMockGrants(gomock.NewController(t))
			grants.EXPECT().Check(gomock.Any(), e.id.TenantID, e.tender, e.reviewer.UserID, true).Return(access.Grant{Level: access.LevelEdit}, nil).AnyTimes()
			batch, err := tc.batch(other)
			grants.EXPECT().BatchCheck(gomock.Any(), e.id.TenantID, gomock.Any()).Return(batch, err).Times(1)
			d := e.deps
			d.Tenders, d.Grants = authoringOutcomeGate(t, e, grants), grants

			_, _, rerr := svcauth.New(d).RecordOutcome(e.ctx, e.reviewer, &write.Key{Value: "recipients", Fingerprint: "recipients"}, e.tender, scope, svcauth.OutcomeInput{
				Tier: authoring.TierReview, ContentVersionID: version, SectionRecordVersion: authoringOutcomeRecordVersion(t, scope),
				Comments: []svcauth.CommentInput{{Body: "Add the programme."}},
			})

			require.NoError(t, rerr, "a failed grant check does not fail the review")
			var raw string
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT (payload::jsonb -> 'data' -> 'recipients')::text FROM outbox_events
				WHERE ordering_key = $1 AND event_type = $2 ORDER BY ordering_seq DESC LIMIT 1`, e.tender.String(), authoring.EventSectionReturned).Scan(&raw))
			var got []map[string]string
			require.NoError(t, json.Unmarshal([]byte(raw), &got))
			assert.Equal(t, tc.want(other), got, "a restricted Tender names no department and only the holders the grant check confirmed (§6.2.3.1 rules 2 and 4)")
		})
	}
}

func TestRecordOutcome_TwoCallersReturnTheSameSection_OneRecordsAndTheOtherRecordsAnUnappliedDeferral(t *testing.T) {
	e := newReviewEnv(t)
	scope, version := e.prepared(t)
	second := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: e.reviewer.Departments}
	e.engine.steps = append(e.engine.steps, e.step("Eng/Review", second.UserID))
	e.engine.afterDefer = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
	rv := authoringOutcomeRecordVersion(t, scope)

	// Each request waits before its deferral until both have passed their checks, so both go on to the locks.
	arrived := make(chan struct{}, 2)
	release := make(chan struct{})
	var once sync.Once
	open := func() { once.Do(func() { close(release) }) }
	defer open()
	steps := &authoringOutcomeSteps{StepActions: e.engine, beforeDefer: func() {
		arrived <- struct{}{}
		select {
		case <-release:
		case <-time.After(30 * time.Second):
		}
	}}
	d := e.deps
	d.Steps = steps
	svc := svcauth.New(d)

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, caller := range []identity.Identity{e.reviewer, second} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, errs[i] = svc.RecordOutcome(e.ctx, caller, &write.Key{Value: fmt.Sprintf("race-%d", i), Fingerprint: "race"}, e.tender, scope, svcauth.OutcomeInput{
				Tier: authoring.TierReview, ContentVersionID: version, SectionRecordVersion: rv, Comments: []svcauth.CommentInput{{Body: fmt.Sprintf("Return %d.", i)}},
			})
		}()
	}
	for range 2 {
		select {
		case <-arrived:
		case <-time.After(30 * time.Second):
			open()
			wg.Wait()
			require.FailNow(t, "a request never reached its deferral")
		}
	}
	open()
	wg.Wait()

	var failed []error
	for _, err := range errs {
		if err != nil {
			failed = append(failed, err)
		}
	}
	require.Len(t, failed, 1, "exactly one of the two returns is recorded: %v / %v", errs[0], errs[1])
	got, ok := errcode.As(failed[0])
	require.True(t, ok, "%v", failed[0])
	assert.Equal(t, "INTERNAL_ERROR", got.Code.Name(), "the engine deferred the loser's task and its transaction then refused (§7.3.1 rule 11)")
	assert.Equal(t, http.StatusInternalServerError, got.Code.Status())
	assert.Equal(t, 1, authoringForceCount(t, `SELECT count(*) FROM terminal_failure WHERE tenant_id = $1 AND operation = 'step_deferral_unapplied'
		AND subject_id = $2`, e.id.TenantID, e.deliverable), "the loser's unapplied deferral is recorded")
	assert.Equal(t, 1, authoringOutcomeCount(t, scope), "one outcome row for the section")
	assert.Len(t, steps.deferrals(), 2, "both requests were past their checks before either took the lock")
}

func TestRecordOutcome_ReturnRetriedAfterTheLeaseExpiredWithTheDeferralDone_DefersOnceAndRecordsOnce(t *testing.T) {
	e := newReviewEnv(t)
	scope, version := e.prepared(t)
	prepare := e.step("Eng/Prep", e.preparator.UserID)
	e.engine.afterDefer = []portlc.Step{prepare}
	steps := &authoringOutcomeSteps{StepActions: e.engine}
	d := e.deps
	d.Steps = steps
	svc := svcauth.New(d)
	key := &write.Key{Value: "retry-key", Fingerprint: "retry"}
	in := svcauth.OutcomeInput{
		Tier: authoring.TierReview, ContentVersionID: version, SectionRecordVersion: authoringOutcomeRecordVersion(t, scope),
		Comments: []svcauth.CommentInput{{Body: "Add the programme."}},
	}

	// The engine defers the task, then the read-back of the instance fails and the request leaves its key claimed.
	steps.setViewErr(errors.New("engine read-back failed"))
	_, _, err := svc.RecordOutcome(e.ctx, e.reviewer, key, e.tender, scope, in)
	assert.Equal(t, "WORKFLOW_ENGINE_UNAVAILABLE", codeName(t, err))
	require.Len(t, steps.deferrals(), 1)
	require.Zero(t, authoringOutcomeCount(t, scope))

	// The engine no longer lists the deferred task when the lease has passed.
	steps.setViewErr(nil)
	e.engine.steps = []portlc.Step{prepare}
	authoringExec(t, `UPDATE idempotency_key SET lease_until = to_timestamp(0) WHERE tenant_id = $1 AND idempotency_key = 'retry-key'`, e.id.TenantID)

	res, _, err := svc.RecordOutcome(e.ctx, e.reviewer, key, e.tender, scope, in)

	require.NoError(t, err)
	assert.Equal(t, svcauth.StepDeferred, res.StepAction)
	assert.Len(t, steps.deferrals(), 1, "the retry only checks the alignment and does not defer again (§7.3.9 step 16)")
	assert.Equal(t, 1, authoringOutcomeCount(t, scope), "the outcome is recorded once")
}

func TestRecordOutcome_ReturnRetriedAfterTheDeferralNeverReachedTheEngine_DefersAndRecords(t *testing.T) {
	e := newReviewEnv(t)
	scope, version := e.prepared(t)
	prepare := e.step("Eng/Prep", e.preparator.UserID)
	e.engine.afterDefer = []portlc.Step{prepare}
	steps := &authoringOutcomeSteps{StepActions: e.engine, deferErr: &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}}
	d := e.deps
	d.Steps = steps
	svc := svcauth.New(d)
	key := &write.Key{Value: "unsent-key", Fingerprint: "unsent"}
	in := svcauth.OutcomeInput{
		Tier: authoring.TierReview, ContentVersionID: version, SectionRecordVersion: authoringOutcomeRecordVersion(t, scope),
		Comments: []svcauth.CommentInput{{Body: "Add the programme."}},
	}
	_, _, err := svc.RecordOutcome(e.ctx, e.reviewer, key, e.tender, scope, in)
	require.Equal(t, "WORKFLOW_ENGINE_UNAVAILABLE", codeName(t, err))
	steps.deferErr = nil
	authoringExec(t, `UPDATE idempotency_key SET lease_until = to_timestamp(0) WHERE tenant_id = $1 AND idempotency_key = 'unsent-key'`, e.id.TenantID)

	res, _, err := svc.RecordOutcome(e.ctx, e.reviewer, key, e.tender, scope, in)

	require.NoError(t, err, "a task still open and held by the caller is deferred again (§7.3.1 rule 9)")
	assert.Equal(t, svcauth.StepDeferred, res.StepAction)
	assert.Len(t, steps.deferrals(), 1)
	assert.Equal(t, 1, authoringOutcomeCount(t, scope))
}

func TestRecordOutcome_ReturnThatNamesASectionTwice_IsRefusedBeforeTheEngine(t *testing.T) {
	e := newReviewEnv(t)
	scope, version := e.prepared(t)
	steps := &authoringOutcomeSteps{StepActions: e.engine}
	d := e.deps
	d.Steps = steps
	comments := []svcauth.CommentInput{{Body: "Add the programme."}}

	_, _, err := svcauth.New(d).RecordOutcome(e.ctx, e.reviewer, &write.Key{Value: "twice", Fingerprint: "twice"}, e.tender, scope, svcauth.OutcomeInput{
		Tier: authoring.TierReview, ContentVersionID: version, SectionRecordVersion: authoringOutcomeRecordVersion(t, scope), Comments: comments,
		AdditionalReturns: []svcauth.ReturnedSection{{SectionID: scope, ContentVersionID: version, Comments: comments}},
	})

	assert.Equal(t, "VALIDATION_FAILED", codeName(t, err))
	refusal, ok := errcode.As(err)
	require.True(t, ok)
	require.Len(t, refusal.Fields, 1)
	assert.Equal(t, "additional_returns", refusal.Fields[0].Field)
	assert.Empty(t, steps.deferrals(), "the engine takes no step back")
}

func TestRecordOutcome_LastApproveRetriedAfterTheLeaseExpiredWithTheTaskCompleted_TakesOverAndRecordsTheMove(t *testing.T) {
	e := newReviewEnv(t)
	scope, method, scopeVersion, methodVersion := e.twoReviewed(t)
	review := e.engine.steps[0]
	_, _, err := e.record(t, e.svc, e.reviewer, "method-approve", method, methodVersion, authoring.TierReview, true)
	require.NoError(t, err)

	// The engine completes the review task, then the read-back fails and the request leaves its key claimed.
	e.engine.taskErr = errors.New("engine read-back failed")
	_, _, err = e.record(t, e.svc, e.reviewer, "last-key", scope, scopeVersion, authoring.TierReview, true)
	assert.Equal(t, "WORKFLOW_ENGINE_UNAVAILABLE", codeName(t, err))
	require.Equal(t, e.reviewer.UserID, e.engine.completed[review.ID])

	// The engine lists no open task when the lease has passed.
	e.engine.taskErr = nil
	e.engine.steps = nil
	authoringExec(t, `UPDATE idempotency_key SET lease_until = to_timestamp(0) WHERE tenant_id = $1 AND idempotency_key = 'last-key'`, e.id.TenantID)

	res, _, err := e.record(t, e.svc, e.reviewer, "last-key", scope, scopeVersion, authoring.TierReview, true)

	require.NoError(t, err)
	assert.Equal(t, svcauth.StepCompleted, res.StepAction)
	assert.Equal(t, authoring.DeliverableApproved, res.DeliverableState, "the takeover records the Deliverable's move")
	assert.Equal(t, 1, authoringOutcomeCount(t, scope), "the outcome is recorded once")
}

func TestRecordOutcome_TransactionRefusesAfterTheEngineAccepted_RecordsTheFailureAndAnswers500(t *testing.T) {
	cases := []struct {
		name      string
		operation string
		arrange   func(t *testing.T, e *reviewEnv) (section uuid.UUID, call func(svc *svcauth.Authoring) error)
	}{
		{"a return whose Section changed after the deferral", svcauth.OpStepDeferralUnapplied,
			func(t *testing.T, e *reviewEnv) (uuid.UUID, func(*svcauth.Authoring) error) {
				scope, version := e.prepared(t)
				e.engine.afterDefer = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
				return scope, func(svc *svcauth.Authoring) error {
					_, _, err := e.record(t, svc, e.reviewer, "return", scope, version, authoring.TierReview, false)
					return err
				}
			}},
		{"the approve that completes the review whose Section changed after the completion", svcauth.OpStepCompletionUnapplied,
			func(t *testing.T, e *reviewEnv) (uuid.UUID, func(*svcauth.Authoring) error) {
				scope, method, scopeVersion, methodVersion := e.twoReviewed(t)
				_, _, err := e.record(t, e.svc, e.reviewer, "method-approve", method, methodVersion, authoring.TierReview, true)
				require.NoError(t, err)
				return scope, func(svc *svcauth.Authoring) error {
					_, _, err := e.record(t, svc, e.reviewer, "scope-approve", scope, scopeVersion, authoring.TierReview, true)
					return err
				}
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newReviewEnv(t)
			section, call := tc.arrange(t, e)
			deps := e.deps
			deps.Tenders = &lockHook{TenderAccess: e.deps.Tenders, before: func() {
				authoringExec(t, `UPDATE section SET title = title || '.' WHERE id = $1`, section)
			}}

			err := call(svcauth.New(deps))

			require.Error(t, err)
			assert.Equal(t, "INTERNAL_ERROR", codeName(t, err), "the engine's step is done and the transaction refused, so the request fails and is not a conflict")
			assert.Equal(t, 1, authoringForceCount(t, `SELECT count(*) FROM terminal_failure WHERE tenant_id = $1 AND operation = $2 AND subject_id = $3`,
				e.id.TenantID, tc.operation, e.deliverable), "the unapplied step is recorded for the retry")
			assert.Zero(t, authoringOutcomeCount(t, section), "no outcome is recorded")
		})
	}
}

func TestRecordOutcome_StaleSectionRecordVersion_AnswersConflictBeforeTheEngineMovesTheStep(t *testing.T) {
	cases := []struct {
		name    string
		approve bool
	}{
		{"a return", false},
		{"an approve", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newReviewEnv(t)
			scope, version := e.prepared(t)
			e.engine.afterDefer = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
			steps := &authoringOutcomeSteps{StepActions: e.engine}
			deps := e.deps
			deps.Steps = steps
			rv := authoringOutcomeRecordVersion(t, scope)
			in := svcauth.OutcomeInput{Tier: authoring.TierReview, Approve: tc.approve, ContentVersionID: version, SectionRecordVersion: rv + 1}
			if !tc.approve {
				in.Comments = []svcauth.CommentInput{{Body: "Add the programme."}}
			}

			_, _, err := svcauth.New(deps).RecordOutcome(e.ctx, e.reviewer, &write.Key{Value: "stale", Fingerprint: "stale"}, e.tender, scope, in)

			got, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", got.Code.Name())
			assert.Equal(t, rv, got.Extensions["current_record_version"], "the problem names the current version")
			assert.Empty(t, steps.deferrals(), "a refused request never moves the step")
			assert.Zero(t, authoringOutcomeCount(t, scope))
			assert.Zero(t, authoringForceCount(t, `SELECT count(*) FROM terminal_failure WHERE tenant_id = $1`, e.id.TenantID), "no unapplied step is recorded")
		})
	}
}

// authoringOutcomeReads fails or empties reads of the Reads port: the nth read of a Stage's instance answers
// instanceAnswer, and a read of a Section named in sectionErr fails with its error.
type authoringOutcomeReads struct {
	portauth.ReadStore
	mu             sync.Mutex
	instanceReads  int
	instanceNth    int
	instanceAnswer func() (*uuid.UUID, error)
	sectionErr     map[uuid.UUID]error
}

func (r *authoringOutcomeReads) StageInstance(ctx context.Context, tenantID, stageID uuid.UUID) (*uuid.UUID, error) {
	r.mu.Lock()
	r.instanceReads++
	answer := r.instanceAnswer != nil && r.instanceReads == r.instanceNth
	r.mu.Unlock()
	if answer {
		return r.instanceAnswer()
	}
	return r.ReadStore.StageInstance(ctx, tenantID, stageID)
}

func (r *authoringOutcomeReads) Section(ctx context.Context, tenantID, tenderID, sectionID uuid.UUID) (authoring.Section, error) {
	if err := r.sectionErr[sectionID]; err != nil {
		return authoring.Section{}, err
	}
	return r.ReadStore.Section(ctx, tenantID, tenderID, sectionID)
}

func TestRecordOutcome_StageInstanceReadAtTheReturn_AnswersTheErrorOfTheRead(t *testing.T) {
	dbDown := errors.New("stage instance read failed")
	cases := []struct {
		name   string
		answer func() (*uuid.UUID, error)
		code   string
		plain  error
	}{
		{"a read that fails in the database", func() (*uuid.UUID, error) { return nil, dbDown }, "", dbDown},
		{"a Stage that has no instance any more", func() (*uuid.UUID, error) { return nil, nil }, "NOT_STEP_HOLDER", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newReviewEnv(t)
			scope, version := e.prepared(t)
			steps := &authoringOutcomeSteps{StepActions: e.engine}
			deps := e.deps
			deps.Steps = steps
			// The first read is the step listing of the checks; the second is the return's own.
			deps.Reads = &authoringOutcomeReads{ReadStore: e.deps.Reads, instanceNth: 2, instanceAnswer: tc.answer}

			_, _, err := e.record(t, svcauth.New(deps), e.reviewer, "return", scope, version, authoring.TierReview, false)

			if tc.plain != nil {
				assert.Equal(t, tc.plain, err, "the read error passes through unwrapped, so it answers the shared 500")
			} else {
				assert.Equal(t, tc.code, codeName(t, err))
			}
			assert.Empty(t, steps.deferrals(), "no engine call was made")
			assert.Zero(t, authoringOutcomeCount(t, scope))
		})
	}
}

func TestRecordOutcome_ReadOfAFurtherSectionFails_AnswersTheErrorOfTheRead(t *testing.T) {
	dbDown := errors.New("section read failed")
	e := newReviewEnv(t)
	scope, method, scopeVersion, methodVersion := e.twoReviewed(t)
	e.engine.afterDefer = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
	deps := e.deps
	deps.Reads = &authoringOutcomeReads{ReadStore: e.deps.Reads, sectionErr: map[uuid.UUID]error{method: dbDown}}
	more := svcauth.ReturnedSection{SectionID: method, ContentVersionID: methodVersion, Comments: []svcauth.CommentInput{{Body: "And the method."}}}

	_, _, err := e.record(t, svcauth.New(deps), e.reviewer, "return", scope, scopeVersion, authoring.TierReview, false, more)

	assert.Equal(t, dbDown, err, "a failed read is no missing Section, so it answers the shared 500")
	assert.Zero(t, authoringOutcomeCount(t, scope))
	assert.Zero(t, authoringOutcomeCount(t, method))
}

func TestRecordOutcome_CompletingApproveBeforeAnApproveNode_RenderCountsAgainstTheRenderLimiter(t *testing.T) {
	cases := []struct {
		name    string
		count   int64
		refused bool
	}{
		{"a render within the limit", 1, false},
		{"a render over the limit", 2, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newReviewEnv(t)
			_, err := admin(t).Exec(context.Background(), `UPDATE deliverable SET approve_node_key = 'Eng/Approve' WHERE id = $1`, e.deliverable)
			require.NoError(t, err)
			_, err = admin(t).Exec(context.Background(), `UPDATE section SET tiers = '{1,2,3}' WHERE deliverable_id = $1 AND skeleton_entry_key = 'scope'`, e.deliverable)
			require.NoError(t, err)
			scope, version := e.prepared(t)
			e.engine.afterComplete = []portlc.Step{e.step("Eng/Approve", e.approver.UserID)}
			counter := &authoringRenderCounter{n: tc.count}
			e.svc = svcauth.New(authoringRenderDeps(e, counter))
			engineBefore := e.engine.state()

			res, _, err := e.outcome(e.reviewer, "approve", scope, version, authoring.TierReview, true)

			wantCounts := 2
			if tc.refused {
				wantCounts = 1
			}
			assert.Equal(t, wantCounts, counter.counted("render"), "a render within the limit counts the user and the tenant; one over it stops at the user")
			if !tc.refused {
				require.NoError(t, err)
				assert.NotNil(t, res.ArtifactID)
				return
			}
			assert.Equal(t, "RATE_LIMITED", codeName(t, err))
			assert.Equal(t, engineBefore, e.engine.state(), "the step is not completed")
			assert.Equal(t, "in_review", authoringDeliverableState(t, e))
		})
	}
}
