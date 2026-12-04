//go:build integration

package postgres_test

import (
	"context"
	"testing"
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
	reads := svcauth.NewReads(svcauth.ReadsDeps{
		Store: pgauth.NewStore(pool), Tenders: svclc.NewGate(e.tenders), Engine: e.engine, Grants: grants, Profiles: profiles,
		Objects: objects, Crypto: crypto,
	})
	return &readsEnv{assignEnv: e, reads: reads, objects: objects, grants: grants, stage: got.Stage.ID, instance: *got.Stage.InstanceID,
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
