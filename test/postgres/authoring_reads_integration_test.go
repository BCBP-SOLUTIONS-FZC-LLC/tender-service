//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"io"
	"testing"
	"testing/iotest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

type readsEnv struct {
	*assignEnv
	reads       *svcauth.Reads
	deps        svcauth.ReadsDeps
	objects     *memObjects
	grants      *mocks.MockGrants
	stage       uuid.UUID
	instance    uuid.UUID
	deliverable uuid.UUID
}

func newReadsEnv(t *testing.T) *readsEnv {
	t.Helper()
	e := newAssignEnv(t)
	var ok error
	e.engine.every = &ok
	got, _, err := e.run("assign")
	require.NoError(t, err)
	var deliverable uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT id FROM deliverable WHERE stage_id = $1`, got.Stage.ID).Scan(&deliverable))

	ctrl := gomock.NewController(t)
	crypto := mocks.NewMockEncrypter(ctrl)
	crypto.EXPECT().Decrypt(gomock.Any(), e.id.TenantID, gomock.Any()).Return([][]byte{[]byte("Our method statement.")}, nil).AnyTimes()
	prof, err := profile.Parse([]byte(assignmentProfile))
	require.NoError(t, err)
	profiles := mocks.NewMockProfileSource(ctrl)
	profiles.EXPECT().Latest(gomock.Any(), e.id.TenantID).Return(prof, nil).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	objects := &memObjects{objects: map[string][]byte{}, uploads: map[string]map[int32][]byte{}}
	pool := tenantPool(t, postgres.RoleApp)
	deps := svcauth.ReadsDeps{
		Store: pgauth.NewStore(pool), Tenders: svclc.NewGate(e.tenders), Engine: e.engine, Grants: grants, Profiles: profiles,
		Objects: objects, Crypto: crypto,
	}
	reads := svcauth.NewReads(deps)
	return &readsEnv{assignEnv: e, reads: reads, deps: deps, objects: objects, grants: grants, stage: got.Stage.ID, instance: *got.Stage.InstanceID,
		deliverable: deliverable}
}

func (e *readsEnv) section(t *testing.T, entry string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT id FROM section WHERE deliverable_id = $1 AND skeleton_entry_key = $2`,
		e.deliverable, entry).Scan(&id))
	return id
}

// version records a content version of a Section with the given author, as a submission would.
func (e *readsEnv) version(t *testing.T, section uuid.UUID, fileName *string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	key := authoring.ContentObjectKey(e.id.TenantID, section, id)
	e.objects.put(key, []byte("vault:v1:ciphertext"))
	_, err := admin(t).Exec(context.Background(), `INSERT INTO content_version (id, tenant_id, section_id, version_no, object_key, content_hash,
		author_subject_id, file_name, media_type, cited_document_version_ids) VALUES ($1, $2, $3, 1, $4, 'h', $5, $6, $7, $8)`,
		id, e.id.TenantID, section, key, e.id.UserID, fileName, map[bool]*string{true: new("application/pdf"), false: nil}[fileName != nil],
		[]uuid.UUID{uuid.New()})
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE section SET state = 'drafting', tier_reached = 1, current_content_version_id = $2 WHERE id = $1`,
		section, id)
	require.NoError(t, err)
	return id
}

func TestDeliverableAndSectionReads(t *testing.T) {
	e := newReadsEnv(t)
	scope := e.section(t, "scope")
	v := e.version(t, scope, nil)
	_, err := admin(t).Exec(context.Background(), `INSERT INTO section_draft (tenant_id, section_id, saved_by_subject_id, protected)
		VALUES ($1, $2, $3, 'p')`, e.id.TenantID, scope, e.id.UserID)
	require.NoError(t, err)
	holder := uuid.New()
	e.engine.steps = []portlc.Step{{ID: uuid.New(), InstanceID: e.instance, NodeKey: "Eng/Prep", Status: "READY", Holders: []uuid.UUID{holder}}}

	page, err := e.reads.Deliverables(e.ctx, e.id, e.tender, portauth.DeliverableFilter{Limit: 50})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, map[authoring.SectionState]int{authoring.SectionNotStarted: 1, authoring.SectionDrafting: 1}, page.Items[0].Counts)
	none := authoring.DeliverableApproved
	empty, err := e.reads.Deliverables(e.ctx, e.id, e.tender, portauth.DeliverableFilter{Limit: 50, State: &none})
	require.NoError(t, err)
	assert.Empty(t, empty.Items, "the state filter applies")

	d, err := e.reads.Deliverable(e.ctx, e.id, e.tender, e.deliverable)
	require.NoError(t, err)
	assert.True(t, d.StepKnown)
	require.NotNil(t, d.Step)
	assert.Equal(t, authoring.TierPrepare, d.Step.Tier, "the current step is read from the engine (§7.3.5 step 3)")
	assert.Equal(t, []uuid.UUID{holder}, d.Step.Assignees)
	assert.Nil(t, d.NewerProfileVersion)
	assert.Equal(t, svcauth.GradeNotComputed, d.Grade)
	_, err = e.reads.Deliverable(e.ctx, e.id, e.tender, uuid.New())
	assert.Equal(t, "DELIVERABLE_NOT_FOUND", codeName(t, err))

	sections, err := e.reads.Sections(e.ctx, e.id, e.tender, e.deliverable, 0, 1)
	require.NoError(t, err)
	require.Len(t, sections.Items, 1)
	assert.Equal(t, scope, sections.Items[0].ID)
	assert.True(t, sections.Items[0].HasDraft)
	require.NotNil(t, sections.Items[0].Current)
	assert.Equal(t, v, sections.Items[0].Current.ID)
	require.NotNil(t, sections.Next, "one Section per page leaves the second for the next")

	s, err := e.reads.Section(e.ctx, e.id, e.tender, scope)
	require.NoError(t, err)
	assert.True(t, s.TwoPersonRule, "a tenant with no settings row has the rule on (§7.3.24 rule 1)")
	assert.True(t, s.CallerExcluded, "the author is excluded from the review tier (§7.3.24 step 6)")
	_, err = e.reads.Section(e.ctx, e.id, e.tender, uuid.New())
	assert.Equal(t, "SECTION_NOT_FOUND", codeName(t, err))

	versions, err := e.reads.Versions(e.ctx, e.id, e.tender, scope, 1<<30, 50)
	require.NoError(t, err)
	require.Len(t, versions.Items, 1)
	assert.Equal(t, authoring.SectionDrafting, versions.Items[0].SectionState)
	content, err := e.reads.Version(e.ctx, e.id, e.tender, scope, v)
	require.NoError(t, err)
	require.NotNil(t, content.Content)
	assert.Equal(t, "Our method statement.", *content.Content, "a text version is returned inline (§7.3.5 step 6)")
	assert.Nil(t, content.DownloadURL)
	_, err = e.reads.Version(e.ctx, e.id, e.tender, scope, uuid.New())
	assert.Equal(t, "CONTENT_VERSION_NOT_FOUND", codeName(t, err))
}

func TestFileVersionReadIsAPresignedLink(t *testing.T) {
	e := newReadsEnv(t)
	method := e.section(t, "method")
	v := e.version(t, method, new("programme.xlsx"))
	content, err := e.reads.Version(e.ctx, e.id, e.tender, method, v)
	require.NoError(t, err)
	require.NotNil(t, content.DownloadURL, "a file version is a presigned download link (§7.3.5 step 6)")
	assert.Nil(t, content.Content)
	require.NotNil(t, content.ExpiresAt)
}

func TestWorkList(t *testing.T) {
	e := newReadsEnv(t)
	_, err := admin(t).Exec(context.Background(), `UPDATE deliverable SET state = 'in_preparation' WHERE id = $1`, e.deliverable)
	require.NoError(t, err)
	e.engine.steps = []portlc.Step{
		{ID: uuid.New(), InstanceID: e.instance, NodeKey: "Eng/Prep", Status: "READY", Holders: []uuid.UUID{e.id.UserID}},
		{ID: uuid.New(), InstanceID: e.instance, NodeKey: "Eng/Review", Status: "READY", Holders: []uuid.UUID{e.id.UserID}},
	}

	page, err := e.reads.WorkItems(e.ctx, e.id, 0, uuid.Nil, 50)
	require.NoError(t, err)
	assert.Equal(t, svcauth.WorkSourceEngine, page.Source)
	require.Len(t, page.Items, 1, "a step whose tier does not match the Deliverable's state is left out (§7.3.11 step 2)")
	assert.Equal(t, authoring.TierPrepare, page.Items[0].Step)
	assert.True(t, page.Items[0].HolderVerified)
	assert.Equal(t, 1, page.Items[0].SectionsNeedingAction, "the mandatory Section not yet submitted")

	e.engine.down = true
	member := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{engDept: identity.LevelPreparator}}
	page, err = e.reads.WorkItems(e.ctx, member, authoring.TierPrepare, uuid.Nil, 50)
	require.NoError(t, err)
	assert.Equal(t, svcauth.WorkSourceDepartment, page.Source, "a failed engine read answers from the caller's departments (§7.3.11 step 6)")
	require.Len(t, page.Items, 1)
	assert.False(t, page.Items[0].HolderVerified)

	e.engine.down = false
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	require.NoError(t, err)
	e.grants.EXPECT().BatchCheck(gomock.Any(), e.id.TenantID, gomock.Any()).Return([]access.Grant{{Level: access.LevelView}}, nil)
	page, err = e.reads.WorkItems(e.ctx, e.id, 0, uuid.Nil, 50)
	require.NoError(t, err)
	assert.Empty(t, page.Items, "a restricted Tender needs a grant at the step's level (§7.3.11 step 3)")
}

func TestAuthoringStoreReadsKeyTermsDependence(t *testing.T) {
	e := newReadsEnv(t)
	scope := e.section(t, "scope")
	e.version(t, scope, nil)
	older, newer := uuid.New(), uuid.New()
	for i, id := range []uuid.UUID{older, newer} {
		_, err := admin(t).Exec(context.Background(), `INSERT INTO kti_version (id, tenant_id, tender_id, version_no, profile_version, protected)
			VALUES ($1, $2, $3, $4, '7', 'p')`, id, e.id.TenantID, e.tender, i+1)
		require.NoError(t, err)
	}
	written := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO content_version (id, tenant_id, section_id, version_no, object_key, content_hash,
		author_subject_id, kti_version_id, cited_document_version_ids) VALUES ($1, $2, $3, 2, $4, 'h', $5, $6, $7)`,
		written, e.id.TenantID, scope, "content/"+written.String(), e.id.UserID, older, []uuid.UUID{})
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE section SET current_content_version_id = $2 WHERE id = $1`, scope, written)
	require.NoError(t, err)
	store := pgauth.NewStore(tenantPool(t, postgres.RoleApp))

	found, err := store.KTIVersionOfTender(e.ctx, e.id.TenantID, e.tender, older)
	require.NoError(t, err)
	assert.True(t, found)
	found, err = store.KTIVersionOfTender(e.ctx, e.id.TenantID, uuid.New(), older)
	require.NoError(t, err)
	assert.False(t, found, "a version of another Tender is not this Tender's")

	dependent, err := store.SectionsWrittenAgainst(e.ctx, e.id.TenantID, e.tender, older)
	require.NoError(t, err)
	assert.True(t, dependent, "a Section's current version was written against it")
	dependent, err = store.SectionsWrittenAgainst(e.ctx, e.id.TenantID, e.tender, newer)
	require.NoError(t, err)
	assert.False(t, dependent)

	stale, err := store.StaleSections(e.ctx, e.id.TenantID, e.tender, newer)
	require.NoError(t, err)
	assert.Equal(t, map[uuid.UUID]int{e.deliverable: 1}, stale, "one Section of the Deliverable predates the latest extraction")
	stale, err = store.StaleSections(e.ctx, e.id.TenantID, e.tender, older)
	require.NoError(t, err)
	assert.Empty(t, stale)

	latest, err := store.LatestKTI(e.ctx, e.id.TenantID, e.tender)
	require.NoError(t, err)
	require.NotNil(t, latest)
	assert.Equal(t, newer, *latest, "the highest version number is the latest")
}

func TestAuthoringStoreKeepsOneLiveRunPerDeliverable(t *testing.T) {
	e := newReadsEnv(t)
	store := pgauth.NewStore(tenantPool(t, postgres.RoleApp))
	run := func() authoring.Run {
		return authoring.Run{ID: uuid.New(), TenantID: e.id.TenantID, DeliverableID: e.deliverable, StartedBy: e.id.UserID,
			StarterRoles: []string{identity.RoleTenderAdmin}, StarterDepartments: map[uuid.UUID]identity.Level{uuid.New(): identity.LevelReviewer},
			Plan: "pro", FeatureFlags: []string{"assist"}, Residency: "eu", PrincipalID: uuid.New()}
	}

	first, err := store.InsertRun(e.ctx, run())
	require.NoError(t, err)
	live, err := store.LiveRunID(e.ctx, e.id.TenantID, e.deliverable)
	require.NoError(t, err)
	require.NotNil(t, live)
	assert.Equal(t, first.ID, *live)

	runs, err := store.Runs(e.ctx, e.id.TenantID, e.deliverable, uuid.Nil, 10)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.Equal(t, first.ID, runs[0].ID)
	later, err := store.Runs(e.ctx, e.id.TenantID, e.deliverable, first.ID, 10)
	require.NoError(t, err)
	assert.Empty(t, later, "paging resumes after the given run")

	_, err = store.InsertRun(e.ctx, run())
	assert.ErrorIs(t, err, authoring.ErrRunLive, "a Deliverable has one live run")

	refs, err := pgauth.NewStore(tenantPool(t, postgres.RoleLoop)).ClaimUnappliedSteps(context.Background(), time.Minute, 0)
	require.NoError(t, err)
	assert.Empty(t, refs, "a batch of none claims none")
}

func TestAuthoringStoreAnswersNothingForAnUnknownVendorOrPackage(t *testing.T) {
	e := newReadsEnv(t)
	store := pgauth.NewStore(tenantPool(t, postgres.RoleApp))
	vendor := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO vendor_copy (id, tenant_id, name, source_version, restore_epoch)
		VALUES ($1, $2, 'Acme Civil', 1, 0)`, vendor, e.id.TenantID)
	require.NoError(t, err)
	pkg := uuid.New()
	_, err = admin(t).Exec(context.Background(), `INSERT INTO package (id, tenant_id, tender_id, ordinal, name, owning_department_id)
		VALUES ($1, $2, $3, 1, 'Civil works', $4)`, pkg, e.id.TenantID, e.tender, uuid.New())
	require.NoError(t, err)

	present, err := store.VendorExists(e.ctx, e.id.TenantID, vendor)
	require.NoError(t, err)
	assert.True(t, present)
	present, err = store.VendorExists(e.ctx, e.id.TenantID, uuid.New())
	require.NoError(t, err)
	assert.False(t, present)

	present, err = store.PackageOfTender(e.ctx, e.id.TenantID, e.tender, pkg)
	require.NoError(t, err)
	assert.True(t, present)
	present, err = store.PackageOfTender(e.ctx, e.id.TenantID, uuid.New(), pkg)
	require.NoError(t, err)
	assert.False(t, present, "a Package of another Tender is not this Tender's")
}

// faultyReadsDeps wraps every dependency of the Reads service, so that the armed call fails.
func faultyReadsDeps(f *armedFaults, d svcauth.ReadsDeps) svcauth.ReadsDeps {
	c := f.ctrl
	d.Store = faulty[portauth.ReadStore](f, "Store", authoringmocks.NewMockReadStore(c), d.Store)
	d.Tenders = faulty[portlc.TenderAccess](f, "Tenders", lifecyclemocks.NewMockTenderAccess(c), d.Tenders)
	d.Engine = faulty[portlc.WorkflowEngine](f, "Engine", lifecyclemocks.NewMockWorkflowEngine(c), d.Engine)
	d.Grants = faulty[port.Grants](f, "Grants", mocks.NewMockGrants(c), d.Grants)
	d.Profiles = faulty[port.ProfileSource](f, "Profiles", mocks.NewMockProfileSource(c), d.Profiles)
	d.Objects = faulty[port.ObjectStore](f, "Objects", mocks.NewMockObjectStore(c), d.Objects)
	d.Crypto = faulty[port.Encrypter](f, "Crypto", mocks.NewMockEncrypter(c), d.Crypto)
	return d
}

// cloneDeliverable copies the Deliverable of the environment under another key, with no Sections.
func (e *readsEnv) cloneDeliverable(t *testing.T, key string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, package_id, deliverable_key, title,
		skeleton_key, profile_version, eligibility, native_file, owning_department_id, contributing_department_ids, prepare_node_key,
		review_node_key, approve_node_key, state)
		SELECT $2, tenant_id, tender_id, stage_id, package_id, $3, title, skeleton_key, profile_version, eligibility, native_file,
		       owning_department_id, contributing_department_ids, prepare_node_key, review_node_key, approve_node_key, state
		FROM deliverable WHERE id = $1`, e.deliverable, id, key)
	require.NoError(t, err)
	return id
}

func TestAuthoringReadsFailWholeOnAnyDependencyFailure(t *testing.T) {
	e := newReadsEnv(t)
	tenant := e.id.TenantID
	scope := e.section(t, "scope")
	text := e.version(t, scope, nil)
	file := uuid.New()
	fileKey := authoring.ContentObjectKey(tenant, scope, file)
	e.objects.put(fileKey, []byte("vault:v1:ciphertext"))
	_, err := admin(t).Exec(context.Background(), `INSERT INTO content_version (id, tenant_id, section_id, version_no, object_key, content_hash,
		author_subject_id, file_name, media_type, cited_document_version_ids) VALUES ($1, $2, $3, 2, $4, 'h2', $5, 'programme.xlsx', 'application/pdf', '{}')`,
		file, tenant, scope, fileKey, e.id.UserID)
	require.NoError(t, err)
	insertKey(t, tenant, e.tender, 1, keyInfo("15 January"))
	other := e.cloneDeliverable(t, "second")
	holder := uuid.New()
	e.engine.steps = []portlc.Step{{ID: uuid.New(), InstanceID: e.instance, NodeKey: "Eng/Prep", Status: "READY", Holders: []uuid.UUID{holder}}}

	// The step, the newer profile and the engine's open tasks are read for the caller without failing the read.
	fr := newArmedFaults(t)
	fr.spare("Store.StageInstance", "Engine.OpenSteps", "Profiles.Latest")
	reads := svcauth.NewReads(faultyReadsDeps(fr, e.deps))

	var deliverables svcauth.DeliverablePage
	failed := sweepInSubtest(t, "deliverables", fr, tenant, func(int) error {
		var err error
		deliverables, err = reads.Deliverables(e.ctx, e.id, e.tender, portauth.DeliverableFilter{Limit: 1})
		return err
	})
	assert.Contains(t, failed, "Store.SectionCounts")
	require.Len(t, deliverables.Items, 1)
	require.NotNil(t, deliverables.Next, "a second Deliverable follows the first")

	var detail svcauth.DeliverableDetail
	failed = sweepInSubtest(t, "deliverable", fr, tenant, func(int) error {
		var err error
		detail, err = reads.Deliverable(e.ctx, e.id, e.tender, e.deliverable)
		return err
	})
	assert.Contains(t, failed, "Store.LiveRunID")
	assert.Contains(t, failed, "Store.LatestKTI")
	assert.Contains(t, failed, "Store.StaleSections")
	assert.True(t, detail.StepKnown)
	for i, target := range []string{"Store.StageInstance", "Engine.OpenSteps"} {
		ft := newArmedFaults(t)
		ft.spare([]string{"Store.StageInstance"}[:i]...)
		err := failNamedCall(t, ft, target, func() error {
			var err error
			detail, err = svcauth.NewReads(faultyReadsDeps(ft, e.deps)).Deliverable(e.ctx, e.id, e.tender, e.deliverable)
			return err
		})
		require.NoError(t, err, target)
		assert.False(t, detail.StepKnown, "a failed %s leaves the step unknown and fails nothing else", target)
		assert.Nil(t, detail.Step)
	}
	fp := newArmedFaults(t)
	fp.spare("Store.StageInstance", "Engine.OpenSteps")
	err = failNamedCall(t, fp, "Profiles.Latest", func() error {
		var err error
		detail, err = svcauth.NewReads(faultyReadsDeps(fp, e.deps)).Deliverable(e.ctx, e.id, e.tender, e.deliverable)
		return err
	})
	require.NoError(t, err)
	assert.Nil(t, detail.NewerProfileVersion)
	_, err = admin(t).Exec(context.Background(), `UPDATE deliverable SET stage_id = $2 WHERE id = $1`, other, insertStage(t, tenant, e.tender, "generic", false))
	require.NoError(t, err)
	detail, err = reads.Deliverable(e.ctx, e.id, e.tender, other)
	require.NoError(t, err)
	assert.True(t, detail.StepKnown, "a Stage with no workflow instance has no open task, and that is known")
	assert.Nil(t, detail.Step)

	var sections svcauth.SectionPage
	failed = sweepInSubtest(t, "sections", fr, tenant, func(int) error {
		var err error
		sections, err = reads.Sections(e.ctx, e.id, e.tender, e.deliverable, 0, 1)
		return err
	})
	for _, name := range []string{"Store.ContentVersionsByID", "Store.OpenCommentCounts", "Store.OpenGapCounts", "Store.SectionsWithDraft", "Store.LatestKTI"} {
		assert.Contains(t, failed, name)
	}
	require.Len(t, sections.Items, 1)
	failed = sweepInSubtest(t, "section", fr, tenant, func(int) error {
		_, err := reads.Section(e.ctx, e.id, e.tender, scope)
		return err
	})
	for _, name := range []string{"Store.Outcomes", "Store.TwoPersonRule", "Store.EarlierActors"} {
		assert.Contains(t, failed, name)
	}
	var versions svcauth.VersionPage
	failed = sweepInSubtest(t, "versions", fr, tenant, func(int) error {
		var err error
		versions, err = reads.Versions(e.ctx, e.id, e.tender, scope, 1<<30, 1)
		return err
	})
	assert.Contains(t, failed, "Store.ContentVersions")
	require.Len(t, versions.Items, 1)
	require.NotNil(t, versions.Next, "an older version follows the newest")
	assert.Equal(t, 2, versions.Items[0].VersionNo)
	assert.Equal(t, 2, *versions.Next)
	failed = sweepInSubtest(t, "text", fr, tenant, func(int) error {
		got, err := reads.Version(e.ctx, e.id, e.tender, scope, text)
		if err == nil {
			assert.Equal(t, "Our method statement.", *got.Content)
		}
		return err
	})
	assert.Contains(t, failed, "Objects.Get")
	assert.Contains(t, failed, "Crypto.Decrypt")
	failed = sweepInSubtest(t, "file", fr, tenant, func(int) error {
		got, err := reads.Version(e.ctx, e.id, e.tender, scope, file)
		if err == nil {
			assert.NotNil(t, got.DownloadURL)
		}
		return err
	})
	assert.Contains(t, failed, "Objects.PresignGet")
	sweepRefusal(t, "unknown-version", fr, tenant, "CONTENT_VERSION_NOT_FOUND", func(int) error {
		_, err := reads.Version(e.ctx, e.id, e.tender, scope, uuid.New())
		return err
	})
	sweepRefusal(t, "unknown-deliverable", fr, tenant, "DELIVERABLE_NOT_FOUND", func(int) error {
		_, err := reads.Sections(e.ctx, e.id, e.tender, uuid.New(), 0, 1)
		return err
	})
}

// brokenBody serves an object whose body fails while it is read.
type brokenBody struct {
	port.ObjectStore
	err error
}

func (b brokenBody) Get(context.Context, string, string) (io.ReadCloser, error) {
	return io.NopCloser(iotest.ErrReader(b.err)), nil
}

func TestVersionTextReadFailsWithTheObjectStore(t *testing.T) {
	e := newReadsEnv(t)
	scope := e.section(t, "scope")
	text := e.version(t, scope, nil)
	deps := e.deps
	deps.Objects = brokenBody{ObjectStore: e.deps.Objects, err: errors.New("connection reset")}
	_, err := svcauth.NewReads(deps).Version(e.ctx, e.id, e.tender, scope, text)
	assert.Equal(t, "OBJECT_STORE_UNAVAILABLE", codeName(t, err), "a body that fails mid-read is an object store failure")
}

func TestWorkListFailuresPagingAndSteps(t *testing.T) {
	e := newReadsEnv(t)
	tenant := e.id.TenantID
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := admin(t).Exec(context.Background(), query, args...)
		require.NoError(t, err)
	}
	other := e.cloneDeliverable(t, "second")
	exec(`UPDATE deliverable SET state = 'in_preparation' WHERE id = ANY($1)`, []uuid.UUID{e.deliverable, other})
	prepare := portlc.Step{ID: uuid.New(), InstanceID: e.instance, NodeKey: "Eng/Prep", Status: "READY", Holders: []uuid.UUID{e.id.UserID}}
	foreign := portlc.Step{ID: uuid.New(), InstanceID: uuid.New(), NodeKey: "Eng/Prep", Status: "READY", Holders: []uuid.UUID{e.id.UserID}}
	e.engine.steps = []portlc.Step{prepare, foreign}

	// The engine's list and the candidates read for it fall back to the caller's departments, and a failed grant check
	// drops the restricted items; the Section read is the call that fails the list.
	fr := newArmedFaults(t)
	fr.spare("Engine.MyOpenSteps", "Store.AwaitingByInstances", "Grants.BatchCheck")
	reads := svcauth.NewReads(faultyReadsDeps(fr, e.deps))
	var page svcauth.WorkPage
	failed := sweepInSubtest(t, "engine", fr, tenant, func(int) error {
		var err error
		page, err = reads.WorkItems(e.ctx, e.id, 0, uuid.Nil, 1)
		return err
	})
	assert.Equal(t, []string{"Store.Sections"}, failed)
	assert.Equal(t, svcauth.WorkSourceEngine, page.Source)
	require.Len(t, page.Items, 1)
	require.NotNil(t, page.Next, "a second Deliverable follows the first")
	assert.Equal(t, page.Items[0].Deliverable.ID, *page.Next)
	rest, err := reads.WorkItems(e.ctx, e.id, 0, *page.Next, 10)
	require.NoError(t, err)
	require.Len(t, rest.Items, 1, "the cursor continues after the last item of the page")
	assert.NotEqual(t, page.Items[0].Deliverable.ID, rest.Items[0].Deliverable.ID)
	assert.Nil(t, rest.Next)

	for i, target := range []string{"Engine.MyOpenSteps", "Store.AwaitingByInstances"} {
		ft := newArmedFaults(t)
		ft.spare([]string{"Engine.MyOpenSteps"}[:i]...)
		err := failNamedCall(t, ft, target, func() error {
			var err error
			page, err = svcauth.NewReads(faultyReadsDeps(ft, e.deps)).WorkItems(e.ctx, e.id, 0, uuid.Nil, 10)
			return err
		})
		require.NoError(t, err, target)
		assert.Equal(t, svcauth.WorkSourceDepartment, page.Source, "a failed %s answers from the caller's departments", target)
	}

	// Only the first 200 steps of the engine's list are read.
	crowd := make([]portlc.Step, 0, 201)
	for range 200 {
		crowd = append(crowd, portlc.Step{ID: uuid.New(), InstanceID: uuid.New(), NodeKey: "Other/Node", Status: "READY", Holders: []uuid.UUID{e.id.UserID}})
	}
	e.engine.steps = append(crowd, prepare)
	page, err = e.reads.WorkItems(e.ctx, e.id, 0, uuid.Nil, 10)
	require.NoError(t, err)
	assert.Empty(t, page.Items, "the 201st step is past the list's limit")
	e.engine.steps = []portlc.Step{prepare, foreign}

	member := identity.Identity{TenantID: tenant, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{engDept: identity.LevelPreparator}}
	e.engine.down = true
	fd := newArmedFaults(t)
	fd.spare("Engine.MyOpenSteps", "Grants.BatchCheck")
	failed = sweepInSubtest(t, "departments", fd, tenant, func(int) error {
		var err error
		page, err = svcauth.NewReads(faultyReadsDeps(fd, e.deps)).WorkItems(e.ctx, member, authoring.TierPrepare, uuid.Nil, 10)
		return err
	})
	assert.Equal(t, []string{"Store.AwaitingByDepartments", "Store.Sections", "Store.Sections"}, failed)
	assert.Equal(t, svcauth.WorkSourceDepartment, page.Source)
	e.engine.down = false

	// The review step counts the Sections that declare the review tier and have not reached it; an abandoned one is
	// left out.
	exec(`UPDATE deliverable SET state = 'in_review' WHERE id = $1`, e.deliverable)
	exec(`UPDATE section SET state = 'abandoned' WHERE id = $1`, e.section(t, "method"))
	e.engine.steps = []portlc.Step{{ID: uuid.New(), InstanceID: e.instance, NodeKey: "Eng/Review", Status: "READY", Holders: []uuid.UUID{e.id.UserID}}}
	var want int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM section WHERE deliverable_id = $1 AND state <> 'abandoned'
		AND 2 = ANY(tiers) AND tier_reached < 2`, e.deliverable).Scan(&want))
	require.Positive(t, want)
	page, err = e.reads.WorkItems(e.ctx, e.id, authoring.TierReview, uuid.Nil, 10)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, want, page.Items[0].SectionsNeedingAction)

	// A failed grant check drops the restricted items, whatever the step.
	exec(`UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	e.grants.EXPECT().BatchCheck(gomock.Any(), tenant, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, pairs []port.GrantPair) ([]access.Grant, error) {
			out := make([]access.Grant, len(pairs))
			for i := range out {
				out[i] = access.Grant{Level: access.LevelApprove}
			}
			return out, nil
		}).AnyTimes()
	page, err = e.reads.WorkItems(e.ctx, e.id, 0, uuid.Nil, 10)
	require.NoError(t, err)
	assert.Len(t, page.Items, 1, "a grant at the step's level keeps the restricted item")
	exec(`UPDATE deliverable SET state = 'awaiting_approval', approve_node_key = 'Eng/Review', review_node_key = NULL WHERE id = $1`, e.deliverable)
	page, err = e.reads.WorkItems(e.ctx, e.id, authoring.TierApprove, uuid.Nil, 10)
	require.NoError(t, err)
	assert.Len(t, page.Items, 1, "the approve step asks for the approve level, which the grant holds")
	fg := newArmedFaults(t)
	fg.spare("Engine.MyOpenSteps", "Store.AwaitingByInstances")
	err = failNamedCall(t, fg, "Grants.BatchCheck", func() error {
		var err error
		page, err = svcauth.NewReads(faultyReadsDeps(fg, e.deps)).WorkItems(e.ctx, e.id, 0, uuid.Nil, 10)
		return err
	})
	require.NoError(t, err)
	assert.Empty(t, page.Items, "no grant, no restricted item")
}
