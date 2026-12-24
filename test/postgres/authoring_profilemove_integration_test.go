//go:build integration

package postgres_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	authoringhttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func TestProfileMoveAppliesTheSectionMoves(t *testing.T) {
	e := newReviewEnv(t)
	v8 := strings.Replace(assignmentProfile, `"version":"v7"`, `"version":"v8"`, 1)
	v8 = strings.Replace(v8, `{"entry_key":"method","title":"Method","position":2,"section_type":"procedural","tiers":["prepare"],"mandatory":false,"dependencies":["scope"]}`,
		`{"entry_key":"risk","title":"Risk","position":2,"section_type":"compliance","tiers":["prepare"],"mandatory":true}`, 1)
	prof, err := profile.Parse([]byte(v8))
	require.NoError(t, err)
	e.profiles.EXPECT().Pinned(gomock.Any(), e.id.TenantID, "v8").Return(prof, nil).AnyTimes()

	got, _, err := e.svc.MoveProfile(e.ctx, e.id, &write.Key{Value: "pm", Fingerprint: "p"}, e.tender, e.deliverable, "v8", "New skeleton.", e.recordVersion(t))
	require.NoError(t, err)
	assert.Equal(t, "v8", got.ProfileVersion)
	actions := map[string]string{}
	for _, m := range got.Moves {
		actions[*m.EntryKey] = m.Action
	}
	assert.Equal(t, "abandoned", actions["method"], "an empty Section whose entry is gone is abandoned (§7.3.14 step 6)")
	assert.Equal(t, "added", actions["risk"])
	assert.Equal(t, "kept", actions["scope"])
	assert.Contains(t, entryTypes(t, e.tender), "DeliverableProfileMoved")
	sections, err := e.reads.Sections(e.ctx, e.id, e.tender, e.deliverable, 0, 50)
	require.NoError(t, err)
	assert.Len(t, sections.Items, 3, "the added Section joins after the others")

	_, _, err = e.svc.MoveProfile(e.ctx, e.id, &write.Key{Value: "pm2", Fingerprint: "p2"}, e.tender, e.deliverable, "v7", "back", e.recordVersion(t))
	assert.Equal(t, "PROFILE_VERSION_NOT_NEWER", codeName(t, err))
	same, _, err := e.svc.MoveProfile(e.ctx, e.id, &write.Key{Value: "pm3", Fingerprint: "p3"}, e.tender, e.deliverable, "v8", "same", e.recordVersion(t))
	require.NoError(t, err)
	assert.Equal(t, authoring.DeliverableNotStarted, same.State, "the pinned version answers with no change (§7.3.14 step 2)")
}

// profileOf builds the version of the assignment profile that apply changes, under its own version number.
func profileOf(t *testing.T, version string, apply func(string) string) profile.Profile {
	t.Helper()
	text := strings.Replace(assignmentProfile, `"version":"v7"`, `"version":"`+version+`"`, 1)
	if apply != nil {
		text = apply(text)
	}
	prof, err := profile.Parse([]byte(text))
	require.NoError(t, err)
	return prof
}

func (e *reviewEnv) pin(prof profile.Profile) {
	e.profiles.EXPECT().Pinned(gomock.Any(), e.id.TenantID, prof.Version).Return(prof, nil).AnyTimes()
}

const (
	scopeEntry  = `{"entry_key":"scope","title":"Scope","position":1,"section_type":"descriptive","tiers":["prepare","review"],"mandatory":true}`
	methodEntry = `{"entry_key":"method","title":"Method","position":2,"section_type":"procedural","tiers":["prepare"],"mandatory":false,"dependencies":["scope"]}`
	riskEntry   = `{"entry_key":"risk","title":"Risk","position":2,"section_type":"compliance","tiers":["prepare"],"mandatory":true}`
)

func TestProfileMoveFailsWholeOnAnyDependencyFailure(t *testing.T) {
	e := newReviewEnv(t)
	tenant := e.id.TenantID
	e.pin(profileOf(t, "v8", func(s string) string { return strings.Replace(s, methodEntry, riskEntry, 1) }))
	f, fr := newArmedFaults(t), newArmedFaults(t)
	svc, svcR := e.failing(f), e.failing(fr)
	move := func(svc *svcauth.Authoring, id identity.Identity, key, version string, rv int64) (svcauth.Forced, bool, error) {
		return svc.MoveProfile(e.ctx, id, &write.Key{Value: key, Fingerprint: "move-" + version}, e.tender, e.deliverable, version, "New skeleton.", rv)
	}

	_, _, err := move(e.svc, e.preparator, "role", "v8", e.recordVersion(t))
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err), "the move is a Tender Admin's (§7.3.14 step 1)")
	sweepRefusal(t, "stale", fr, tenant, "OPTIMISTIC_LOCK_CONFLICT", func(attempt int) error {
		_, _, err := move(svcR, e.id, fmt.Sprintf("stale-%d", attempt), "v8", e.recordVersion(t)+7)
		return err
	})

	// A live Automation run holds the Deliverable's Sections.
	run := uuid.New()
	_, err = admin(t).Exec(context.Background(), `INSERT INTO automation_run (id, tenant_id, deliverable_id, started_by_subject_id, starter_tenant_roles,
		starter_departments, plan, residency_mode, principal_id, recipients, auto_release_outline)
		VALUES ($1, $2, $3, $4, '{}', '[]', 'standard', 'standard', $4, '[]', false)`, run, tenant, e.deliverable, e.id.UserID)
	require.NoError(t, err)
	failed := sweepRefusal(t, "live-run", fr, tenant, "PROFILE_MOVE_REFUSED", func(attempt int) error {
		_, _, err := move(svcR, e.id, fmt.Sprintf("live-%d", attempt), "v8", e.recordVersion(t))
		return err
	})
	assert.Contains(t, failed, "Reads.LiveRunID")
	_, err = admin(t).Exec(context.Background(), `DELETE FROM automation_run WHERE id = $1`, run)
	require.NoError(t, err)

	// A version whose skeleton is missing, unreadable or needs a node the Deliverable does not have is refused.
	e.pin(profileOf(t, "v9", func(s string) string { return strings.Replace(s, `"offer_db":{"entries"`, `"other_db":{"entries"`, 1) }))
	e.pin(profileOf(t, "v10", func(s string) string {
		return strings.Replace(s, `"section_type":"descriptive"`, `"section_type":"bogus"`, 1)
	}))
	e.pin(profileOf(t, "v11", func(s string) string {
		return strings.Replace(s, methodEntry, `{"entry_key":"sign","title":"Sign-off","position":2,"section_type":"procedural","tiers":["prepare","approve"],"mandatory":true}`, 1)
	}))
	for version, want := range map[string]string{"v9": "PROFILE_SKELETON_INVALID", "v10": "PROFILE_SKELETON_INVALID", "v11": "PROFILE_MOVE_REFUSED"} {
		_, _, err = move(e.svc, e.id, "refused-"+version, version, e.recordVersion(t))
		assert.Equal(t, want, codeName(t, err), version)
	}
	failed = sweepRefusal(t, "missing-node", fr, tenant, "PROFILE_MOVE_REFUSED", func(attempt int) error {
		_, _, err := move(svcR, e.id, fmt.Sprintf("missing-node-%d", attempt), "v11", e.recordVersion(t))
		return err
	})
	for _, name := range []string{"Profiles.Pinned", "Reads.Sections", "Reads.SectionsWithDraft"} {
		assert.Contains(t, failed, name)
	}

	// The Section moves, the voided artifact and the entry commit together or not at all.
	var moved svcauth.Forced
	var key string
	failed = sweepInSubtest(t, "move", f, tenant, func(attempt int) error {
		key = fmt.Sprintf("move-%d", attempt)
		var err error
		moved, _, err = move(svc, e.id, key, "v8", e.recordVersion(t))
		return err
	})
	for _, name := range []string{"Crypto.Encrypt", "Tenders.Lock", "Store.LockDeliverable", "Store.SetProfileVersion", "Store.LockSections",
		"Store.UpdateSectionFromProfile", "Store.MoveSection", "Store.InsertSection", "Artifacts.Void", "Evidence.Append"} {
		assert.Contains(t, failed, name)
	}
	assert.Equal(t, "v8", moved.ProfileVersion)
	again, replayed, err := move(e.svc, e.id, key, "v8", 1)
	require.NoError(t, err)
	assert.True(t, replayed, "the same key answers with the Deliverable as it is")
	assert.Equal(t, moved.ID, again.ID)
	sweepInSubtest(t, "replay", fr, tenant, func(int) error {
		_, _, err := move(svcR, e.id, key, "v8", 1)
		return err
	})
	_, _, err = e.svc.MoveProfile(e.ctx, e.id, &write.Key{Value: key, Fingerprint: "another body"}, e.tender, e.deliverable, "v8", "x", 1)
	assert.Equal(t, "IDEMPOTENCY_KEY_REUSED", codeName(t, err))
}

func TestProfileMoveOfAReviewedDeliverableReturnsItToPreparation(t *testing.T) {
	e := newReviewEnv(t)
	tenant := e.id.TenantID
	scope, _ := e.prepared(t)
	e.pin(profileOf(t, "v8", func(s string) string {
		return strings.Replace(s, scopeEntry, strings.Replace(scopeEntry, `["prepare","review"]`, `[]`, 1), 1)
	}))
	e.engine.afterForce = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
	move := func(svc *svcauth.Authoring, key string) (svcauth.Forced, bool, error) {
		return svc.MoveProfile(e.ctx, e.id, &write.Key{Value: key, Fingerprint: "move"}, e.tender, e.deliverable, "v8", "Scope dropped.", e.recordVersion(t))
	}

	var tenderState string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM tender WHERE id = $1`, e.tender).Scan(&tenderState))
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = 'on_hold' WHERE id = $1`, e.tender)
	require.NoError(t, err)
	_, _, err = move(e.svc, "hold")
	assert.Equal(t, "TENDER_ON_HOLD", codeName(t, err), "a move that returns the Deliverable to the workflow waits for the hold to end")
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET state = $2::tender_state WHERE id = $1`, e.tender, tenderState)
	require.NoError(t, err)

	f := newArmedFaults(t)
	svc := e.failing(f)
	var moved svcauth.Forced
	failed := sweepInSubtest(t, "move", f, tenant, func(attempt int) error {
		var err error
		moved, _, err = move(svc, fmt.Sprintf("move-%d", attempt))
		return err
	})
	for _, name := range []string{"Store.StageWorkflow", "Steps.InstanceView", "Steps.ForceBack", "Store.MoveDeliverable", "Outbox.Enqueue"} {
		assert.Contains(t, failed, name)
	}
	assert.Equal(t, authoring.DeliverableInPreparation, moved.State, "the move returns a reviewed Deliverable to preparation")
	got, err := e.store.Section(e.ctx, tenant, e.tender, scope)
	require.NoError(t, err)
	assert.Empty(t, got.Tiers, "the Section takes the new skeleton's tiers")
}

func TestProfileMoveWhoseForceBackEventAlignedTheDeliverableFirstAnswersTheMoves(t *testing.T) {
	e := newReviewEnv(t)
	scope, _ := e.prepared(t)
	e.pin(profileOf(t, "v8", func(s string) string {
		return strings.Replace(s, scopeEntry, strings.Replace(scopeEntry, `["prepare","review"]`, `[]`, 1), 1)
	}))
	e.engine.afterForce = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
	ran := e.engineEventAligns(t, "Eng/Prep")
	rv := e.recordVersion(t)

	got, _, err := e.svc.MoveProfile(e.ctx, e.id, &write.Key{Value: "pm-race", Fingerprint: "move"}, e.tender, e.deliverable, "v8", "Scope dropped.", rv)

	require.NoError(t, err, "the handler's alignment is part of the move, not a conflict (§7.3.14 step 8)")
	require.True(t, *ran)
	assert.Equal(t, authoring.DeliverableInPreparation, got.State)
	assert.Equal(t, "v8", got.ProfileVersion)
	moves := map[uuid.UUID]string{}
	for _, m := range got.Moves {
		moves[m.SectionID] = m.Action
	}
	assert.Equal(t, "returned_to_drafting", moves[scope], "the moves are those planned from the Sections read before the call")
	sec, err := e.store.Section(e.ctx, e.id.TenantID, e.tender, scope)
	require.NoError(t, err)
	assert.Empty(t, sec.Tiers, "the Section takes the new skeleton's tiers")
	assert.Contains(t, entryTypes(t, e.tender), "DeliverableProfileMoved")
}

func TestProfileMoveToAnUnalignedStepIsRefusedAndReplayed(t *testing.T) {
	e := newReviewEnv(t)
	e.prepared(t)
	e.pin(profileOf(t, "v8", func(s string) string {
		return strings.Replace(s, scopeEntry, strings.Replace(scopeEntry, `["prepare","review"]`, `[]`, 1), 1)
	}))
	e.engine.afterForce = []portlc.Step{e.step("Eng/Elsewhere", e.preparator.UserID)}
	key := &write.Key{Value: "misaligned", Fingerprint: "move"}
	rv := e.recordVersion(t)
	_, _, err := e.svc.MoveProfile(e.ctx, e.id, key, e.tender, e.deliverable, "v8", "Scope dropped.", rv)
	assert.Equal(t, "DELIVERABLE_STEP_MISALIGNED", codeName(t, err), "no node of the Deliverable is live after the force back")
	_, replayed, err := e.svc.MoveProfile(e.ctx, e.id, key, e.tender, e.deliverable, "v8", "Scope dropped.", rv)
	assert.True(t, replayed)
	assert.Equal(t, "DELIVERABLE_STEP_MISALIGNED", codeName(t, err), "a repeat of the key answers with the same refusal")
	d, err := e.reads.Deliverable(e.ctx, e.id, e.tender, e.deliverable)
	require.NoError(t, err)
	assert.Equal(t, authoring.DeliverableInReview, d.State)
	assert.Equal(t, "v7", d.ProfileVersion, "a refused move changes nothing")
}

func TestProfileMoveKeepsTheEligibilityOfADeliverableTheVersionDoesNotName(t *testing.T) {
	e := newReviewEnv(t)
	e.pin(profileOf(t, "zeta", func(s string) string { return strings.Replace(s, `"key":"offer"`, `"key":"offer2"`, 1) }))
	got, _, err := e.svc.MoveProfile(e.ctx, e.id, &write.Key{Value: "named", Fingerprint: "m"}, e.tender, e.deliverable, "zeta", "Renamed.", e.recordVersion(t))
	require.NoError(t, err, "a version with no number is newer when its text sorts after the current one")
	assert.Equal(t, "zeta", got.ProfileVersion)
	assert.Equal(t, authoring.Generatable, got.Eligibility, "a Deliverable the new version does not name keeps its eligibility")

	file, _ := e.fileDeliverable(t)
	moved, _, err := e.svc.MoveProfile(e.ctx, e.id, &write.Key{Value: "file", Fingerprint: "m"}, e.tender, file, "zeta", "Bond.", 1)
	require.NoError(t, err)
	assert.Equal(t, "zeta", moved.ProfileVersion, "a native-file Deliverable has no skeleton to move")
	assert.Equal(t, authoring.NotGeneratable, moved.Eligibility)
	assert.Empty(t, moved.Moves)

	e.pin(profileOf(t, "zzz", nil))
	asReplica(t, `UPDATE deliverable SET state = 'abandoned' WHERE id = '`+file.String()+`'`)
	_, _, err = e.svc.MoveProfile(e.ctx, e.id, &write.Key{Value: "abandoned", Fingerprint: "m"}, e.tender, file, "zzz", "Bond.", 1)
	assert.Equal(t, "DELIVERABLE_ABANDONED", codeName(t, err), "an abandoned Deliverable takes no move")
	closeTender(t, e.tender)
	_, _, err = e.svc.MoveProfile(e.ctx, e.id, &write.Key{Value: "closed", Fingerprint: "m"}, e.tender, file, "zzz", "Bond.", 1)
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err), "a closed Tender takes no move")
}

// authoringProfileSteps counts the step actions of the profile-version route. It fails the nth read of the instance with
// the engine being unavailable and runs beforeForce in the force-back call.
type authoringProfileSteps struct {
	portlc.StepActions
	mu          sync.Mutex
	forces      int
	views       int
	failView    int
	beforeForce func()
}

func (s *authoringProfileSteps) ForceBack(ctx context.Context, caller identity.Identity, inst portlc.InstanceView, key string) error {
	s.mu.Lock()
	s.forces++
	s.mu.Unlock()
	if s.beforeForce != nil {
		s.beforeForce()
	}
	return s.StepActions.ForceBack(ctx, caller, inst, key)
}

func (s *authoringProfileSteps) InstanceView(ctx context.Context, caller identity.Identity, instanceID uuid.UUID) (portlc.InstanceView, error) {
	s.mu.Lock()
	s.views++
	fail := s.views == s.failView
	s.mu.Unlock()
	if fail {
		return portlc.InstanceView{}, &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}
	}
	return s.StepActions.InstanceView(ctx, caller, instanceID)
}

func (s *authoringProfileSteps) counts() (forces, views int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.forces, s.views
}

// authoringUnappliedSteps accepts a force-back that the instance never shows.
type authoringUnappliedSteps struct{ portlc.StepActions }

func (authoringUnappliedSteps) ForceBack(context.Context, identity.Identity, portlc.InstanceView, string) error {
	return nil
}

func TestProfileMoveRoute_EngineAcceptsTheForceBackButShowsNoChange_AnswersUnavailableAndMovesNothing(t *testing.T) {
	e := authoringProfileReviewed(t)
	api := authoringProfileAPI(t, e, func(d *svcauth.Deps) { d.Steps = authoringUnappliedSteps{StepActions: e.engine} })
	before := authoringProfileSnapshot(t, e)

	api.keyed(e.id, http.MethodPut, authoringProfilePath(e.tender, e.deliverable), authoringProfileBody("v8", e.recordVersion(t))).
		refused(t, http.StatusServiceUnavailable, "WORKFLOW_ENGINE_UNAVAILABLE")

	after := authoringProfileSnapshot(t, e)
	assert.Equal(t, before.state, after.state)
	assert.Equal(t, before.version, after.version)
	assert.Equal(t, before.entries, after.entries)
}

// authoringProfileAPI is the real router over the Authoring service rebuilt on the environment's dependencies, changed by mutate.
func authoringProfileAPI(t *testing.T, e *reviewEnv, mutate func(*svcauth.Deps)) *httpAPI {
	t.Helper()
	d := e.deps
	if mutate != nil {
		mutate(&d)
	}
	return newHTTPAPI(t, authoringhttp.Routes(authoringhttp.Services{Reads: e.reads, Authoring: svcauth.New(d)}))
}

func authoringProfilePath(tender, deliverable uuid.UUID) string {
	return "/api/v1/tenders/" + tender.String() + "/deliverables/" + deliverable.String() + "/profile-version"
}

func authoringProfileBody(version string, recordVersion int64) map[string]any {
	return map[string]any{"reason": "New skeleton.", "record_version": recordVersion, "profile_version": version}
}

func authoringProfileScalar[T any](t *testing.T, sql string, args ...any) T {
	t.Helper()
	var v T
	require.NoError(t, admin(t).QueryRow(context.Background(), sql, args...).Scan(&v))
	return v
}

// authoringProfileUnchanged is what a refused move leaves: the Deliverable's state and version, no key and no entry.
type authoringProfileUnchanged struct {
	state, version string
	keys, entries  int
	engine         string
}

func authoringProfileSnapshot(t *testing.T, e *reviewEnv) authoringProfileUnchanged {
	t.Helper()
	return authoringProfileUnchanged{
		state:   authoringProfileScalar[string](t, `SELECT state::text FROM deliverable WHERE id = $1`, e.deliverable),
		version: authoringProfileScalar[string](t, `SELECT profile_version FROM deliverable WHERE id = $1`, e.deliverable),
		keys:    authoringProfileScalar[int](t, `SELECT count(*) FROM idempotency_key WHERE tenant_id = $1`, e.id.TenantID),
		entries: len(entryTypes(t, e.tender)),
		engine:  e.engine.state(),
	}
}

// authoringProfileGate is the Tender gate of the environment over a grant source of the test's own.
func authoringProfileGate(t *testing.T, e *reviewEnv, grants *mocks.MockGrants) svclc.Gate {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	depts := mocks.NewMockSystemDepartments(gomock.NewController(t))
	depts.EXPECT().Resolve(gomock.Any(), e.id.TenantID).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
	store := pglc.NewStore(pool)
	return svclc.NewGate(svclc.NewTenders(svclc.NewAccess(depts, grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(), e.writes, openCrypto{}))
}

// authoringProfileReviewed is an In review Deliverable whose version v8 drops the review tier of its Scope Section, so
// the move needs a force-back of the workflow, which lands at the prepare step.
func authoringProfileReviewed(t *testing.T) *reviewEnv {
	t.Helper()
	e := newReviewEnv(t)
	e.prepared(t)
	e.pin(profileOf(t, "v8", func(s string) string {
		return strings.Replace(s, scopeEntry, strings.Replace(scopeEntry, `["prepare","review"]`, `[]`, 1), 1)
	}))
	e.engine.afterForce = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
	return e
}

func TestProfileMoveRoute_Refused_AnswersTheProblemAndChangesNothing(t *testing.T) {
	type request struct {
		caller      identity.Identity
		tender      uuid.UUID
		deliverable uuid.UUID
	}
	restricted := func(t *testing.T, e *reviewEnv, d *svcauth.Deps, level access.Level) {
		asReplica(t, `UPDATE tender SET restricted = true WHERE id = '`+e.tender.String()+`'`)
		grants := mocks.NewMockGrants(gomock.NewController(t))
		grants.EXPECT().Check(gomock.Any(), e.id.TenantID, e.tender, e.id.UserID, true).Return(access.Grant{Level: level}, nil)
		d.Tenders = authoringProfileGate(t, e, grants)
	}
	cases := []struct {
		name    string
		status  int
		code    string
		arrange func(t *testing.T, e *reviewEnv, d *svcauth.Deps) request
	}{
		{"a Tender Admin with a grant below edit on a restricted Tender", http.StatusForbidden, "GRANT_LEVEL_INSUFFICIENT",
			func(t *testing.T, e *reviewEnv, d *svcauth.Deps) request {
				restricted(t, e, d, access.LevelView)
				return request{e.id, e.tender, e.deliverable}
			}},
		{"a Tender that does not exist", http.StatusNotFound, "TENDER_NOT_FOUND", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
			return request{e.id, uuid.New(), e.deliverable}
		}},
		{"a Tender of another tenant", http.StatusNotFound, "TENDER_NOT_FOUND", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
			other := newReviewEnv(t)
			return request{e.id, other.tender, other.deliverable}
		}},
		{"a restricted Tender the caller holds no grant on", http.StatusNotFound, "TENDER_NOT_FOUND", func(t *testing.T, e *reviewEnv, d *svcauth.Deps) request {
			restricted(t, e, d, access.LevelNone)
			return request{e.id, e.tender, e.deliverable}
		}},
		{"a Deliverable id no Deliverable has", http.StatusNotFound, "DELIVERABLE_NOT_FOUND", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
			return request{e.id, e.tender, uuid.New()}
		}},
		{"a Deliverable of another Tender", http.StatusNotFound, "DELIVERABLE_NOT_FOUND", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
			other := uuid.New()
			asReplica(t, `UPDATE deliverable SET tender_id = '`+other.String()+`' WHERE id = '`+e.deliverable.String()+`'`)
			return request{e.id, e.tender, e.deliverable}
		}},
		{"a Deliverable of another tenant", http.StatusNotFound, "DELIVERABLE_NOT_FOUND", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
			return request{e.id, e.tender, newReviewEnv(t).deliverable}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newReviewEnv(t)
			e.pin(profileOf(t, "v8", nil))
			steps := &authoringProfileSteps{StepActions: e.engine}
			d := e.deps
			d.Steps = steps
			recordVersion := e.recordVersion(t)
			req := tc.arrange(t, e, &d)
			before := authoringProfileSnapshot(t, e)
			api := authoringProfileAPI(t, e, func(out *svcauth.Deps) { *out = d })

			api.keyed(req.caller, http.MethodPut, authoringProfilePath(req.tender, req.deliverable), authoringProfileBody("v8", recordVersion)).
				refused(t, tc.status, tc.code)

			forces, _ := steps.counts()
			assert.Zero(t, forces, "the engine's step is not moved")
			assert.Equal(t, before, authoringProfileSnapshot(t, e), "no key is claimed and nothing is written")
		})
	}
}

func TestProfileMoveRoute_StaleRecordVersion_AnswersConflictBeforeTheEngineMoves(t *testing.T) {
	cases := []struct {
		name    string
		version func(current int64) int64
	}{
		{"zero", func(int64) int64 { return 0 }},
		{"a stale non-zero version", func(current int64) int64 { return current + 7 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := authoringProfileReviewed(t)
			steps := &authoringProfileSteps{StepActions: e.engine}
			current := e.recordVersion(t)
			before := authoringProfileSnapshot(t, e)
			api := authoringProfileAPI(t, e, func(d *svcauth.Deps) { d.Steps = steps })

			resp := api.keyed(e.id, http.MethodPut, authoringProfilePath(e.tender, e.deliverable), authoringProfileBody("v8", tc.version(current)))

			resp.refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")
			assert.Contains(t, string(resp.Body), `"current_record_version":`+fmt.Sprint(current), "the problem names the current version")
			forces, _ := steps.counts()
			assert.Zero(t, forces, "a refused request never moves the workflow")
			assert.Equal(t, before, authoringProfileSnapshot(t, e), "no key is claimed and nothing is written")
		})
	}
}

// authoringProfileStore runs beforeLockSections just before the Sections of the Deliverable are locked.
type authoringProfileStore struct {
	portauth.Store
	beforeLockSections func()
}

func (s authoringProfileStore) LockSections(ctx context.Context, tenantID, deliverableID uuid.UUID) ([]authoring.Section, error) {
	s.beforeLockSections()
	return s.Store.LockSections(ctx, tenantID, deliverableID)
}

func TestProfileMoveRoute_SectionChangesAfterThePlanWasRead_AnswersConflictAndChangesNothing(t *testing.T) {
	e := newReviewEnv(t)
	e.pin(profileOf(t, "v8", func(s string) string { return strings.Replace(s, methodEntry, riskEntry, 1) }))
	method := e.section(t, "method")
	changed := 0
	api := authoringProfileAPI(t, e, func(d *svcauth.Deps) {
		d.Store = authoringProfileStore{Store: d.Store, beforeLockSections: func() {
			changed++
			authoringForceExec(t, `UPDATE section SET title = title || ' edited' WHERE id = $1`, method)
		}}
	})
	before := authoringProfileSnapshot(t, e)

	current := e.recordVersion(t)
	resp := api.keyed(e.id, http.MethodPut, authoringProfilePath(e.tender, e.deliverable), authoringProfileBody("v8", current))

	resp.refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")
	assert.Contains(t, string(resp.Body), `"current_record_version":`+fmt.Sprint(current), "the problem names the current version")
	assert.Equal(t, 1, changed, "another writer changed a Section between the plan and the lock")
	assert.Equal(t, before.state, authoringProfileSnapshot(t, e).state)
	assert.Equal(t, "v7", authoringProfileSnapshot(t, e).version, "the move is not applied on a stale plan")
	assert.Equal(t, 1, authoringProfileScalar[int](t, `SELECT count(*) FROM section WHERE id = $1 AND state <> 'abandoned'`, method),
		"the Section the plan would have abandoned is left as the other writer changed it")
	assert.NotContains(t, entryTypes(t, e.tender), "DeliverableProfileMoved")
}

func TestProfileMoveRoute_ReplayOfAMoveThatVoidedAnArtifact_AnswersArtifactVoided(t *testing.T) {
	e, d := awaitingApproval(t)
	require.NoError(t, e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error {
		_, err := e.svc.Approved(ctx, e.approver, d)
		return err
	}))
	require.Positive(t, authoringProfileScalar[int](t, `SELECT count(*) FROM artifact WHERE deliverable_id = $1 AND state = 'rendered'`, e.deliverable))
	e.pin(profileOf(t, "v8", func(s string) string {
		return strings.Replace(s, scopeEntry, strings.Replace(scopeEntry, `["prepare","review"]`, `[]`, 1), 1)
	}))
	e.engine.afterForce = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
	api := authoringProfileAPI(t, e, nil)
	key := uuid.NewString()
	path := authoringProfilePath(e.tender, e.deliverable)
	body := authoringProfileBody("v8", e.recordVersion(t))

	first, _ := api.do(e.id, http.MethodPut, path, body, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)["deliverable"].(map[string]any)
	again, _ := api.do(e.id, http.MethodPut, path, body, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)["deliverable"].(map[string]any)

	assert.Equal(t, true, first["artifact_voided"])
	assert.Equal(t, true, again["artifact_voided"], "a client that lost the first answer still learns the artifact was voided")
}

// The move records the two versions, its moves and the reason's hash, seals the reason and voids the artifact of an
// approved Deliverable it returns to preparation (§7.3.14 steps 8 and 9).
func TestProfileMoveRoute_ReturningAnApprovedDeliverable_RecordsTheMoveAndVoidsTheArtifact(t *testing.T) {
	e, d := awaitingApproval(t)
	require.NoError(t, e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error {
		_, err := e.svc.Approved(ctx, e.approver, d)
		return err
	}))
	e.pin(profileOf(t, "v8", func(s string) string {
		return strings.Replace(s, scopeEntry, strings.Replace(scopeEntry, `["prepare","review"]`, `[]`, 1), 1)
	}))
	e.engine.afterForce = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}

	got := authoringProfileAPI(t, e, nil).keyed(e.id, http.MethodPut, authoringProfilePath(e.tender, e.deliverable),
		authoringProfileBody("v8", e.recordVersion(t))).ok(t, http.StatusOK).JSON(t)

	moved, _ := got["deliverable"].(map[string]any)
	assert.Equal(t, "in_preparation", moved["state"])
	assert.Equal(t, true, moved["artifact_voided"])
	assert.Zero(t, authoringProfileScalar[int](t, `SELECT count(*) FROM artifact WHERE deliverable_id = $1 AND state = 'rendered'`, e.deliverable))
	entries := authoringIssueJSONRows(t, `SELECT payload::text FROM evidence_log WHERE chain_key = $1 AND entry_type = 'DeliverableProfileMoved'`, e.tender)
	require.Len(t, entries, 1)
	assert.Subset(t, entries[0], map[string]any{"deliverable_id": e.deliverable.String(), "from_profile_version": "v7", "to_profile_version": "v8"})
	assert.Len(t, entries[0]["moves"], len(got["section_moves"].([]any)))
	assert.Len(t, entries[0]["reason_hash"], 64)
	assert.Equal(t, 1, authoringProfileScalar[int](t, `SELECT count(*) FROM evidence_entry_text x JOIN evidence_log l ON l.id = x.entry_id
		WHERE l.chain_key = $1 AND l.entry_type = 'DeliverableProfileMoved'`, e.tender), "the reason is kept beside the entry, encrypted")
	changed := authoringIssueJSONRows(t, `SELECT (payload::jsonb -> 'data')::text FROM outbox_events WHERE ordering_key = $1
		AND event_type = 'TenderDeliverableChanged' ORDER BY ordering_seq DESC LIMIT 1`, e.tender.String())
	assert.Equal(t, "in_preparation", changed[0]["state"])
}

// A completed key answers only a caller who still has the Tender (§10.3 rule 8).
func TestProfileMoveRoute_ReplayAfterTheCallerLostTheTender_IsRefused(t *testing.T) {
	e, d := awaitingApproval(t)
	require.NoError(t, e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error {
		_, err := e.svc.Approved(ctx, e.approver, d)
		return err
	}))
	e.pin(profileOf(t, "v8", func(s string) string {
		return strings.Replace(s, scopeEntry, strings.Replace(scopeEntry, `["prepare","review"]`, `[]`, 1), 1)
	}))
	e.engine.afterForce = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
	api := authoringProfileAPI(t, e, nil)
	path, body, key := authoringProfilePath(e.tender, e.deliverable), authoringProfileBody("v8", e.recordVersion(t)), uuid.NewString()
	api.do(e.id, http.MethodPut, path, body, "Idempotency-Key", key).ok(t, http.StatusOK)
	api.do(e.id, http.MethodPut, path, body, "Idempotency-Key", key).ok(t, http.StatusOK)
	writes := tenderWrites(t, e.tender)
	before := writes()

	former := e.id
	former.Roles = nil
	api.do(former, http.MethodPut, path, body, "Idempotency-Key", key).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

	assert.Equal(t, before, writes())
}

func TestProfileMoveRoute_AnApprovedDeliverableWhoseSkeletonIsUnchangedIsNotForcedBack(t *testing.T) {
	e, d := awaitingApproval(t)
	require.NoError(t, e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error {
		_, err := e.svc.Approved(ctx, e.approver, d)
		return err
	}))
	// The approve-node environment's Scope Section declares all three tiers.
	e.pin(profileOf(t, "v8", func(s string) string {
		return strings.Replace(s, scopeEntry, strings.Replace(scopeEntry, `["prepare","review"]`, `["prepare","review","approve"]`, 1), 1)
	}))
	steps := &authoringProfileSteps{StepActions: e.engine}

	got := authoringProfileAPI(t, e, func(d *svcauth.Deps) { d.Steps = steps }).keyed(e.id, http.MethodPut,
		authoringProfilePath(e.tender, e.deliverable), authoringProfileBody("v8", e.recordVersion(t))).ok(t, http.StatusOK).JSON(t)

	moved, _ := got["deliverable"].(map[string]any)
	assert.Equal(t, "approved", moved["state"])
	assert.Equal(t, "v8", moved["profile_version"])
	forces, _ := steps.counts()
	assert.Zero(t, forces)
}

func TestProfileMoveRoute_AReasonOrVersionOutOfBounds_Answers400NamingTheField(t *testing.T) {
	e := newReviewEnv(t)
	api := authoringProfileAPI(t, e, nil)
	for name, tc := range map[string]struct {
		field string
		value any
	}{
		"a missing reason":           {"reason", nil},
		"an empty reason":            {"reason", ""},
		"a version of 65 characters": {"profile_version", strings.Repeat("w", 65)},
	} {
		t.Run(name, func(t *testing.T) {
			body := authoringProfileBody("v8", 1)
			body[tc.field] = tc.value
			if tc.value == nil {
				delete(body, tc.field)
			}

			got := api.keyed(e.id, http.MethodPut, authoringProfilePath(e.tender, e.deliverable), body)

			got.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
			assert.Contains(t, string(got.Body), `"`+tc.field)
		})
	}
}

func TestProfileMoveRoute_WhatTheNewVersionOrTheEngineRefuses_ChangesNothing(t *testing.T) {
	tiers := func(to string) func(string) string {
		return func(s string) string {
			return strings.Replace(s, scopeEntry, strings.Replace(scopeEntry, `["prepare","review"]`, to, 1), 1)
		}
	}
	drop := tiers(`[]`)
	cases := []struct {
		name     string
		skeleton func(string) string
		force    error
		noStage  bool
		status   int
		code     string
	}{
		{"a skeleton entry with an unknown tier", tiers(`["prepare","sign"]`), nil, false, http.StatusUnprocessableEntity, "PROFILE_SKELETON_INVALID"},
		{"a skeleton entry with tiers but no prepare tier", tiers(`["review"]`), nil, false, http.StatusUnprocessableEntity, "PROFILE_SKELETON_INVALID"},
		{"a Stage with no workflow instance", drop, nil, true, http.StatusConflict, "WORKFLOW_STEP_CONFLICT"},
		{"a caller who is not the assignee", drop, &portlc.EngineError{Kind: portlc.EngineRefused, Code: "NOT_ASSIGNEE"}, false,
			http.StatusForbidden, "NOT_STEP_HOLDER"},
		{"an instance that moved", drop, &portlc.EngineError{Kind: portlc.EngineRefused, Code: "RECORD_VERSION_CONFLICT"}, false,
			http.StatusConflict, "WORKFLOW_STEP_CONFLICT"},
		{"a task the engine does not have", drop, &portlc.EngineError{Kind: portlc.EngineRefused, Code: "TASK_NOT_FOUND"}, false,
			http.StatusNotFound, "STEP_NOT_FOUND"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newReviewEnv(t)
			e.prepared(t)
			e.pin(profileOf(t, "v8", tc.skeleton))
			steps := &authoringReopenSteps{StepActions: e.engine, forceErr: tc.force}
			api := authoringProfileAPI(t, e, func(d *svcauth.Deps) {
				d.Steps = steps
				if tc.noStage {
					d.Store = authoringForceNoInstance{d.Store}
				}
			})
			state := authoringProfileSnapshot(t, e)

			api.keyed(e.id, http.MethodPut, authoringProfilePath(e.tender, e.deliverable), authoringProfileBody("v8", e.recordVersion(t))).
				refused(t, tc.status, tc.code)

			after := authoringProfileSnapshot(t, e)
			assert.Equal(t, state.state, after.state)
			assert.Equal(t, state.version, after.version)
			assert.Equal(t, state.entries, after.entries)
		})
	}
}

func TestProfileMoveRoute_LongestReasonAndVersion_AreAccepted(t *testing.T) {
	e := newReviewEnv(t)
	version := strings.Repeat("w", 64)
	e.pin(profileOf(t, version, nil))
	body := authoringProfileBody(version, e.recordVersion(t))
	body["reason"] = strings.Repeat("r", 500)

	got := authoringProfileAPI(t, e, nil).keyed(e.id, http.MethodPut, authoringProfilePath(e.tender, e.deliverable), body).ok(t, http.StatusOK).JSON(t)

	moved, _ := got["deliverable"].(map[string]any)
	assert.Equal(t, version, moved["profile_version"], "64 characters pass the binding and reach the profile lookup")
	assert.Contains(t, entryTypes(t, e.tender), "DeliverableProfileMoved", "500 characters of reason are sealed and recorded")
}

func TestProfileMoveRoute_SectionsMove_AnswersTheDeliverableAndEveryMove(t *testing.T) {
	e := newReviewEnv(t)
	e.pin(profileOf(t, "v8", func(s string) string { return strings.Replace(s, methodEntry, riskEntry, 1) }))
	asReplica(t, `UPDATE deliverable SET contributing_department_ids = '{}' WHERE id = '`+e.deliverable.String()+`'`)
	before := e.recordVersion(t)

	got := authoringProfileAPI(t, e, nil).keyed(e.id, http.MethodPut, authoringProfilePath(e.tender, e.deliverable), authoringProfileBody("v8", before)).
		ok(t, http.StatusOK).JSON(t)

	moved, _ := got["deliverable"].(map[string]any)
	require.NotNil(t, moved)
	assert.Equal(t, e.deliverable.String(), moved["id"])
	assert.Equal(t, "not_started", moved["state"])
	assert.Equal(t, "v8", moved["profile_version"])
	assert.Greater(t, moved["record_version"], float64(before), "the move bumps the record version")
	assert.Equal(t, []any{}, moved["contributing_department_ids"], "no department contributes, and the list is an empty array, not null")
	assert.NotContains(t, moved, "section_counts")
	assert.NotContains(t, moved, "section_moves", "the moves sit beside the Deliverable")
	list, _ := got["section_moves"].([]any)
	require.Len(t, list, 3, "one move for each of the kept, the abandoned and the added Section")
	actions := map[string]string{}
	for _, raw := range list {
		m, _ := raw.(map[string]any)
		key, _ := m["entry_key"].(string)
		actions[key], _ = m["action"].(string)
		id, err := uuid.Parse(fmt.Sprint(m["section_id"]))
		require.NoError(t, err)
		assert.Equal(t, 1, authoringProfileScalar[int](t, `SELECT count(*) FROM section WHERE id = $1 AND deliverable_id = $2`, id, e.deliverable),
			"every move names a Section of the Deliverable, the added one included")
	}
	assert.Equal(t, map[string]string{"scope": "kept", "method": "abandoned", "risk": "added"}, actions)
}

func TestProfileMoveRoute_EngineMovedButTheFollowUpReadFails_RetryAfterTheLeaseSkipsTheForceBack(t *testing.T) {
	e := authoringProfileReviewed(t)
	// The reads of the instance are the one before the move (1), the follow-up (2) and the retry's two (3, 4).
	steps := &authoringProfileSteps{StepActions: e.engine, failView: 2}
	api := authoringProfileAPI(t, e, func(d *svcauth.Deps) {
		d.Steps = steps
		d.Lease = time.Nanosecond
	})
	key := uuid.NewString()
	path := authoringProfilePath(e.tender, e.deliverable)
	body := authoringProfileBody("v8", e.recordVersion(t))

	api.do(e.id, http.MethodPut, path, body, "Idempotency-Key", key).refused(t, http.StatusServiceUnavailable, "WORKFLOW_ENGINE_UNAVAILABLE")

	forces, _ := steps.counts()
	assert.Equal(t, 1, forces, "the engine's step has moved")
	assert.Equal(t, "in_review", authoringProfileSnapshot(t, e).state, "no change to the Deliverable is committed")
	assert.Equal(t, "v7", authoringProfileSnapshot(t, e).version)

	got := api.do(e.id, http.MethodPut, path, body, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)

	moved, _ := got["deliverable"].(map[string]any)
	assert.Equal(t, "in_preparation", moved["state"])
	assert.Equal(t, "v8", moved["profile_version"])
	forces, views := steps.counts()
	assert.Equal(t, 1, forces, "the retry takes the key over and does not force the step again (§10.3 rule 7)")
	assert.Equal(t, 4, views, "every read of the instance was made")
	assert.Contains(t, entryTypes(t, e.tender), "DeliverableProfileMoved")
}

func TestProfileMoveRoute_TakeoverOfAForceBackThatNeverReachedTheEngine_SendsItAgain(t *testing.T) {
	e := authoringProfileReviewed(t)
	steps := &authoringForceSteps{StepActions: e.engine, forceErr: &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}}
	api := authoringProfileAPI(t, e, func(d *svcauth.Deps) { d.Steps = steps })
	path, body := authoringProfilePath(e.tender, e.deliverable), authoringProfileBody("v8", e.recordVersion(t))
	api.do(e.id, http.MethodPut, path, body, "Idempotency-Key", "unsent-move").refused(t, http.StatusServiceUnavailable, "WORKFLOW_ENGINE_UNAVAILABLE")
	steps.forceErr = nil
	authoringForceExec(t, `UPDATE idempotency_key SET lease_until = to_timestamp(0) WHERE tenant_id = $1 AND idempotency_key = 'unsent-move'`, e.id.TenantID)

	api.do(e.id, http.MethodPut, path, body, "Idempotency-Key", "unsent-move").ok(t, http.StatusOK)

	assert.Equal(t, "v8", authoringProfileSnapshot(t, e).version)
	assert.Equal(t, 2, steps.forceCalls(), "the step the engine never got is sent again (§7.3.1 rule 9)")
}

func TestProfileMoveRoute_TenderStateChangesDuringTheForceBack_IsRefusedUnderTheLock(t *testing.T) {
	for state, code := range map[string]string{"lost": "TENDER_CLOSED", "on_hold": "TENDER_ON_HOLD"} {
		t.Run(state, func(t *testing.T) {
			e := authoringProfileReviewed(t)
			steps := &authoringProfileSteps{StepActions: e.engine, beforeForce: func() {
				authoringForceExec(t, `UPDATE tender SET state = '`+state+`' WHERE id = $1`, e.tender)
			}}
			api := authoringProfileAPI(t, e, func(d *svcauth.Deps) { d.Steps = steps })

			api.keyed(e.id, http.MethodPut, authoringProfilePath(e.tender, e.deliverable), authoringProfileBody("v8", e.recordVersion(t))).
				refused(t, http.StatusConflict, code)

			assert.Equal(t, "v7", authoringProfileSnapshot(t, e).version, "the state is checked again under the lock (§7.3.14 step 1)")
			assert.NotContains(t, entryTypes(t, e.tender), "DeliverableProfileMoved")
		})
	}
}

func TestProfileMoveRoute_SameKeyWhileTheFirstHoldsTheLease_AnswersKeyInFlight(t *testing.T) {
	e := authoringProfileReviewed(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	free := func() { once.Do(func() { close(release) }) }
	steps := &authoringProfileSteps{StepActions: e.engine, beforeForce: func() {
		close(entered)
		select {
		case <-release:
		case <-time.After(time.Minute):
		}
	}}
	api := authoringProfileAPI(t, e, func(d *svcauth.Deps) {
		d.Steps = steps
		d.Lease = time.Hour
	})
	key := uuid.NewString()
	path := authoringProfilePath(e.tender, e.deliverable)
	body := authoringProfileBody("v8", e.recordVersion(t))
	first := make(chan *apiResponse, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		first <- api.do(e.id, http.MethodPut, path, body, "Idempotency-Key", key)
	}()
	t.Cleanup(func() {
		free()
		select {
		case <-done:
		case <-time.After(time.Minute):
		}
	})
	select {
	case <-entered:
	case <-time.After(time.Minute):
		require.Fail(t, "the first request never reached the engine")
	}

	api.do(e.id, http.MethodPut, path, body, "Idempotency-Key", key).refused(t, http.StatusConflict, "IDEMPOTENCY_KEY_IN_FLIGHT")

	forces, _ := steps.counts()
	assert.Equal(t, 1, forces, "the second request does not reach the engine's step")
	free()
	select {
	case resp := <-first:
		got := resp.ok(t, http.StatusOK).JSON(t)
		moved, _ := got["deliverable"].(map[string]any)
		assert.Equal(t, "v8", moved["profile_version"], "the first request finishes the move")
	case <-time.After(time.Minute):
		require.Fail(t, "the first request did not finish")
	}
}

func TestProfileMoveRoute_ReplayOfACompletedKeyWhenTheDeliverableIsGone_AnswersDeliverableNotFound(t *testing.T) {
	e := newReviewEnv(t)
	e.pin(profileOf(t, "v8", nil))
	api := authoringProfileAPI(t, e, nil)
	key := uuid.NewString()
	path := authoringProfilePath(e.tender, e.deliverable)
	body := authoringProfileBody("v8", e.recordVersion(t))
	api.do(e.id, http.MethodPut, path, body, "Idempotency-Key", key).ok(t, http.StatusOK)
	asReplica(t, `DELETE FROM deliverable WHERE id = '`+e.deliverable.String()+`'`)

	api.do(e.id, http.MethodPut, path, body, "Idempotency-Key", key).refused(t, http.StatusNotFound, "DELIVERABLE_NOT_FOUND")
}
