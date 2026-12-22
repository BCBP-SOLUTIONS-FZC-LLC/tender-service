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
	"testing"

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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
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

	// A version from a draft carries the current version's citations, and a Key Tender Information version the Tender
	// does not have is recorded as the latest one, here none (§7.3.6 step 8).
	cited, foreign := uuid.New(), uuid.New()
	asReplica(t, `UPDATE content_version SET cited_document_version_ids = ARRAY['`+cited.String()+`'::uuid] WHERE id = '`+once.Version.ID.String()+`'`)
	draft, err := e.svc.SaveDraft(e.ctx, e.preparator, e.tender, method, "Method, revised.", 0)
	require.NoError(t, err)
	s, err := e.reads.Section(e.ctx, e.id, e.tender, method)
	require.NoError(t, err)
	next, _, err := e.svc.SubmitDraft(e.ctx, e.preparator, &write.Key{Value: "submit-3", Fingerprint: "submit-3"}, e.tender, method,
		svcauth.Submission{SectionRecordVersion: s.RecordVersion, DraftRecordVersion: draft.RecordVersion, KTIVersionID: &foreign})
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{cited}, next.Version.CitedDocumentVersions)
	assert.Nil(t, next.Version.KTIVersionID)
}

// submissionHookCrypto runs a hook at its first Encrypt, which a submission calls after its reads and before its
// transaction. The hook runs on the caller's goroutine, so the interleaving it makes is the same on every run.
type submissionHookCrypto struct {
	port.Encrypter
	once sync.Once
	hook func()
	ran  bool
}

func (c *submissionHookCrypto) Encrypt(ctx context.Context, tenantID uuid.UUID, table string, id uuid.UUID, plain []byte) (string, error) {
	c.once.Do(func() {
		c.ran = true
		c.hook()
	})
	return c.Encrypter.Encrypt(ctx, tenantID, table, id, plain)
}

func TestDraftSubmission_DraftChangedAfterTheRead_AnswersTheOutcomeAndRecordsNothing(t *testing.T) {
	cases := []struct {
		name        string
		change      func(e *authoringEnv, scope uuid.UUID, draftVersion int64) error
		wantCode    string
		wantCurrent any
		wantText    string
	}{
		{
			name: "a draft saved again answers 409 with its current version and stays",
			change: func(e *authoringEnv, scope uuid.UUID, draftVersion int64) error {
				_, err := e.svc.SaveDraft(e.ctx, e.preparator, e.tender, scope, "Newer text.", draftVersion)
				return err
			},
			wantCode: "OPTIMISTIC_LOCK_CONFLICT", wantCurrent: int64(2), wantText: "Newer text.",
		},
		{
			name: "a draft discarded answers 404",
			change: func(e *authoringEnv, scope uuid.UUID, draftVersion int64) error {
				return e.svc.DiscardDraft(e.ctx, e.id, e.tender, scope, draftVersion)
			},
			wantCode: "DRAFT_NOT_FOUND",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthoringEnv(t)
			scope := e.section(t, "scope")
			draft, err := e.svc.SaveDraft(e.ctx, e.preparator, e.tender, scope, "First text.", 0)
			require.NoError(t, err)
			s, err := e.reads.Section(e.ctx, e.id, e.tender, scope)
			require.NoError(t, err)
			hooked := &submissionHookCrypto{Encrypter: openCrypto{}, hook: func() { require.NoError(t, tc.change(e, scope, draft.RecordVersion)) }}
			deps := e.deps
			deps.Crypto = hooked

			_, _, err = svcauth.New(deps).SubmitDraft(e.ctx, e.preparator, &write.Key{Value: "race", Fingerprint: "race"}, e.tender, scope,
				svcauth.Submission{SectionRecordVersion: s.RecordVersion, DraftRecordVersion: draft.RecordVersion})

			require.True(t, hooked.ran, "the draft changed between the read and the transaction")
			got, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, tc.wantCode, got.Code.Name())
			assert.Equal(t, tc.wantCurrent, got.Extensions["current_record_version"])
			var versions int
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM content_version WHERE section_id = $1`, scope).Scan(&versions))
			assert.Zero(t, versions, "no version is recorded from a draft the caller did not see")
			if tc.wantText != "" {
				kept, err := e.svc.Draft(e.ctx, e.id, e.tender, scope)
				require.NoError(t, err)
				assert.Equal(t, tc.wantText, kept.Text, "the newer draft is not deleted")
			}
		})
	}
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
	for _, c := range []struct {
		target string
		from   error
		want   string
	}{
		{"Objects.CompleteUpload", errors.New("bucket down"), "OBJECT_STORE_UNAVAILABLE"},
		{"Crypto.Encrypt", errcode.New(errcode.EncryptionUnavailable, ""), "ENCRYPTION_UNAVAILABLE"},
	} {
		named := newArmedFaults(t)
		named.err = c.from
		svcN := e.failing(named)
		err := failNamedCall(t, named, c.target, func() error {
			e.cache.m = map[string][]byte{}
			s, err := e.reads.Section(e.ctx, e.id, e.tender, scope)
			require.NoError(t, err)
			_, _, err = svcN.SubmitDraft(e.ctx, e.preparator, &write.Key{Value: uuid.NewString(), Fingerprint: "named"}, e.tender, scope,
				svcauth.Submission{SectionRecordVersion: s.RecordVersion, DraftRecordVersion: 1})
			return err
		})
		assert.Equal(t, c.want, codeName(t, err), c.target)
	}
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

func TestSubmitGeneration_AutomationRunVersion_RecordsTheCitedVersionsOfItsGroundingReport(t *testing.T) {
	e := newAutomationEnv(t, nil)
	started, _, err := e.start(e.preparator, "run")
	require.NoError(t, err)
	cited := []uuid.UUID{uuid.New(), uuid.New()}
	e.gen.version = portauth.SectionVersion{Text: "Method statement.", Cited: cited}
	method := e.section(t, "method")
	s, err := e.reads.Section(e.ctx, e.id, e.tender, method)
	require.NoError(t, err)
	version := "4"
	_, _, err = e.svc.SubmitGeneration(e.ctx, e.preparator, &write.Key{Value: "cited", Fingerprint: "cited"}, e.tender, method,
		svcauth.Submission{SectionRecordVersion: s.RecordVersion, GenerationID: started.GenerationID, GenerationSectionVersion: &version})
	require.NoError(t, err)
	var got []uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT cited_document_version_ids FROM content_version WHERE section_id = $1 AND generation_section_version = $2`, method, version).Scan(&got))
	assert.ElementsMatch(t, cited, got, "an Automation run's version cites what its grounding report names (§7.3.6 step 7)")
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

// authoringSubmitProfiles answers the pinned profile with err when set, and counts the reads.
type authoringSubmitProfiles struct {
	port.ProfileSource
	err    error
	pinned int
}

func (p *authoringSubmitProfiles) Pinned(ctx context.Context, tenantID uuid.UUID, version string) (profile.Profile, error) {
	p.pinned++
	if p.err != nil {
		return profile.Profile{}, p.err
	}
	return p.ProfileSource.Pinned(ctx, tenantID, version)
}

// authoringSubmitMovesDeliverable moves the Deliverable to In review just before the submission takes its lock, as
// another request that committed in the gap between the pre-check and the lock would (§7.3.6 steps 3 and 10).
type authoringSubmitMovesDeliverable struct {
	portauth.Store
	t           *testing.T
	deliverable uuid.UUID
	moved       int
}

func (s *authoringSubmitMovesDeliverable) LockDeliverable(ctx context.Context, tenantID, tenderID, deliverableID uuid.UUID) (authoring.Deliverable, error) {
	s.moved++
	for _, to := range []string{"in_preparation", "in_review"} {
		_, err := admin(s.t).Exec(context.Background(), `UPDATE deliverable SET state = $2::deliverable_state WHERE id = $1`, s.deliverable, to)
		require.NoError(s.t, err)
	}
	return s.Store.LockDeliverable(ctx, tenantID, tenderID, deliverableID)
}

func authoringSubmitCount(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), query, args...).Scan(&n))
	return n
}

// authoringSubmitFreeSection adds a Section the skeleton did not name: it has no entry key and no type, and a Prepare tier.
func (e *authoringEnv) authoringSubmitFreeSection(t *testing.T) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO section (id, tenant_id, deliverable_id, tender_id, position, title, tiers)
		VALUES ($1, $2, $3, $4, 9, 'Free text', '{1}')`, id, e.id.TenantID, e.deliverable, e.tender)
	require.NoError(t, err)
	return id
}

// authoringSubmitRestricted makes the Tender restricted and answers the caller's grant with grant.
func (e *authoringEnv) authoringSubmitRestricted(t *testing.T, grant access.Grant) *svcauth.Authoring {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	require.NoError(t, err)
	ctrl := gomock.NewController(t)
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	sysDepts.EXPECT().Resolve(gomock.Any(), e.id.TenantID).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().Check(gomock.Any(), e.id.TenantID, e.tender, e.preparator.UserID, gomock.Any()).Return(grant, nil).Times(1)
	deps := e.deps
	deps.Tenders = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(sysDepts, grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(), e.writes, openCrypto{}))
	return svcauth.New(deps)
}

func TestSubmission_TenderNotReachable_RefusesBeforeAnyWrite(t *testing.T) {
	cases := []struct {
		name   string
		status int
		code   string
		call   func(t *testing.T, e *authoringEnv, scope uuid.UUID) error
	}{
		{"an unknown Tender", http.StatusNotFound, "TENDER_NOT_FOUND", func(t *testing.T, e *authoringEnv, scope uuid.UUID) error {
			_, _, err := e.svc.SubmitDraft(e.ctx, e.preparator, &write.Key{Value: uuid.NewString(), Fingerprint: "f"}, uuid.New(), scope,
				svcauth.Submission{SectionRecordVersion: 1, DraftRecordVersion: 1})
			return err
		}},
		{"a Tender of another tenant", http.StatusNotFound, "TENDER_NOT_FOUND", func(t *testing.T, e *authoringEnv, scope uuid.UUID) error {
			tenant, tender := uuid.New(), uuid.New()
			require.NoError(t, insertTender(asTenant(tenant), tenantPool(t, postgres.RoleApp), tender, tenant))
			_, _, err := e.svc.SubmitDraft(e.ctx, e.preparator, &write.Key{Value: uuid.NewString(), Fingerprint: "f"}, tender, scope,
				svcauth.Submission{SectionRecordVersion: 1, DraftRecordVersion: 1})
			return err
		}},
		{"a restricted Tender the caller holds no grant on", http.StatusNotFound, "TENDER_NOT_FOUND", func(t *testing.T, e *authoringEnv, scope uuid.UUID) error {
			_, _, err := e.authoringSubmitRestricted(t, access.Grant{}).SubmitDraft(e.ctx, e.preparator, &write.Key{Value: uuid.NewString(), Fingerprint: "f"},
				e.tender, scope, svcauth.Submission{SectionRecordVersion: 1, DraftRecordVersion: 1})
			return err
		}},
		{"a restricted Tender with a view grant", http.StatusForbidden, "GRANT_LEVEL_INSUFFICIENT", func(t *testing.T, e *authoringEnv, scope uuid.UUID) error {
			_, _, err := e.authoringSubmitRestricted(t, access.Grant{Level: access.LevelView}).SubmitDraft(e.ctx, e.preparator,
				&write.Key{Value: uuid.NewString(), Fingerprint: "f"}, e.tender, scope, svcauth.Submission{SectionRecordVersion: 1, DraftRecordVersion: 1})
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthoringEnv(t)
			scope := e.section(t, "scope")

			err := tc.call(t, e, scope)

			got, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, tc.code, got.Code.Name())
			assert.Equal(t, tc.status, got.Code.Status())
			assert.Zero(t, authoringSubmitCount(t, `SELECT count(*) FROM content_version WHERE section_id = $1`, scope))
		})
	}
}

func TestSubmission_SectionNotOfTheTender_AnswersSectionNotFound(t *testing.T) {
	e := newAuthoringEnv(t)
	scope := e.section(t, "scope")
	var other uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `INSERT INTO tender (id, tenant_id, title, received_at)
		VALUES (gen_random_uuid(), $1, 'Second works', now()) RETURNING id`, e.id.TenantID).Scan(&other))
	cases := []struct {
		name    string
		caller  identity.Identity
		tender  uuid.UUID
		section uuid.UUID
	}{
		{"a Section id no Tender holds", e.preparator, e.tender, uuid.New()},
		{"a Section of another Tender of the tenant", e.id, other, scope},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := e.svc.SubmitDraft(e.ctx, tc.caller, &write.Key{Value: uuid.NewString(), Fingerprint: "f"}, tc.tender, tc.section,
				svcauth.Submission{SectionRecordVersion: 1, DraftRecordVersion: 1})

			got, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, "SECTION_NOT_FOUND", got.Code.Name())
			assert.Equal(t, http.StatusNotFound, got.Code.Status())
		})
	}
}

func TestSubmission_DeliverablePastPreparation_AnswersDeliverableStateConflict(t *testing.T) {
	cases := []struct {
		name   string
		states []string
	}{
		{"in review", []string{"in_preparation", "in_review"}},
		{"approved", []string{"in_preparation", "in_review", "approved"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthoringEnv(t)
			scope := e.section(t, "scope")
			for _, to := range tc.states {
				_, err := admin(t).Exec(context.Background(), `UPDATE deliverable SET state = $2::deliverable_state WHERE id = $1`, e.deliverable, to)
				require.NoError(t, err)
			}

			_, _, err := e.svc.SubmitDraft(e.ctx, e.preparator, &write.Key{Value: uuid.NewString(), Fingerprint: "f"}, e.tender, scope,
				svcauth.Submission{SectionRecordVersion: 1, DraftRecordVersion: 1})

			got, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, "DELIVERABLE_STATE_CONFLICT", got.Code.Name(), "the state is refused before the draft is read")
			assert.Equal(t, http.StatusConflict, got.Code.Status())
			assert.Zero(t, authoringSubmitCount(t, `SELECT count(*) FROM content_version WHERE section_id = $1`, scope))
		})
	}
}

func TestSubmission_DeliverableMovedBeforeTheLock_RefusesAndWritesNothing(t *testing.T) {
	e := newAuthoringEnv(t)
	scope := e.section(t, "scope")
	draft, err := e.svc.SaveDraft(e.ctx, e.preparator, e.tender, scope, "Scope of works.", 0)
	require.NoError(t, err)
	moves := &authoringSubmitMovesDeliverable{Store: e.store, t: t, deliverable: e.deliverable}
	deps := e.deps
	deps.Store = moves
	svc := svcauth.New(deps)

	_, _, err = svc.SubmitDraft(e.ctx, e.preparator, &write.Key{Value: "moved", Fingerprint: "m"}, e.tender, scope,
		svcauth.Submission{SectionRecordVersion: 1, DraftRecordVersion: draft.RecordVersion})

	assert.Equal(t, 1, moves.moved, "the Deliverable moved between the pre-check and the lock")
	got, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, "DELIVERABLE_STATE_CONFLICT", got.Code.Name())
	assert.Equal(t, http.StatusConflict, got.Code.Status())
	assert.Zero(t, authoringSubmitCount(t, `SELECT count(*) FROM content_version WHERE section_id = $1`, scope))
	kept, err := e.svc.Draft(e.ctx, e.id, e.tender, scope)
	require.NoError(t, err)
	assert.Equal(t, "Scope of works.", kept.Text, "the draft stays")
	assert.NotContains(t, outboxTypes(t, e.tender.String()), "TenderSectionSubmitted")
	assert.NotContains(t, entryTypes(t, e.tender), "ContentSubmitted")
}

func TestSubmission_SectionWithNoType_RecordsAVersionWithoutReadingTheProfile(t *testing.T) {
	e := newAuthoringEnv(t)
	profiles := &authoringSubmitProfiles{ProfileSource: e.profiles}
	deps := e.deps
	deps.Profiles = profiles
	e.svc = svcauth.New(deps)
	free := e.authoringSubmitFreeSection(t)

	got, _, err := e.submitDraft(t, free, "Notes with no named fact.", "free-1")

	require.NoError(t, err)
	assert.Equal(t, 1, got.Version.VersionNo)
	assert.Zero(t, profiles.pinned, "a Section with no type needs no required facts")
	assert.Zero(t, authoringSubmitCount(t, `SELECT count(*) FROM gap WHERE section_id = $1`, free), "no fact gap is raised")
}

func TestSubmission_GenerationForASectionWithNoEntryKey_AnswersGenerationVersionNotFound(t *testing.T) {
	e := newAutomationEnv(t, nil)
	free := e.authoringSubmitFreeSection(t)
	gid := "assist-" + uuid.NewString()
	require.NoError(t, e.store.UpsertCitation(e.ctx, authoring.Citation{TenantID: e.id.TenantID, GenerationID: gid, SectionID: free, ArtefactID: "art-9", VersionNo: 1}))

	_, _, err := e.svc.SubmitGeneration(e.ctx, e.preparator, &write.Key{Value: uuid.NewString(), Fingerprint: "f"}, e.tender, free,
		svcauth.Submission{SectionRecordVersion: 1, GenerationID: &gid})

	got, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, "GENERATION_VERSION_NOT_FOUND", got.Code.Name(), "even a citation kept for the Section does not name a version of it")
	assert.Equal(t, http.StatusNotFound, got.Code.Status())
	assert.Zero(t, authoringSubmitCount(t, `SELECT count(*) FROM content_version WHERE section_id = $1`, free))
}

func TestSubmission_GenerationAlreadyRecorded_AnswersGenerationVersionAlreadyRecorded(t *testing.T) {
	e := newAutomationEnv(t, nil)
	scope := e.section(t, "scope")
	gid := "assist-" + uuid.NewString()
	require.NoError(t, e.store.UpsertCitation(e.ctx, authoring.Citation{TenantID: e.id.TenantID, GenerationID: gid, SectionID: scope, ArtefactID: "art-9", VersionNo: 2}))
	e.gen.version = portauth.SectionVersion{Text: "Scope with liquidated damages."}
	submit := func() error {
		_, _, err := e.svc.SubmitGeneration(e.ctx, e.preparator, &write.Key{Value: uuid.NewString(), Fingerprint: "f"}, e.tender, scope,
			svcauth.Submission{SectionRecordVersion: 1, GenerationID: &gid})
		return err
	}
	require.NoError(t, submit())

	err := submit()

	got, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, "GENERATION_VERSION_ALREADY_RECORDED", got.Code.Name())
	assert.Equal(t, http.StatusConflict, got.Code.Status())
	assert.Equal(t, 1, authoringSubmitCount(t, `SELECT count(*) FROM content_version WHERE section_id = $1 AND generation_id = $2`, scope, gid))
}

func TestSubmission_PinnedProfileReadFails_AnswersTheAdapterErrorAndWritesNothing(t *testing.T) {
	e := newAuthoringEnv(t)
	scope := e.section(t, "scope")
	profiles := &authoringSubmitProfiles{ProfileSource: e.profiles, err: errcode.New(errcode.ProfileUnresolvable, "")}
	deps := e.deps
	deps.Profiles = profiles
	failing := svcauth.New(deps)
	draft, err := e.svc.SaveDraft(e.ctx, e.preparator, e.tender, scope, "Scope of works.", 0)
	require.NoError(t, err)
	key := &write.Key{Value: "profile", Fingerprint: "p"}
	in := svcauth.Submission{SectionRecordVersion: 1, DraftRecordVersion: draft.RecordVersion}

	_, _, err = failing.SubmitDraft(e.ctx, e.preparator, key, e.tender, scope, in)

	got, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, "PROFILE_UNRESOLVABLE", got.Code.Name())
	assert.Equal(t, http.StatusServiceUnavailable, got.Code.Status())
	assert.Equal(t, 1, profiles.pinned)
	assert.Zero(t, authoringSubmitCount(t, `SELECT count(*) FROM content_version WHERE section_id = $1`, scope))
	assert.NotContains(t, entryTypes(t, e.tender), "ContentSubmitted")
	retried, replayed, err := e.svc.SubmitDraft(e.ctx, e.preparator, key, e.tender, scope, in)
	require.NoError(t, err, "the refused key was not consumed")
	assert.False(t, replayed)
	assert.Equal(t, 1, retried.Version.VersionNo)
}

func TestSubmission_ContentSubmittedEntry_NamesTheDraftVersionOnlyForADraft(t *testing.T) {
	e := newAutomationEnv(t, nil)
	scope, method := e.section(t, "scope"), e.section(t, "method")
	_, _, err := e.submitDraft(t, scope, "Scope of works without the damages clause.", "draft-1")
	require.NoError(t, err)
	gid := "assist-" + uuid.NewString()
	require.NoError(t, e.store.UpsertCitation(e.ctx, authoring.Citation{TenantID: e.id.TenantID, GenerationID: gid, SectionID: method, ArtefactID: "art-9", VersionNo: 2}))
	e.gen.version = portauth.SectionVersion{Text: "Method from the assistant."}
	s, err := e.reads.Section(e.ctx, e.id, e.tender, method)
	require.NoError(t, err)
	_, _, err = e.svc.SubmitGeneration(e.ctx, e.preparator, &write.Key{Value: "generation-1", Fingerprint: "g"}, e.tender, method,
		svcauth.Submission{SectionRecordVersion: s.RecordVersion, GenerationID: &gid})
	require.NoError(t, err)
	facts := func(section uuid.UUID) map[string]any {
		var raw []byte
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload FROM evidence_log WHERE chain_key = $1
			AND entry_type = 'ContentSubmitted' AND payload ->> 'section_id' = $2`, e.tender, section.String()).Scan(&raw))
		var out map[string]any
		require.NoError(t, json.Unmarshal(raw, &out))
		return out
	}

	fromDraft, fromGeneration := facts(scope), facts(method)

	assert.EqualValues(t, 1, fromDraft["draft_record_version"])
	assert.Nil(t, fromDraft["generation_id"])
	assert.NotContains(t, fromGeneration, "draft_record_version")
	assert.Equal(t, gid, fromGeneration["generation_id"])
}

func TestSubmissionRoute_GenerationIDLength_AcceptsSixtyFourAndRefusesSixtyFive(t *testing.T) {
	e := newAuthHTTP(t)
	scope := e.section(t, "scope")
	submit := e.path("sections", scope.String(), "versions")
	request := func(id string) map[string]any {
		return map[string]any{"source": "generation", "section_record_version": e.sectionRV(t, scope), "generation_id": id}
	}

	e.api.keyed(e.preparator, http.MethodPost, submit, request(strings.Repeat("g", 64))).refused(t, http.StatusNotFound, "GENERATION_VERSION_NOT_FOUND")
	long := e.api.keyed(e.preparator, http.MethodPost, submit, request(strings.Repeat("g", 65)))

	long.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	problems, _ := long.JSON(t)["validationErrors"].([]any)
	require.Len(t, problems, 1)
	assert.Equal(t, "generation_id", problems[0].(map[string]any)["field"])
}

func TestSubmissionRoute_FieldsOfTheOtherSource_AreIgnored(t *testing.T) {
	e := newAuthHTTP(t)
	scope, method := e.section(t, "scope"), e.section(t, "method")

	draft := e.api.do(e.preparator, http.MethodPut, e.path("sections", scope.String(), "draft"), map[string]any{"text": "Scope of works.", "record_version": 0}).
		ok(t, http.StatusOK).JSON(t)
	fromDraft := e.api.keyed(e.preparator, http.MethodPost, e.path("sections", scope.String(), "versions"), map[string]any{
		"source": "draft", "section_record_version": e.sectionRV(t, scope), "draft_record_version": draft["record_version"], "generation_id": "assist-ignored",
	}).ok(t, http.StatusCreated).JSON(t)
	assert.Nil(t, fromDraft["content_version"].(map[string]any)["generation_id"], "a draft submission records no generation")

	gid := "assist-" + uuid.NewString()
	require.NoError(t, e.store.UpsertCitation(e.ctx, authoring.Citation{TenantID: e.id.TenantID, GenerationID: gid, SectionID: method, ArtefactID: "art-9", VersionNo: 2}))
	e.gen.version = portauth.SectionVersion{Text: "Method from the assistant."}
	e.api.do(e.preparator, http.MethodPut, e.path("sections", method.String(), "draft"), map[string]any{"text": "A draft left alone.", "record_version": 0}).
		ok(t, http.StatusOK)
	fromGeneration := e.api.keyed(e.preparator, http.MethodPost, e.path("sections", method.String(), "versions"), map[string]any{
		"source": "generation", "section_record_version": e.sectionRV(t, method), "generation_id": gid, "draft_record_version": 99,
	}).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, gid, fromGeneration["content_version"].(map[string]any)["generation_id"])
	kept := e.api.do(e.preparator, http.MethodGet, e.path("sections", method.String(), "draft"), nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "A draft left alone.", kept["text"], "a generation submission neither reads nor deletes the draft")
}

// authoringSubmitHookCrypto runs a hook at its first Encrypt, which a draft submission calls after reading the draft and
// before its transaction. The hook runs on the caller's goroutine, so the interleaving is the same on every run.
type authoringSubmitHookCrypto struct {
	port.Encrypter
	once sync.Once
	hook func()
	ran  bool
}

func (c *authoringSubmitHookCrypto) Encrypt(ctx context.Context, tenantID uuid.UUID, table string, id uuid.UUID, plain []byte) (string, error) {
	c.once.Do(func() {
		c.ran = true
		c.hook()
	})
	return c.Encrypter.Encrypt(ctx, tenantID, table, id, plain)
}

func TestSubmitDraft_DraftChangedAfterTheRead_AnswersTheOutcomeAndRecordsNothing(t *testing.T) {
	cases := []struct {
		name        string
		change      func(e *authoringEnv, scope uuid.UUID, draftVersion int64) error
		wantCode    string
		wantCurrent any
		wantText    string
	}{
		{
			name: "a draft saved again answers 409 with its current version and stays",
			change: func(e *authoringEnv, scope uuid.UUID, draftVersion int64) error {
				_, err := e.svc.SaveDraft(e.ctx, e.preparator, e.tender, scope, "Newer text.", draftVersion)
				return err
			},
			wantCode: "OPTIMISTIC_LOCK_CONFLICT", wantCurrent: int64(2), wantText: "Newer text.",
		},
		{
			name: "a draft discarded answers 404",
			change: func(e *authoringEnv, scope uuid.UUID, draftVersion int64) error {
				return e.svc.DiscardDraft(e.ctx, e.id, e.tender, scope, draftVersion)
			},
			wantCode: "DRAFT_NOT_FOUND",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthoringEnv(t)
			scope := e.section(t, "scope")
			draft, err := e.svc.SaveDraft(e.ctx, e.preparator, e.tender, scope, "First text.", 0)
			require.NoError(t, err)
			s, err := e.reads.Section(e.ctx, e.id, e.tender, scope)
			require.NoError(t, err)
			hooked := &authoringSubmitHookCrypto{Encrypter: openCrypto{}, hook: func() { require.NoError(t, tc.change(e, scope, draft.RecordVersion)) }}
			deps := e.deps
			deps.Crypto = hooked

			_, _, err = svcauth.New(deps).SubmitDraft(e.ctx, e.preparator, &write.Key{Value: "race", Fingerprint: "race"}, e.tender, scope,
				svcauth.Submission{SectionRecordVersion: s.RecordVersion, DraftRecordVersion: draft.RecordVersion})

			require.True(t, hooked.ran, "the draft changed between the read and the transaction")
			got, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, tc.wantCode, got.Code.Name())
			assert.Equal(t, tc.wantCurrent, got.Extensions["current_record_version"])
			var versions int
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM content_version WHERE section_id = $1`, scope).Scan(&versions))
			assert.Zero(t, versions, "no version is recorded from a draft the caller did not see")
			if tc.wantText != "" {
				kept, err := e.svc.Draft(e.ctx, e.id, e.tender, scope)
				require.NoError(t, err)
				assert.Equal(t, tc.wantText, kept.Text, "the newer draft is not deleted")
			}
		})
	}
}

func TestSubmissionRoute_AbandonedOrTierlessSection_Returns409AndRecordsNothing(t *testing.T) {
	cases := []struct {
		name   string
		change string
	}{
		{"an abandoned Section", `UPDATE section SET state = 'abandoned' WHERE id = $1`},
		{"a Section that declares no tier", `UPDATE section SET tiers = '{}' WHERE id = $1`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			scope := e.section(t, "scope")
			draft := e.api.do(e.preparator, http.MethodPut, e.path("sections", scope.String(), "draft"), map[string]any{"text": "Scope.", "record_version": 0}).
				ok(t, http.StatusOK).JSON(t)
			_, err := admin(t).Exec(context.Background(), tc.change, scope)
			require.NoError(t, err)

			e.api.keyed(e.preparator, http.MethodPost, e.path("sections", scope.String(), "versions"), map[string]any{
				"source": "draft", "section_record_version": e.sectionRV(t, scope), "draft_record_version": draft["record_version"],
			}).refused(t, http.StatusConflict, "SECTION_STATE_CONFLICT")

			var versions int
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM content_version WHERE section_id = $1`, scope).Scan(&versions))
			assert.Zero(t, versions)
		})
	}
}

func TestSubmitDraft_SectionAbandonedAfterTheStateCheck_AnswersOptimisticLockConflictAndRecordsNothing(t *testing.T) {
	e := newAuthoringEnv(t)
	scope := e.section(t, "scope")
	draft, err := e.svc.SaveDraft(e.ctx, e.preparator, e.tender, scope, "First text.", 0)
	require.NoError(t, err)
	s, err := e.reads.Section(e.ctx, e.id, e.tender, scope)
	require.NoError(t, err)
	hooked := &authoringSubmitHookCrypto{Encrypter: openCrypto{}, hook: func() {
		_, err := admin(t).Exec(context.Background(), `UPDATE section SET state = 'abandoned' WHERE id = $1`, scope)
		require.NoError(t, err)
	}}
	deps := e.deps
	deps.Crypto = hooked

	_, _, err = svcauth.New(deps).SubmitDraft(e.ctx, e.preparator, &write.Key{Value: "abandon-race", Fingerprint: "abandon-race"}, e.tender, scope,
		svcauth.Submission{SectionRecordVersion: s.RecordVersion, DraftRecordVersion: draft.RecordVersion})

	require.True(t, hooked.ran, "the Section was abandoned between the state check and the lock")
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err), "abandoning bumps the Section's record version")
	var versions int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM content_version WHERE section_id = $1`, scope).Scan(&versions))
	assert.Zero(t, versions, "no version is stored on an abandoned Section")
}

func TestSubmitGeneration_SameKeyRaced_LoserAnswersTheFirstVersion(t *testing.T) {
	e := newAutomationEnv(t, nil)
	scope := e.section(t, "scope")
	gid := "assist-" + uuid.NewString()
	require.NoError(t, e.store.UpsertCitation(e.ctx, authoring.Citation{
		TenantID: e.id.TenantID, GenerationID: gid, SectionID: scope, ArtefactID: "art-9", VersionNo: 2,
	}))
	e.gen.version = portauth.SectionVersion{Text: "Scope with liquidated damages."}
	barrier := newAuthoringReplayCrypto("content_version")
	d := e.deps
	d.Crypto = barrier
	svc := svcauth.New(d)
	s, err := e.reads.Section(e.ctx, e.id, e.tender, scope)
	require.NoError(t, err)
	key := &write.Key{Value: "raced-generation", Fingerprint: "raced-generation"}

	answers := make([]svcauth.Submitted, 2)
	replays := make([]bool, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range answers {
		wg.Go(func() {
			answers[i], replays[i], errs[i] = svc.SubmitGeneration(e.ctx, e.preparator, key, e.tender, scope,
				svcauth.Submission{SectionRecordVersion: s.RecordVersion, GenerationID: &gid})
		})
	}
	wg.Wait()

	require.GreaterOrEqual(t, barrier.reached(), 2, "both requests passed the replay check before either wrote")
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	assert.NotEqual(t, uuid.Nil, answers[0].Version.ID)
	assert.Equal(t, answers[0].Version.ID, answers[1].Version.ID, "the loser answers the version the winner recorded")
	assert.Equal(t, 1, count([]string{fmt.Sprint(replays[0]), fmt.Sprint(replays[1])}, "true"), "exactly one request is a replay")
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM content_version WHERE section_id = $1 AND generation_id = $2`, scope, gid).Scan(&n))
	assert.Equal(t, 1, n, "the key wrote once")
}
