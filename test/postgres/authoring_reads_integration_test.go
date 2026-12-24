//go:build integration

package postgres_test

import (
	"context"
	"encoding/base64"
	"errors"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	authoringhttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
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
	crypto.EXPECT().Decrypt(gomock.Any(), e.id.TenantID, gomock.Cond(func(items []port.Protected) bool {
		return len(items) > 0 && items[0].Table == "content_version"
	})).Return([][]byte{[]byte("Our method statement.")}, nil).AnyTimes()
	prof, err := profile.Parse([]byte(assignmentProfile))
	require.NoError(t, err)
	profiles := mocks.NewMockProfileSource(ctrl)
	profiles.EXPECT().Latest(gomock.Any(), e.id.TenantID).Return(prof, nil).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	objects := &memObjects{objects: map[string][]byte{}, uploads: map[string]map[int32][]byte{}}
	pool := tenantPool(t, postgres.RoleApp)
	deps := svcauth.ReadsDeps{
		Store: pgauth.NewStore(pool), Tenders: svclc.NewGate(e.tenders), Engine: e.engine, Grants: grants, Profiles: profiles,
		Objects: objects, Crypto: crypto, Artifacts: svcseal.NewArtifacts(pgseal.NewStore(pool), objects, crypto, nil),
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
		author_subject_id, file_name, media_type, cited_document_version_ids, scan_state, size_bytes)
		VALUES ($1, $2, $3, 1, $4, 'h', $5, $6::text, $7, $8, CASE WHEN $6::text IS NOT NULL THEN 'pending'::document_scan_state END,
			CASE WHEN $6::text IS NOT NULL THEN 1 END)`,
		id, e.id.TenantID, section, key, e.id.UserID, fileName, map[bool]*string{true: new("application/pdf"), false: nil}[fileName != nil],
		[]uuid.UUID{uuid.New()})
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE section SET state = 'drafting', tier_reached = 1, current_content_version_id = $2 WHERE id = $1`,
		section, id)
	require.NoError(t, err)
	return id
}

// sealFile stores the version's bytes encrypted under its own data key at its object key and gives it the columns of a
// clean file. The row already holds the plain size and hash, which no update may change.
func (e *readsEnv) sealFile(t *testing.T, keys *keyBook, version uuid.UUID, content []byte) {
	t.Helper()
	sealed, wrapped, keyVersion := keys.issue(t, version, content)
	e.objects.put(schemaScalar(t, `SELECT object_key FROM content_version WHERE id = $1`, version), sealed)
	e.markClean(t, version, wrapped, keyVersion)
}

// cleanFile gives a file version the columns its scan and encryption would.
func (e *readsEnv) cleanFile(t *testing.T, version uuid.UUID) {
	t.Helper()
	e.markClean(t, version, "vault:v1:k", 1)
}

func (e *readsEnv) markClean(t *testing.T, version uuid.UUID, wrapped string, keyVersion int) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `UPDATE content_version SET scan_state = 'clean', scan_completed_at = now(), scan_cleared_at = now(),
		wrapped_data_key = $2, data_key_version = $3, object_version_id = 'v1', encrypted_at = now(), bound_version_id = id WHERE id = $1`,
		version, wrapped, keyVersion)
	require.NoError(t, err)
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
	assert.False(t, content.IsFile())
	_, err = e.reads.Version(e.ctx, e.id, e.tender, scope, uuid.New())
	assert.Equal(t, "CONTENT_VERSION_NOT_FOUND", codeName(t, err))
}

func TestFileVersionReadWaitsForItsScan(t *testing.T) {
	e := newReadsEnv(t)
	method := e.section(t, "method")
	v := e.version(t, method, new("programme.xlsx"))
	_, err := e.reads.Version(e.ctx, e.id, e.tender, method, v)
	assert.Equal(t, "DOCUMENT_SCAN_PENDING", codeName(t, err))

	e.cleanFile(t, v)
	content, err := e.reads.Version(e.ctx, e.id, e.tender, method, v)
	require.NoError(t, err)
	assert.True(t, content.IsFile())
	assert.Nil(t, content.Content)

	_, err = admin(t).Exec(context.Background(), `UPDATE content_version SET scan_state = 'infected', scan_reason = 'a virus was found' WHERE id = $1`, v)
	require.NoError(t, err)
	_, err = e.reads.Version(e.ctx, e.id, e.tender, method, v)
	assert.Equal(t, "DOCUMENT_BLOCKED", codeName(t, err))
	listed, err := e.reads.Versions(e.ctx, e.id, e.tender, method, 1<<30, 50)
	require.NoError(t, err)
	require.Len(t, listed.Items, 1)
	require.NotNil(t, listed.Items[0].ScanReason)
	assert.Equal(t, "a virus was found", *listed.Items[0].ScanReason)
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
	e.grants.EXPECT().BatchCheck(gomock.Any(), e.id.TenantID, []port.GrantPair{{TenderID: e.tender, UserID: e.id.UserID}}).Return([]access.Grant{{Level: access.LevelView}}, nil)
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
	read, err := e.reads.Deliverable(e.ctx, e.id, e.tender, e.deliverable)
	require.NoError(t, err)
	assert.Equal(t, 1, read.StaleSections)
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
	d.Artifacts = faulty[portauth.Artifacts](f, "Artifacts", authoringmocks.NewMockArtifacts(c), d.Artifacts)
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
		author_subject_id, file_name, media_type, cited_document_version_ids, scan_state, size_bytes)
		VALUES ($1, $2, $3, 2, $4, 'h2', $5, 'programme.xlsx', 'application/pdf', '{}', 'pending', 1)`,
		file, tenant, scope, fileKey, e.id.UserID)
	require.NoError(t, err)
	e.cleanFile(t, file)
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
			assert.True(t, got.IsFile())
		}
		return err
	})
	assert.Contains(t, failed, "Store.ContentVersion")
	// The key service adapter names its own code; a failed object read is named by the service.
	for _, c := range []struct {
		target  string
		version uuid.UUID
		from    errcode.Code
		want    string
	}{
		{"Objects.Get", text, errcode.Code{}, "OBJECT_STORE_UNAVAILABLE"},
		{"Crypto.Decrypt", text, errcode.EncryptionUnavailable, "ENCRYPTION_UNAVAILABLE"},
	} {
		f := newArmedFaults(t)
		f.spare("Store.StageInstance", "Engine.OpenSteps", "Profiles.Latest")
		if c.from != (errcode.Code{}) {
			f.err = errcode.New(c.from, "")
		}
		err := failNamedCall(t, f, c.target, func() error {
			_, err := svcauth.NewReads(faultyReadsDeps(f, e.deps)).Version(e.ctx, e.id, e.tender, scope, c.version)
			return err
		})
		assert.Equal(t, c.want, codeName(t, err), c.target)
	}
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

func TestAuthoringWorkList_OtherTenantAwaitingTheSameInstanceAndDepartment_IsNotListed(t *testing.T) {
	mine, theirs := newReadsEnv(t), newReadsEnv(t)
	require.NotEqual(t, mine.id.TenantID, theirs.id.TenantID)
	_, err := admin(t).Exec(context.Background(), `UPDATE deliverable SET state = 'in_preparation' WHERE id = ANY($1)`,
		[]uuid.UUID{mine.deliverable, theirs.deliverable})
	require.NoError(t, err)
	caller := identity.Identity{TenantID: mine.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{engDept: identity.LevelPreparator}}

	mine.engine.steps = []portlc.Step{{ID: uuid.New(), InstanceID: theirs.instance, NodeKey: "Eng/Prep", Status: "READY", Holders: []uuid.UUID{caller.UserID}}}
	page, err := mine.reads.WorkItems(mine.ctx, caller, 0, uuid.Nil, 50)
	require.NoError(t, err)
	assert.Equal(t, svcauth.WorkSourceEngine, page.Source)
	assert.Empty(t, page.Items, "a step on another tenant's instance finds none of that tenant's Deliverables")

	mine.engine.down = true
	page, err = mine.reads.WorkItems(mine.ctx, caller, 0, uuid.Nil, 50)
	require.NoError(t, err)
	assert.Equal(t, svcauth.WorkSourceDepartment, page.Source)
	require.Len(t, page.Items, 1, "both tenants have a Deliverable awaiting the same department; only the caller's tenant's is listed")
	assert.Equal(t, mine.deliverable, page.Items[0].Deliverable.ID)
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
	fr.spare("Engine.WorkListSteps", "Store.AwaitingByInstances", "Grants.BatchCheck")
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

	ft := newArmedFaults(t)
	err = failNamedCall(t, ft, "Engine.WorkListSteps", func() error {
		var err error
		page, err = svcauth.NewReads(faultyReadsDeps(ft, e.deps)).WorkItems(e.ctx, e.id, 0, uuid.Nil, 10)
		return err
	})
	require.NoError(t, err)
	assert.Equal(t, svcauth.WorkSourceDepartment, page.Source, "a failed engine read answers from the caller's departments")

	fi := newArmedFaults(t)
	fi.spare("Engine.WorkListSteps")
	err = failNamedCall(t, fi, "Store.AwaitingByInstances", func() error {
		_, err := svcauth.NewReads(faultyReadsDeps(fi, e.deps)).WorkItems(e.ctx, e.id, 0, uuid.Nil, 10)
		return err
	})
	require.ErrorIs(t, err, fi.err, "a failed read of the service's own store is an error and not a department list")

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
	fd.spare("Engine.WorkListSteps", "Grants.BatchCheck")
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

	// The department fallback applies the step filter and the id cursor too.
	lead := identity.Identity{TenantID: tenant, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{engDept: identity.LevelReviewer}}
	e.engine.down = true
	page, err = e.reads.WorkItems(e.ctx, lead, authoring.TierReview, uuid.Nil, 10)
	require.NoError(t, err)
	assert.Equal(t, svcauth.WorkSourceDepartment, page.Source)
	require.Len(t, page.Items, 1, "the Deliverable in preparation is not at the review step")
	assert.Equal(t, e.deliverable, page.Items[0].Deliverable.ID)
	page, err = e.reads.WorkItems(e.ctx, lead, authoring.TierReview, e.deliverable, 10)
	require.NoError(t, err)
	assert.Empty(t, page.Items, "the cursor is past it")
	e.engine.down = false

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
	require.Len(t, page.Items, 1, "the approve step asks for the approve level, which the grant holds")
	assert.Nil(t, page.Items[0].Artifact, "a Deliverable with no rendered artifact")
	artifactID := uuid.New()
	exec(`INSERT INTO artifact (id, tenant_id, deliverable_id, rendering_template, state, source_versions, rendered_object_key, rendered_hash)
		VALUES ($1, $2, $3, 'builtin:plain', 'rendered', '[]', 'k', 'abc')`, artifactID, tenant, e.deliverable)
	page, err = e.reads.WorkItems(e.ctx, e.id, authoring.TierApprove, uuid.Nil, 10)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.NotNil(t, page.Items[0].Artifact, "the approve item carries the rendered artifact")
	assert.Equal(t, artifactID, page.Items[0].Artifact.ID)
	assert.Equal(t, "abc", page.Items[0].Artifact.RenderedHash)
	fa := newArmedFaults(t)
	fa.spare("Engine.WorkListSteps", "Store.AwaitingByInstances", "Grants.BatchCheck")
	err = failNamedCall(t, fa, "Artifacts.Live", func() error {
		_, err := svcauth.NewReads(faultyReadsDeps(fa, e.deps)).WorkItems(e.ctx, e.id, authoring.TierApprove, uuid.Nil, 10)
		return err
	})
	require.Error(t, err, "a failed artifact read is an error and not an item without its artifact")
	fg := newArmedFaults(t)
	fg.spare("Engine.WorkListSteps", "Store.AwaitingByInstances")
	err = failNamedCall(t, fg, "Grants.BatchCheck", func() error {
		var err error
		page, err = svcauth.NewReads(faultyReadsDeps(fg, e.deps)).WorkItems(e.ctx, e.id, 0, uuid.Nil, 10)
		return err
	})
	require.NoError(t, err)
	assert.Empty(t, page.Items, "no grant, no restricted item")
}

func authoringSectionURL(tender, section uuid.UUID) string {
	return "/api/v1/tenders/" + tender.String() + "/sections/" + section.String()
}

func authoringCaller(e *authHTTP) identity.Identity {
	return identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
}

// authoringNewSection adds an empty Section declaring the tiers to the Deliverable, so a case owns the Section it reads.
func authoringNewSection(t *testing.T, e *authHTTP, tiers ...int16) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO section (id, tenant_id, deliverable_id, tender_id, position, title, tiers)
		SELECT $1, tenant_id, id, tender_id, (SELECT coalesce(max(position), 0) + 1 FROM section WHERE deliverable_id = $2), 'Extra', $3
		FROM deliverable WHERE id = $2`, id, e.deliverable, tiers)
	require.NoError(t, err)
	return id
}

// authoringVersion records a content version of the Section and makes it current, leaving the Section in the state at
// the tier.
func authoringVersion(t *testing.T, e *authHTTP, section, author uuid.UUID, kti *uuid.UUID, state string, tier int16) uuid.UUID {
	t.Helper()
	id := uuid.New()
	ctx := context.Background()
	_, err := admin(t).Exec(ctx, `INSERT INTO content_version (id, tenant_id, section_id, version_no, object_key, content_hash,
		author_subject_id, kti_version_id)
		VALUES ($1, $2, $3, (SELECT coalesce(max(version_no), 0) + 1 FROM content_version WHERE section_id = $3), $4, 'h', $5, $6)`,
		id, e.id.TenantID, section, "content/"+id.String(), author, kti)
	require.NoError(t, err)
	_, err = admin(t).Exec(ctx, `UPDATE section SET state = 'drafting', tier_reached = 1, current_content_version_id = $2 WHERE id = $1`, section, id)
	require.NoError(t, err)
	if state != "drafting" {
		_, err = admin(t).Exec(ctx, `UPDATE section SET state = $2, tier_reached = $3 WHERE id = $1`, section, state, tier)
		require.NoError(t, err)
	}
	return id
}

// authoringCommentsAndGaps gives the Section open comments on its version, resolved ones, and open gaps.
func authoringCommentsAndGaps(t *testing.T, e *authHTTP, section, version uuid.UUID, open, resolved, gaps int) {
	t.Helper()
	ctx := context.Background()
	for i := range open + resolved {
		id := uuid.New()
		_, err := admin(t).Exec(ctx, `INSERT INTO comment (id, tenant_id, section_id, content_version_id, author_subject_id, protected)
			VALUES ($1, $2, $3, $4, $5, 'p')`, id, e.id.TenantID, section, version, e.id.UserID)
		require.NoError(t, err)
		if i >= open {
			_, err = admin(t).Exec(ctx, `UPDATE comment SET resolved_by_subject_id = $2, resolved_at = now() WHERE id = $1`, id, e.id.UserID)
			require.NoError(t, err)
		}
	}
	for range gaps {
		_, err := admin(t).Exec(ctx, `INSERT INTO gap (id, tenant_id, tender_id, source, subject_key, section_id, protected)
			VALUES ($1, $2, $3, 'required_fact', $4, $5, 'p')`, uuid.New(), e.id.TenantID, e.tender, uuid.NewString(), section)
		require.NoError(t, err)
	}
}

func authoringTwoPersonRule(t *testing.T, e *authHTTP, on bool) {
	t.Helper()
	ctx := context.Background()
	if !on {
		// The rule is off while a waiver is open (§3.8), so the switch-off opens one the tenant has none of.
		_, err := admin(t).Exec(ctx, `INSERT INTO two_person_rule_waiver (id, tenant_id, switched_off_at, switched_off_by, protected)
			VALUES ($1, $2, now(), $3, $4) ON CONFLICT (tenant_id) WHERE switched_on_at IS NULL DO NOTHING`,
			uuid.New(), e.id.TenantID, e.id.UserID, "vault:v1:"+base64.StdEncoding.EncodeToString([]byte(`{"reason":"switched off by the test"}`)))
		require.NoError(t, err)
	}
	_, err := admin(t).Exec(ctx, `INSERT INTO tenant_settings (tenant_id, two_person_rule, two_person_rule_waiver_id)
		VALUES ($1, $2, (SELECT id FROM two_person_rule_waiver WHERE tenant_id = $1 AND switched_on_at IS NULL AND NOT $2))
		ON CONFLICT (tenant_id) DO UPDATE SET two_person_rule = EXCLUDED.two_person_rule,
			two_person_rule_waiver_id = EXCLUDED.two_person_rule_waiver_id`, e.id.TenantID, on)
	require.NoError(t, err)
	if on {
		_, err = admin(t).Exec(ctx, `UPDATE two_person_rule_waiver SET switched_on_at = now() WHERE tenant_id = $1 AND switched_on_at IS NULL`, e.id.TenantID)
		require.NoError(t, err)
	}
}

func TestSectionDetailRouteAnswersTheViewOfOneSection(t *testing.T) {
	e := newAuthHTTP(t)
	read := func(t *testing.T, caller identity.Identity, section uuid.UUID) map[string]any {
		t.Helper()
		return e.api.do(caller, http.MethodGet, authoringSectionURL(e.tender, section), nil).ok(t, http.StatusOK).JSON(t)
	}
	cases := []struct {
		name string
		run  func(t *testing.T, caller identity.Identity)
	}{
		{"no review outcomes answers an empty list", func(t *testing.T, caller identity.Identity) {
			body := read(t, caller, authoringNewSection(t, e, 1, 2))
			assert.Equal(t, []any{}, body["outcomes"])
		}},
		{"counts and draft are the Section's own", func(t *testing.T, caller identity.Identity) {
			section, sibling := authoringNewSection(t, e, 1, 2), authoringNewSection(t, e, 1, 2)
			authoringCommentsAndGaps(t, e, section, authoringVersion(t, e, section, caller.UserID, nil, "drafting", 1), 2, 1, 2)
			authoringCommentsAndGaps(t, e, sibling, authoringVersion(t, e, sibling, caller.UserID, nil, "drafting", 1), 1, 0, 1)
			_, err := admin(t).Exec(context.Background(), `INSERT INTO section_draft (tenant_id, section_id, saved_by_subject_id, protected)
				VALUES ($1, $2, $3, 'p')`, e.id.TenantID, section, caller.UserID)
			require.NoError(t, err)

			body := read(t, caller, section)
			assert.EqualValues(t, 2, body["open_comment_count"], "a resolved comment and the sibling's comments are not counted")
			assert.EqualValues(t, 2, body["open_gap_count"])
			assert.Equal(t, true, body["has_draft"])
			other := read(t, caller, sibling)
			assert.EqualValues(t, 1, other["open_comment_count"])
			assert.EqualValues(t, 1, other["open_gap_count"])
			assert.Equal(t, false, other["has_draft"])
		}},
		{"terms older than the latest key terms are superseded", func(t *testing.T, caller identity.Identity) {
			older, newer := uuid.New(), uuid.New()
			for i, id := range []uuid.UUID{older, newer} {
				_, err := admin(t).Exec(context.Background(), `INSERT INTO kti_version (id, tenant_id, tender_id, version_no, profile_version, protected)
					VALUES ($1, $2, $3, $4, '7', 'p')`, id, e.id.TenantID, e.tender, i+1)
				require.NoError(t, err)
			}
			stale, fresh := authoringNewSection(t, e, 1, 2), authoringNewSection(t, e, 1, 2)
			authoringVersion(t, e, stale, caller.UserID, &older, "drafting", 1)
			authoringVersion(t, e, fresh, caller.UserID, &newer, "drafting", 1)

			body := read(t, caller, stale)
			assert.Equal(t, true, body["current_version"].(map[string]any)["superseded_terms"])
			assert.Equal(t, newer.String(), body["latest_kti_version_id"])
			body = read(t, caller, fresh)
			assert.Equal(t, false, body["current_version"].(map[string]any)["superseded_terms"], "terms written against the latest key terms are current")
			assert.Equal(t, newer.String(), body["latest_kti_version_id"])
		}},
		{"a caller who authored an earlier version is excluded from the next tier", func(t *testing.T, caller identity.Identity) {
			authoringTwoPersonRule(t, e, true)
			section := authoringNewSection(t, e, 1, 2)
			authoringVersion(t, e, section, caller.UserID, nil, "drafting", 1)
			body := read(t, caller, section)
			assert.Equal(t, true, body["two_person_rule"])
			assert.Equal(t, true, body["caller_excluded_by_two_person_rule"])
		}},
		{"a caller who acted at no earlier tier is not excluded", func(t *testing.T, caller identity.Identity) {
			authoringTwoPersonRule(t, e, true)
			section := authoringNewSection(t, e, 1, 2)
			authoringVersion(t, e, section, uuid.New(), nil, "drafting", 1)
			body := read(t, caller, section)
			assert.Equal(t, true, body["two_person_rule"])
			assert.Equal(t, false, body["caller_excluded_by_two_person_rule"])
		}},
		{"with the rule off nobody is excluded", func(t *testing.T, caller identity.Identity) {
			authoringTwoPersonRule(t, e, false)
			section := authoringNewSection(t, e, 1, 2)
			authoringVersion(t, e, section, caller.UserID, nil, "drafting", 1)
			body := read(t, caller, section)
			assert.Equal(t, false, body["two_person_rule"])
			assert.Equal(t, false, body["caller_excluded_by_two_person_rule"], "the author would be excluded with the rule on")
		}},
		{"with no tier left to reach nobody is excluded", func(t *testing.T, caller identity.Identity) {
			authoringTwoPersonRule(t, e, true)
			prepareOnly := authoringNewSection(t, e, 1)
			authoringVersion(t, e, prepareOnly, caller.UserID, nil, "drafting", 1)
			assert.Equal(t, false, read(t, caller, prepareOnly)["caller_excluded_by_two_person_rule"])
			reached := authoringNewSection(t, e, 1, 2)
			authoringVersion(t, e, reached, caller.UserID, nil, "in_review", 2)
			assert.Equal(t, false, read(t, caller, reached)["caller_excluded_by_two_person_rule"])
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { tc.run(t, authoringCaller(e)) })
	}
}

// authoringCitedSource adds a document version of the Tender, live, then removes it as the reason says at removedAt. A
// purged version is deleted first, since the lifecycle machine allows no other path.
func authoringCitedSource(t *testing.T, e *authHTTP, reason string, removedAt time.Time, purged bool) uuid.UUID {
	t.Helper()
	id := uuid.New()
	ctx := context.Background()
	_, err := admin(t).Exec(ctx, `INSERT INTO document_version (id, tenant_id, tender_id, document_id, version_no, object_key, content_hash,
		size_bytes, media_type, received_at, document_role, role_source, role_confidence, name)
		VALUES ($1, $2, $3, $4, 1, $5, $6, 4, 'application/pdf', '2026-05-01T09:00:00Z', 'unknown', 'claim', 0, 'source.pdf')`,
		id, e.id.TenantID, e.tender, uuid.New(), "k-"+id.String(), "h-"+id.String())
	require.NoError(t, err)
	if reason == "" {
		return id
	}
	_, err = admin(t).Exec(ctx, `UPDATE document_version SET deleted_at = $2::timestamptz, deleted_reason = $3::document_deleted_reason,
		purge_due_at = $2::timestamptz + interval '30 days' WHERE id = $1`, id, removedAt, reason)
	require.NoError(t, err)
	if purged {
		_, err = admin(t).Exec(ctx, `UPDATE document_version SET purged_at = $2::timestamptz + interval '1 day', name = NULL WHERE id = $1`, id, removedAt)
		require.NoError(t, err)
	}
	return id
}

func TestSectionDetailRouteListsTheRemovedSourcesOfTheCurrentVersion(t *testing.T) {
	e := newAuthHTTP(t)
	caller := authoringCaller(e)
	read := func(t *testing.T, section uuid.UUID) []any {
		t.Helper()
		body := e.api.do(caller, http.MethodGet, authoringSectionURL(e.tender, section), nil).ok(t, http.StatusOK).JSON(t)
		return body["removed_sources"].([]any)
	}
	cite := func(t *testing.T, section uuid.UUID, ids ...uuid.UUID) {
		t.Helper()
		version := authoringVersion(t, e, section, caller.UserID, nil, "drafting", 1)
		cited := make([]string, len(ids))
		for i, id := range ids {
			cited[i] = "'" + id.String() + "'"
		}
		asReplica(t, `UPDATE content_version SET cited_document_version_ids = ARRAY[`+strings.Join(cited, ",")+`]::uuid[] WHERE id = '`+version.String()+`'`)
	}
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	item := func(id uuid.UUID, cause string, at time.Time) map[string]any {
		return map[string]any{"document_version_id": id.String(), "cause": cause, "removed_at": at.Format(time.RFC3339)}
	}

	t.Run("a deleted, a moved and a purged version are listed and a live one is not", func(t *testing.T) {
		section := authoringNewSection(t, e, 1, 2)
		deleted := authoringCitedSource(t, e, "person", base, false)
		moved := authoringCitedSource(t, e, "moved", base.Add(time.Hour), false)
		purged := authoringCitedSource(t, e, "person", base.Add(2*time.Hour), true)
		live := authoringCitedSource(t, e, "", time.Time{}, false)
		cite(t, section, live, purged, moved, deleted)

		got := read(t, section)
		require.Len(t, got, 3)
		assert.Equal(t, item(deleted, "deleted", base), got[0])
		assert.Equal(t, item(moved, "moved", base.Add(time.Hour)), got[1])
		assert.Equal(t, item(purged, "deleted", base.Add(2*time.Hour)), got[2], "a purged version counts as deleted and keeps its deletion time")
	})
	t.Run("versions removed at one time are ordered by id", func(t *testing.T) {
		section := authoringNewSection(t, e, 1, 2)
		first, second := authoringCitedSource(t, e, "person", base, false), authoringCitedSource(t, e, "moved", base, false)
		ids := []uuid.UUID{first, second}
		slices.SortFunc(ids, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
		cite(t, section, second, first)

		got := read(t, section)
		require.Len(t, got, 2)
		assert.Equal(t, ids[0].String(), got[0].(map[string]any)["document_version_id"])
		assert.Equal(t, ids[1].String(), got[1].(map[string]any)["document_version_id"])
	})
	t.Run("an id with no row is left out", func(t *testing.T) {
		section := authoringNewSection(t, e, 1, 2)
		cite(t, section, uuid.New(), authoringCitedSource(t, e, "", time.Time{}, false))
		assert.Equal(t, []any{}, read(t, section))
	})
	t.Run("a Section with no current version answers an empty list", func(t *testing.T) {
		assert.Equal(t, []any{}, read(t, authoringNewSection(t, e, 1, 2)))
	})
}

func TestSectionDetailRouteRefusesATenderOrSectionTheCallerCannotSee(t *testing.T) {
	e := newAuthHTTP(t)
	foreign := newReadsEnv(t)
	scope := e.section(t, "scope")
	sibling := uuid.New()
	require.NoError(t, insertTender(asTenant(e.id.TenantID), tenantPool(t, postgres.RoleApp), sibling, e.id.TenantID))

	cases := []struct {
		name            string
		tender, section uuid.UUID
		code            string
	}{
		{"an unknown Tender", uuid.New(), scope, "TENDER_NOT_FOUND"},
		{"a Tender of another tenant", foreign.tender, scope, "TENDER_NOT_FOUND"},
		{"an unknown Section", e.tender, uuid.New(), "SECTION_NOT_FOUND"},
		{"a Section of another Tender of the tenant", sibling, scope, "SECTION_NOT_FOUND"},
		{"a Section of another tenant", e.tender, foreign.section(t, "scope"), "SECTION_NOT_FOUND"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := e.api.do(e.id, http.MethodGet, authoringSectionURL(tc.tender, tc.section), nil)
			require.Equal(t, http.StatusNotFound, res.Status, "body: %s", res.Body)
			assert.Equal(t, tc.code, res.Code())
		})
	}
}

func TestSectionDetailRouteOnARestrictedTender(t *testing.T) {
	e := newAuthHTTP(t)
	scope := e.section(t, "scope")
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	require.NoError(t, err)

	cases := []struct {
		name   string
		grant  access.Grant
		peer   error
		status int
		code   string
	}{
		{"a caller with no grant", access.Grant{}, nil, http.StatusNotFound, "TENDER_NOT_FOUND"},
		{"a caller with a view grant", access.Grant{Level: access.LevelView}, nil, http.StatusOK, ""},
		{"the access peer unavailable", access.Grant{}, errcode.New(errcode.TenderACLUnavailable, ""), http.StatusServiceUnavailable, "TENDER_ACL_UNAVAILABLE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			grants := mocks.NewMockGrants(ctrl)
			grants.EXPECT().Check(gomock.Any(), e.id.TenantID, e.tender, e.preparator.UserID, false).Return(tc.grant, tc.peer)
			sys := mocks.NewMockSystemDepartments(ctrl)
			sys.EXPECT().Resolve(gomock.Any(), e.id.TenantID).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
			deps := e.readsEnv.deps
			deps.Tenders = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(sys, grants, pglc.NewStore(tenantPool(t, postgres.RoleApp))), pglc.NewStore(tenantPool(t, postgres.RoleApp)),
				nil, nil, nil, nil))
			api := newHTTPAPI(t, authoringhttp.Routes(authoringhttp.Services{Reads: svcauth.NewReads(deps), Authoring: e.svc}))

			got := api.do(e.preparator, http.MethodGet, authoringSectionURL(e.tender, scope), nil)
			if tc.status != http.StatusOK {
				got.refused(t, tc.status, tc.code)
				return
			}
			assert.Equal(t, scope.String(), got.ok(t, http.StatusOK).JSON(t)["id"])
		})
	}
}

// authoringFailAt fails the nth call of the named dependency, by failing every call in turn until that one, and returns
// what op answered then.
func authoringFailAt(t *testing.T, f *armedFaults, target string, nth int, op func() *apiResponse) *apiResponse {
	t.Helper()
	seen := 0
	for call := 1; call <= 50; call++ {
		f.arm(call)
		got := op()
		name, fired := f.result()
		f.arm(0)
		require.True(t, fired, "%s is called %d times", target, nth)
		if name == target {
			seen++
			if seen == nth {
				return got
			}
		}
	}
	require.Fail(t, "the read made more than 50 dependency calls")
	return nil
}

func TestSectionDetailRouteAnswersAServerErrorWhenAReadFails(t *testing.T) {
	e := newAuthHTTP(t)
	section := authoringNewSection(t, e, 1, 2)
	version := authoringVersion(t, e, section, e.id.UserID, nil, "drafting", 1)
	asReplica(t, `UPDATE content_version SET cited_document_version_ids = ARRAY['`+uuid.NewString()+`']::uuid[] WHERE id = '`+version.String()+`'`)
	cases := []struct {
		name, target string
		nth          int
	}{
		{"the Tender load", "Tenders.Load", 1},
		{"the removed sources", "Store.RemovedSources", 1},
		{"the Section read", "Store.Section", 1},
		{"the content versions", "Store.ContentVersionsByID", 1},
		{"the comment counts", "Store.OpenCommentCounts", 1},
		{"the gap counts", "Store.OpenGapCounts", 1},
		{"the drafts", "Store.SectionsWithDraft", 1},
		{"the latest key terms of the view", "Store.LatestKTI", 1},
		{"the outcomes", "Store.Outcomes", 1},
		{"the two-person rule", "Store.TwoPersonRule", 1},
		{"the earlier actors", "Store.EarlierActors", 1},
		{"the final latest key terms", "Store.LatestKTI", 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newArmedFaults(t)
			api := newHTTPAPI(t, authoringhttp.Routes(authoringhttp.Services{Reads: svcauth.NewReads(faultyReadsDeps(f, e.readsEnv.deps)), Authoring: e.svc}))
			got := authoringFailAt(t, f, tc.target, tc.nth, func() *apiResponse {
				return api.do(e.id, http.MethodGet, authoringSectionURL(e.tender, section), nil)
			})
			got.refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
			assert.NotContains(t, string(got.Body), "injected dependency failure", "a failed read leaks no detail")
		})
	}
}

func authoringVersionURL(tender, section, version uuid.UUID) string {
	return authoringSectionURL(tender, section) + "/versions/" + version.String()
}

// authoringTextVersion is authoringVersion plus the stored object a text version read opens.
func authoringTextVersion(t *testing.T, e *authHTTP, section, author uuid.UUID, kti *uuid.UUID, state string, tier int16) uuid.UUID {
	t.Helper()
	id := authoringVersion(t, e, section, author, kti, state, tier)
	cipher, err := openCrypto{}.Encrypt(context.Background(), e.id.TenantID, "content_version", id, []byte("Our method statement."))
	require.NoError(t, err)
	e.objects.put("content/"+id.String(), []byte(cipher))
	return id
}

func authoringKeyTerms(t *testing.T, e *authHTTP, versionNos ...int) []uuid.UUID {
	t.Helper()
	var out []uuid.UUID
	for _, no := range versionNos {
		id := uuid.New()
		_, err := admin(t).Exec(context.Background(), `INSERT INTO kti_version (id, tenant_id, tender_id, version_no, profile_version, protected)
			VALUES ($1, $2, $3, $4, '7', 'p')`, id, e.id.TenantID, e.tender, no)
		require.NoError(t, err)
		out = append(out, id)
	}
	return out
}

func TestVersionRoute_VersionOfOneSection_AnswersItsFieldsAndPresentStates(t *testing.T) {
	e := newAuthHTTP(t)
	cases := []struct {
		name string
		run  func(t *testing.T, caller identity.Identity)
	}{
		{"no generation, key terms, comment or file link renders null keys and an empty cited list", func(t *testing.T, caller identity.Identity) {
			section := authoringNewSection(t, e, 1, 2)
			version := authoringTextVersion(t, e, section, caller.UserID, nil, "drafting", 1)

			body := e.api.do(caller, http.MethodGet, authoringVersionURL(e.tender, section, version), nil).ok(t, http.StatusOK).JSON(t)
			for _, key := range []string{"generation_id", "generation_section_version", "kti_version_id", "caused_by_comment_id", "file_name", "media_type",
				"download_url", "expires_at"} {
				assert.Contains(t, body, key)
				assert.Nil(t, body[key], key)
			}
			assert.Equal(t, []any{}, body["cited_document_version_ids"], "an absent list is an empty array, not null")
		}},
		{"an older version answers the present states of the Section and the Deliverable", func(t *testing.T, caller identity.Identity) {
			section := authoringNewSection(t, e, 1, 2)
			older := authoringTextVersion(t, e, section, caller.UserID, nil, "drafting", 1)
			current := authoringTextVersion(t, e, section, caller.UserID, nil, "in_review", 2)
			_, err := admin(t).Exec(context.Background(), `UPDATE deliverable SET state = 'in_preparation' WHERE id = $1`, e.deliverable)
			require.NoError(t, err)

			for _, version := range []uuid.UUID{older, current} {
				body := e.api.do(caller, http.MethodGet, authoringVersionURL(e.tender, section, version), nil).ok(t, http.StatusOK).JSON(t)
				assert.Equal(t, version.String(), body["id"])
				assert.Equal(t, "in_review", body["section_state"])
				assert.Equal(t, "in_preparation", body["deliverable_state"])
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { tc.run(t, authoringCaller(e)) })
	}
}

func TestVersionRoute_TenderWithoutKeyTerms_VersionIsNotSuperseded(t *testing.T) {
	e := newAuthHTTP(t)
	caller := authoringCaller(e)
	section := authoringNewSection(t, e, 1, 2)
	version := authoringTextVersion(t, e, section, caller.UserID, nil, "drafting", 1)

	body := e.api.do(caller, http.MethodGet, authoringVersionURL(e.tender, section, version), nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, false, body["superseded_terms"])
}

func TestVersionRoute_KeyTermsOfTheVersion_FlagSupersededTermsAgainstTheLatest(t *testing.T) {
	e := newAuthHTTP(t)
	caller := authoringCaller(e)
	terms := authoringKeyTerms(t, e, 1, 2)
	older, latest := terms[0], terms[1]
	cases := []struct {
		name       string
		kti        *uuid.UUID
		superseded bool
	}{
		{"older than the latest key terms", &older, true},
		{"the latest key terms", &latest, false},
		{"no key terms recorded on the version", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			section := authoringNewSection(t, e, 1, 2)
			version := authoringTextVersion(t, e, section, caller.UserID, tc.kti, "drafting", 1)

			body := e.api.do(caller, http.MethodGet, authoringVersionURL(e.tender, section, version), nil).ok(t, http.StatusOK).JSON(t)
			assert.Equal(t, tc.superseded, body["superseded_terms"])
		})
	}
}

func TestVersionRoute_UnseenTenderSectionOrVersion_Returns404(t *testing.T) {
	e := newAuthHTTP(t)
	foreign := newReadsEnv(t)
	caller := authoringCaller(e)
	section := authoringNewSection(t, e, 1, 2)
	version := authoringTextVersion(t, e, section, caller.UserID, nil, "drafting", 1)
	sibling := uuid.New()
	require.NoError(t, insertTender(asTenant(e.id.TenantID), tenantPool(t, postgres.RoleApp), sibling, e.id.TenantID))
	foreignSection := foreign.section(t, "scope")
	foreignVersion := foreign.version(t, foreignSection, nil)

	cases := []struct {
		name                     string
		tender, section, version uuid.UUID
		code                     string
	}{
		{"an unknown Tender", uuid.New(), section, version, "TENDER_NOT_FOUND"},
		{"a Tender of another tenant", foreign.tender, section, version, "TENDER_NOT_FOUND"},
		{"an unknown Section", e.tender, uuid.New(), version, "SECTION_NOT_FOUND"},
		{"a Section of another Tender of the tenant", sibling, section, version, "SECTION_NOT_FOUND"},
		{"a Section of another tenant", e.tender, foreignSection, foreignVersion, "SECTION_NOT_FOUND"},
		{"a version of another tenant", e.tender, section, foreignVersion, "CONTENT_VERSION_NOT_FOUND"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := e.api.do(caller, http.MethodGet, authoringVersionURL(tc.tender, tc.section, tc.version), nil)
			require.Equal(t, http.StatusNotFound, res.Status, "body: %s", res.Body)
			assert.Equal(t, tc.code, res.Code())
		})
	}
}

func TestVersionRoute_RestrictedTender_AnswersByTheCallersGrant(t *testing.T) {
	e := newAuthHTTP(t)
	section := authoringNewSection(t, e, 1, 2)
	version := authoringTextVersion(t, e, section, e.preparator.UserID, nil, "drafting", 1)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	require.NoError(t, err)

	cases := []struct {
		name   string
		grant  access.Grant
		peer   error
		status int
		code   string
	}{
		{"a caller with no grant", access.Grant{}, nil, http.StatusNotFound, "TENDER_NOT_FOUND"},
		{"a caller with a view grant", access.Grant{Level: access.LevelView}, nil, http.StatusOK, ""},
		{"the access peer unavailable", access.Grant{}, errcode.New(errcode.TenderACLUnavailable, ""), http.StatusServiceUnavailable, "TENDER_ACL_UNAVAILABLE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			grants := mocks.NewMockGrants(ctrl)
			grants.EXPECT().Check(gomock.Any(), e.id.TenantID, e.tender, e.preparator.UserID, false).Return(tc.grant, tc.peer)
			sys := mocks.NewMockSystemDepartments(ctrl)
			sys.EXPECT().Resolve(gomock.Any(), e.id.TenantID).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
			deps := e.readsEnv.deps
			deps.Tenders = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(sys, grants, pglc.NewStore(tenantPool(t, postgres.RoleApp))), pglc.NewStore(tenantPool(t, postgres.RoleApp)),
				nil, nil, nil, nil))
			api := newHTTPAPI(t, authoringhttp.Routes(authoringhttp.Services{Reads: svcauth.NewReads(deps), Authoring: e.svc}))

			got := api.do(e.preparator, http.MethodGet, authoringVersionURL(e.tender, section, version), nil)
			if tc.status != http.StatusOK {
				got.refused(t, tc.status, tc.code)
				return
			}
			assert.Equal(t, version.String(), got.ok(t, http.StatusOK).JSON(t)["id"])
		})
	}
}

func TestVersionRoute_ReadFails_Returns500(t *testing.T) {
	e := newAuthHTTP(t)
	section := authoringNewSection(t, e, 1, 2)
	version := authoringTextVersion(t, e, section, e.id.UserID, nil, "drafting", 1)
	cases := []struct {
		name, target string
	}{
		{"the Tender load", "Tenders.Load"},
		{"the Section read", "Store.Section"},
		{"the latest key terms read", "Store.LatestKTI"},
		{"the version read", "Store.ContentVersion"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newArmedFaults(t)
			api := newHTTPAPI(t, authoringhttp.Routes(authoringhttp.Services{Reads: svcauth.NewReads(faultyReadsDeps(f, e.readsEnv.deps)), Authoring: e.svc}))
			got := authoringFailAt(t, f, tc.target, 1, func() *apiResponse {
				return api.do(e.id, http.MethodGet, authoringVersionURL(e.tender, section, version), nil)
			})
			got.refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
			assert.NotContains(t, string(got.Body), "injected dependency failure", "a failed read leaks no detail")
		})
	}
}
