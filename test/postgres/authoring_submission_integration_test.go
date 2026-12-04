//go:build integration

package postgres_test

import (
	"context"
	"fmt"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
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

func (e *authoringEnv) submitDraft(t *testing.T, section uuid.UUID, text, key string) (svcauth.Submitted, bool, error) {
	t.Helper()
	draft, err := e.svc.SaveDraft(e.ctx, e.preparator, e.tender, section, text, 0)
	require.NoError(t, err)
	s, err := e.reads.Section(e.ctx, e.id, e.tender, section)
	require.NoError(t, err)
	return e.svc.SubmitDraft(e.ctx, e.preparator, &write.Key{Value: key, Fingerprint: key}, e.tender, section,
		svcauth.Submission{SectionRecordVersion: s.RecordVersion, DraftRecordVersion: draft.RecordVersion})
}

func TestDraftSubmissionRecordsAVersion(t *testing.T) {
	e := newAuthoringEnv(t)
	scope, method := e.section(t, "scope"), e.section(t, "method")
	reviewer := uuid.New()
	e.engine.steps = append(e.engine.steps, portlc.Step{ID: uuid.New(), InstanceID: e.instance, NodeKey: "Eng/Review", Status: "READY",
		Holders: []uuid.UUID{reviewer}})

	got, replayed, err := e.submitDraft(t, scope, "Scope of works without the damages clause.", "submit-1")
	require.NoError(t, err)
	assert.False(t, replayed)
	assert.Equal(t, authoring.SectionInReview, got.SectionState, "a Section declaring tier 2 goes to review (§7.3.6 step 11)")
	assert.Equal(t, authoring.TierPrepare, got.TierReached)
	assert.Equal(t, authoring.DeliverableInPreparation, got.DeliverableState, "the first version moves the Deliverable (§7.3.6 step 13)")
	assert.Equal(t, 1, got.Version.VersionNo)
	assert.Equal(t, e.preparator.UserID, got.Version.AuthorID)

	_, err = e.svc.Draft(e.ctx, e.id, e.tender, scope)
	assert.Equal(t, "DRAFT_NOT_FOUND", codeName(t, err), "the submitted draft is deleted (§7.3.6 step 10)")
	content, err := e.reads.Version(e.ctx, e.id, e.tender, scope, got.Version.ID)
	require.NoError(t, err)
	assert.Equal(t, "Scope of works without the damages clause.", *content.Content, "the text is stored encrypted as an object")

	assert.Equal(t, []string{"DeliverableMoved", "StageStarted", "DeliverableMoved", "GapOpened", "ContentSubmitted"}, entryTypes(t, e.tender))
	assert.Equal(t, []string{"TenderDeliverableChanged", "TenderDepartmentsChanged", "TenderDeliverableChanged", "TenderGapRaised",
		"TenderSectionSubmitted"}, outboxTypes(t, e.tender.String()))
	var recipients string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload::jsonb -> 'data' ->> 'recipients' FROM outbox_events
		WHERE ordering_key = $1 AND event_type = 'TenderSectionSubmitted'`, e.tender.String()).Scan(&recipients))
	assert.Contains(t, recipients, engDept.String(), "an ordinary Tender names the owning department (§6.2.3.1)")
	assert.Contains(t, recipients, reviewer.String(), "and each step holder")
	assert.NotContains(t, recipients, e.preparator.UserID.String(), "never the actor")

	var gaps int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM gap WHERE section_id = $1 AND source = 'required_fact'
		AND subject_key = 'liquidated_damages' AND state = 'open'`, scope).Scan(&gaps))
	assert.Equal(t, 1, gaps, "a required fact the version does not name raises a gap (§7.3.20 step 14)")

	_, replayed, err = e.svc.SubmitDraft(e.ctx, e.preparator, &write.Key{Value: "submit-1", Fingerprint: "submit-1"}, e.tender, scope,
		svcauth.Submission{SectionRecordVersion: 1, DraftRecordVersion: 1})
	require.NoError(t, err)
	assert.True(t, replayed, "the same key replays the version")

	once, _, err := e.submitDraft(t, method, "Method.", "submit-2")
	require.NoError(t, err)
	assert.Equal(t, authoring.SectionApproved, once.SectionState, "a Section declaring only tier 1 is approved (§7.3.6 step 11)")
	assert.Equal(t, authoring.DeliverableInPreparation, once.DeliverableState)
}

func TestNamingTheFactClosesItsGap(t *testing.T) {
	e := newAuthoringEnv(t)
	scope := e.section(t, "scope")
	_, _, err := e.submitDraft(t, scope, "No damages here.", "submit-1")
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE deliverable SET state = 'in_preparation' WHERE id = $1`, e.deliverable)
	require.NoError(t, err)

	got, _, err := e.submitDraft(t, scope, "Liquidated damages are capped at 10%.", "submit-2")
	require.NoError(t, err)
	assert.Equal(t, 2, got.Version.VersionNo)
	var state, resolution string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text, resolution::text FROM gap WHERE section_id = $1`,
		scope).Scan(&state, &resolution))
	assert.Equal(t, "closed", state)
	assert.Equal(t, "re_extracted", resolution, "a later submission that names the fact closes the gap (§7.3.20 step 14)")
	assert.Contains(t, outboxTypes(t, e.tender.String()), "TenderGapResolved")
}

func TestDraftSubmissionRefusals(t *testing.T) {
	e := newAuthoringEnv(t)
	scope := e.section(t, "scope")
	draft, err := e.svc.SaveDraft(e.ctx, e.preparator, e.tender, scope, "Text.", 0)
	require.NoError(t, err)
	submit := func(id identity.Identity, sectionVersion, draftVersion int64) error {
		_, _, err := e.svc.SubmitDraft(e.ctx, id, &write.Key{Value: uuid.NewString(), Fingerprint: "f"}, e.tender, scope,
			svcauth.Submission{SectionRecordVersion: sectionVersion, DraftRecordVersion: draftVersion})
		return err
	}
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, submit(e.preparator, 1, draft.RecordVersion+1)), "a stale draft (§7.3.6 step 5)")
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, submit(e.preparator, 9, draft.RecordVersion)), "a stale Section (§7.3.6 step 10)")
	other := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: e.preparator.Departments}
	assert.Equal(t, "NOT_STEP_HOLDER", codeName(t, submit(other, 1, draft.RecordVersion)), "the holder of the prepare step (§7.3.6 step 2)")

	require.NoError(t, e.svc.DiscardDraft(e.ctx, e.id, e.tender, scope, draft.RecordVersion))
	assert.Equal(t, "DRAFT_NOT_FOUND", codeName(t, submit(e.preparator, 1, 1)))
}

func TestDraftSubmissionFailsWholeOnAnyDependencyFailure(t *testing.T) {
	e := newAuthoringEnv(t)
	tenant := e.id.TenantID
	scope := e.section(t, "scope")
	f := newArmedFaults(t)
	svc := e.failing(f)
	submit := func(key string, draft int64) func(int) error {
		return func(attempt int) error {
			e.cache.m = map[string][]byte{}
			s, err := e.reads.Section(e.ctx, e.id, e.tender, scope)
			require.NoError(t, err)
			_, _, err = svc.SubmitDraft(e.ctx, e.preparator, &write.Key{Value: fmt.Sprintf("%s-%d", key, attempt), Fingerprint: key}, e.tender, scope,
				svcauth.Submission{SectionRecordVersion: s.RecordVersion, DraftRecordVersion: draft})
			return err
		}
	}

	_, err := e.svc.SaveDraft(e.ctx, e.preparator, e.tender, scope, "Scope of works without the damages clause.", 0)
	require.NoError(t, err)
	failed := sweepInSubtest(t, "first", f, tenant, submit("first", 1))
	for _, call := range []string{"Engine.OpenSteps", "Crypto.Encrypt", "Objects.CompleteUpload", "Store.InsertContentVersion", "Evidence.Append", "Outbox.Enqueue"} {
		assert.Contains(t, failed, call)
	}
	var versions int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM content_version WHERE section_id = $1`, scope).Scan(&versions))
	assert.Equal(t, 1, versions, "the failed runs recorded no version")
	var gaps int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM gap WHERE section_id = $1 AND source = 'required_fact' AND state = 'open'`,
		scope).Scan(&gaps))
	assert.Equal(t, 1, gaps)

	// A second version that names the missing fact closes its gap in the same transaction.
	_, err = admin(t).Exec(context.Background(), `UPDATE deliverable SET state = 'in_preparation' WHERE id = $1`, e.deliverable)
	require.NoError(t, err)
	_, err = e.svc.SaveDraft(e.ctx, e.preparator, e.tender, scope, "Liquidated damages are capped at 10%.", 0)
	require.NoError(t, err)
	failed = sweepInSubtest(t, "second", f, tenant, submit("second", 1))
	assert.Contains(t, failed, "Store.OpenGapsOfSection")
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM gap WHERE section_id = $1 AND state = 'closed'`, scope).Scan(&gaps))
	assert.Equal(t, 1, gaps)

	// A repeat of the key answers from the stored version, whose reads can fail.
	replay := newArmedFaults(t)
	svcR := e.failing(replay)
	var replayed bool
	failed = sweepInSubtest(t, "replay", replay, tenant, func(int) error {
		var err error
		_, replayed, err = svcR.SubmitDraft(e.ctx, e.preparator, &write.Key{Value: fmt.Sprintf("second-%d", len(failed)+1), Fingerprint: "second"}, e.tender, scope,
			svcauth.Submission{SectionRecordVersion: 1, DraftRecordVersion: 1})
		return err
	})
	assert.True(t, replayed)
}

func TestGenerationSubmissionFailsWholeOnAnyDependencyFailure(t *testing.T) {
	e := newAutomationEnv(t, nil)
	tenant := e.id.TenantID
	scope := e.section(t, "scope")
	gid := "assist-" + uuid.NewString()
	require.NoError(t, e.store.UpsertCitation(e.ctx, authoring.Citation{
		TenantID: tenant, GenerationID: gid, SectionID: scope, ArtefactID: "art-9", VersionNo: 2,
	}))
	e.gen.version = portauth.SectionVersion{Text: "Scope with liquidated damages.", Unsupported: 2}
	kti := insertKey(t, tenant, e.tender, 1, keyInfo("noon"))
	f := newArmedFaults(t)
	svc := e.failing(f)
	submit := func(in svcauth.Submission, key string) func(int) error {
		return func(attempt int) error {
			e.cache.m = map[string][]byte{}
			s, err := e.reads.Section(e.ctx, e.id, e.tender, scope)
			require.NoError(t, err)
			in.SectionRecordVersion = s.RecordVersion
			_, _, err = svc.SubmitGeneration(e.ctx, e.preparator, &write.Key{Value: fmt.Sprintf("%s-%d", key, attempt), Fingerprint: key}, e.tender, scope, in)
			return err
		}
	}

	failed := sweepInSubtest(t, "draft", f, tenant, submit(svcauth.Submission{GenerationID: &gid, KTIVersionID: &kti}, "draft"))
	for _, call := range []string{"Store.GenerationRecorded", "Store.Citation", "Generation.SectionVersion", "Reads.LatestKTI", "Store.KTIVersionOfTender", "Crypto.Encrypt",
		"Store.InsertContentVersion", "Evidence.Append"} {
		assert.Contains(t, failed, call)
	}
	var kept *uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT kti_version_id FROM content_version WHERE section_id = $1 AND generation_id = $2`,
		scope, gid).Scan(&kept))
	require.NotNil(t, kept)
	assert.Equal(t, kti, *kept, "a requested key information version of the Tender is kept")

	// An Automation run names its version by the generation's Section version.
	started, _, err := e.start(e.preparator, "run")
	require.NoError(t, err)
	e.gen.version = portauth.SectionVersion{Text: "Method statement."}
	method := e.section(t, "method")
	version := "4"
	run := newArmedFaults(t)
	svcRun := e.failing(run)
	failed = sweepInSubtest(t, "run", run, tenant, func(attempt int) error {
		s, err := e.reads.Section(e.ctx, e.id, e.tender, method)
		require.NoError(t, err)
		_, _, err = svcRun.SubmitGeneration(e.ctx, e.preparator, &write.Key{Value: fmt.Sprintf("run-%d", attempt), Fingerprint: "run"}, e.tender, method,
			svcauth.Submission{SectionRecordVersion: s.RecordVersion, GenerationID: started.GenerationID, GenerationSectionVersion: &version})
		return err
	})
	assert.Contains(t, failed, "Store.RunByGeneration")
	assert.NotContains(t, failed, "Store.Citation", "a run's version needs no citation row")
	e.endRuns(t)
}

func TestGenerationSubmissionRefusals(t *testing.T) {
	e := newAutomationEnv(t, nil)
	scope := e.section(t, "scope")
	gid := "assist-" + uuid.NewString()
	require.NoError(t, e.store.UpsertCitation(e.ctx, authoring.Citation{TenantID: e.id.TenantID, GenerationID: gid, SectionID: scope, ArtefactID: "art-9", VersionNo: 2}))
	submit := func(id identity.Identity, in svcauth.Submission) error {
		in.SectionRecordVersion = 1
		_, _, err := e.svc.SubmitGeneration(e.ctx, id, &write.Key{Value: uuid.NewString(), Fingerprint: "f"}, e.tender, scope, in)
		return err
	}
	outsider := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{finDept: identity.LevelApprover}}
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, submit(outsider, svcauth.Submission{GenerationID: &gid})), "a preparator of the owning department (§7.3.6 step 2)")
	other := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: e.preparator.Departments}
	assert.Equal(t, "NOT_STEP_HOLDER", codeName(t, submit(other, svcauth.Submission{GenerationID: &gid})))

	version := "1"
	unknown := "no-such-generation"
	assert.Equal(t, "GENERATION_VERSION_NOT_FOUND", codeName(t, submit(e.preparator, svcauth.Submission{GenerationID: &unknown, GenerationSectionVersion: &version})),
		"a run's generation that no run holds")
	_, _, err := e.start(e.preparator, "run")
	require.NoError(t, err)
	ofMethod := "of-method-" + uuid.NewString()
	require.NoError(t, e.store.UpsertCitation(e.ctx, authoring.Citation{TenantID: e.id.TenantID, GenerationID: ofMethod, SectionID: e.section(t, "method"), ArtefactID: "art-1", VersionNo: 1}))
	assert.Equal(t, "GENERATION_VERSION_NOT_FOUND", codeName(t, submit(e.preparator, svcauth.Submission{GenerationID: &ofMethod})), "a draft of another Section")
	e.endRuns(t)

	closeTender(t, e.tender)
	assert.Equal(t, "TENDER_CLOSED", codeName(t, submit(e.preparator, svcauth.Submission{GenerationID: &gid})))
}
