//go:build integration

package postgres_test

import (
	"context"
	"fmt"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	"github.com/google/uuid"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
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
