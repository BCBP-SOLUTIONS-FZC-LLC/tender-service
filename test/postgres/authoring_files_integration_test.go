//go:build integration

package postgres_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	authoringhttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// fileDeliverable inserts a receipt-and-file Deliverable of the Stage with one mandatory Section that declares no tier.
func (e *authoringEnv) fileDeliverable(t *testing.T) (deliverable, section uuid.UUID) {
	t.Helper()
	deliverable, section = uuid.New(), uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title,
		profile_version, eligibility, native_file, owning_department_id) VALUES ($1, $2, $3, $4, 'bond', 'Bid bond', 'v7', 'not_generatable', true, $5)`,
		deliverable, e.id.TenantID, e.tender, e.stage, engDept)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `INSERT INTO section (id, tenant_id, deliverable_id, tender_id, position, title, tiers)
		VALUES ($1, $2, $3, $4, 1, 'Bid bond', '{}')`, section, e.id.TenantID, deliverable, e.tender)
	require.NoError(t, err)
	return deliverable, section
}

// stageUpload puts an upload's bytes where the presigned PUT of §7.3.7 step 4 sends them.
func (e *readsEnv) stageUpload(section, upload uuid.UUID, body []byte) {
	e.objects.put(authoring.UploadStagingKey(e.id.TenantID, authoring.FileObjectKey(e.id.TenantID, section, upload)), body)
}

// clearFile takes a recorded file through a clean scan and its encryption, with the moves and events of §7.3.7 step 15.
func (e *authoringEnv) clearFile(t *testing.T, version uuid.UUID) {
	t.Helper()
	d := e.deps
	if d.Artifacts == nil {
		d.Artifacts = svcseal.NewArtifacts(pgseal.NewStore(tenantPool(t, postgres.RoleApp)), e.objects, openCrypto{}, pgevidence.NewLog())
	}
	a := svcauth.New(d)
	notice, err := a.PrepareFiles(context.Background(), e.id.TenantID, e.tender, []uuid.UUID{version})
	require.NoError(t, err)
	e.cleanFile(t, version)
	require.NoError(t, d.Tx.RunInTenantTx(context.Background(), e.id.TenantID, func(ctx context.Context) error {
		return a.FilesCleared(ctx, e.id.TenantID, e.tender, []uuid.UUID{version}, notice)
	}))
}

func hexSum(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestFileVersionUploadAndConfirm(t *testing.T) {
	e := newAuthoringEnv(t)
	deliverable, section := e.fileDeliverable(t)
	member := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{engDept: identity.LevelPreparator}}
	body := []byte("%PDF bid bond")
	key := &write.Key{Value: "upload-1", Fingerprint: "u"}

	in := svcauth.FileUpload{FileName: "bond.pdf", MediaType: "application/pdf", SizeBytes: int64(len(body)), SHA256: hexSum(body)}
	u, err := e.svc.FileUploadURL(e.ctx, member, key, e.tender, deliverable, in)
	require.NoError(t, err)
	assert.True(t, strings.Contains(u.Put.URL, "staging/tenants/"+e.id.TenantID.String()), "the plain bytes wait under the tenant's staging prefix")
	again, err := e.svc.FileUploadURL(e.ctx, member, key, e.tender, deliverable, in)
	require.NoError(t, err)
	assert.Equal(t, u.ID, again.ID, "the same key replays the upload from its stored record (§7.3.7 step 4)")

	confirm := func(sum string) (svcauth.Submitted, error) {
		got, _, err := e.svc.ConfirmFile(e.ctx, member, &write.Key{Value: "confirm-" + sum, Fingerprint: sum}, e.tender, deliverable,
			svcauth.FileConfirm{UploadID: u.ID, SHA256: sum, SectionRecordVersion: 1})
		return got, err
	}
	_, err = confirm(hexSum(body))
	assert.Equal(t, "UPLOAD_NOT_FOUND", codeName(t, err), "nothing was uploaded yet (§7.3.7 step 5)")
	e.stageUpload(section, u.ID, []byte("%PDF tampered"))
	_, err = confirm(hexSum(body))
	assert.Equal(t, "UPLOAD_HASH_MISMATCH", codeName(t, err))
	e.stageUpload(section, u.ID, body)

	got, err := confirm(hexSum(body))
	require.NoError(t, err)
	assert.Equal(t, authoring.SectionDrafting, got.SectionState, "the Section waits for the file's scan (§7.3.7 step 7)")
	require.NotNil(t, got.Version.FileName)
	assert.Equal(t, "bond.pdf", *got.Version.FileName)
	assert.Equal(t, hexSum(body), got.Version.ContentHash)

	e.clearFile(t, got.Version.ID)

	var sectionState, deliverableState string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT s.state::text, d.state::text FROM section s
		JOIN deliverable d ON d.id = s.deliverable_id WHERE s.id = $1`, section).Scan(&sectionState, &deliverableState))
	assert.Equal(t, "approved", sectionState, "a Section declaring no tier is approved by its cleared file (§7.3.7 step 15)")
	assert.Equal(t, "approved", deliverableState, "every mandatory Section filed approves the Deliverable")

	var isFile bool
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT (payload::jsonb -> 'data' ->> 'is_file')::boolean FROM outbox_events
		WHERE ordering_key = $1 AND event_type = 'TenderSectionSubmitted'`, e.tender.String()).Scan(&isFile))
	assert.True(t, isFile)
}

func TestFileUploadRefusals(t *testing.T) {
	e := newAuthoringEnv(t)
	deliverable, _ := e.fileDeliverable(t)
	upload := func(id identity.Identity, deliverableID uuid.UUID, section *uuid.UUID, size int64) error {
		_, err := e.svc.FileUploadURL(e.ctx, id, &write.Key{Value: uuid.NewString(), Fingerprint: "f"}, e.tender, deliverableID,
			svcauth.FileUpload{SectionID: section, FileName: "a.pdf", MediaType: "application/pdf", SizeBytes: size, SHA256: hexSum([]byte("a"))})
		return err
	}
	method := e.section(t, "method")
	assert.Equal(t, "FILE_UPLOAD_NOT_ALLOWED", codeName(t, upload(e.preparator, e.deliverable, &method, 1)),
		"a Section that declares a tier on a Deliverable with Sections takes no file (§7.3.7 step 1)")
	assert.Equal(t, "UPLOAD_TOO_LARGE", codeName(t, upload(e.preparator, deliverable, nil, 1<<40)))
	outsider := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{finDept: identity.LevelApprover}}
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, upload(outsider, deliverable, nil, 1)), "a member of the owning department (§7.3.7 step 2)")
}

func TestFileVersionWritesFailWholeOnAnyDependencyFailure(t *testing.T) {
	e := newAuthoringEnv(t)
	deliverable, section := e.fileDeliverable(t)
	member := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{engDept: identity.LevelPreparator}}
	body := []byte("%PDF bid bond")
	f := newArmedFaults(t)
	svc := e.failing(f)

	var uploaded svcauth.UploadURL
	failed := failEveryDependency(t, f, e.id.TenantID, func(attempt int) error {
		var err error
		uploaded, err = svc.FileUploadURL(e.ctx, member, &write.Key{Value: fmt.Sprintf("upload-%d", attempt), Fingerprint: "u"}, e.tender, deliverable,
			svcauth.FileUpload{FileName: "bond.pdf", MediaType: "application/pdf", SizeBytes: int64(len(body)), SHA256: hexSum(body)})
		return err
	})
	assert.Contains(t, failed, "Objects.PresignPut")
	e.stageUpload(section, uploaded.ID, body)

	head := newArmedFaults(t)
	svcHead := e.failing(head)
	err := failNamedCall(t, head, "Objects.Head", func() error {
		_, _, err := svcHead.ConfirmFile(e.ctx, member, &write.Key{Value: uuid.NewString(), Fingerprint: "head"}, e.tender, deliverable,
			svcauth.FileConfirm{UploadID: uploaded.ID, SHA256: hexSum(body), SectionRecordVersion: 1})
		return err
	})
	assert.Equal(t, "OBJECT_STORE_UNAVAILABLE", codeName(t, err))

	failed = failEveryDependency(t, f, e.id.TenantID, func(attempt int) error {
		_, _, err := svc.ConfirmFile(e.ctx, member, &write.Key{Value: fmt.Sprintf("confirm-%d", attempt), Fingerprint: "c"}, e.tender, deliverable,
			svcauth.FileConfirm{UploadID: uploaded.ID, SHA256: hexSum(body), SectionRecordVersion: 1})
		return err
	})
	assert.Contains(t, failed, "Objects.Head")
	assert.Contains(t, failed, "Evidence.Append")
	var approved string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state FROM section WHERE id = $1`, section).Scan(&approved))
	assert.Equal(t, "drafting", approved, "the run no failure reached filed the version, which waits for its scan")
}

// authoringFileSection declares one Section of a file Deliverable.
type authoringFileSection struct {
	tiers     []int16
	mandatory bool
}

var (
	authoringFileTierless = authoringFileSection{tiers: []int16{}, mandatory: true}
	authoringFilePrepare  = authoringFileSection{tiers: []int16{1}, mandatory: true}
)

// authoringFileScene is one uploaded file and who confirms it where.
type authoringFileScene struct {
	api         *httpAPI
	who         identity.Identity
	tender      uuid.UUID
	deliverable uuid.UUID
	section     uuid.UUID
	upload      uuid.UUID
	content     []byte
}

// authoringFileRows are the rows a confirmation writes.
type authoringFileRows struct{ versions, submitted, changed, content, moves int }

func authoringFileRowsOf(t *testing.T, e *authHTTP, section uuid.UUID) authoringFileRows {
	t.Helper()
	count := func(query string, args ...any) int {
		var n int
		require.NoError(t, admin(t).QueryRow(context.Background(), query, args...).Scan(&n))
		return n
	}
	return authoringFileRows{
		versions:  count(`SELECT count(*) FROM content_version WHERE section_id = $1`, section),
		submitted: count(`SELECT count(*) FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderSectionSubmitted'`, e.tender.String()),
		changed:   count(`SELECT count(*) FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderDeliverableChanged'`, e.tender.String()),
		content:   count(`SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'ContentSubmitted'`, e.tender),
		moves:     count(`SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'DeliverableMoved'`, e.tender),
	}
}

func authoringFileExec(t *testing.T, query string, args ...any) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), query, args...)
	require.NoError(t, err)
}

// authoringFileDeliverable inserts a native-file Deliverable of the Stage, owned by the engineering department, with
// the Sections in position order. nodes gives it a prepare and a review node.
func authoringFileDeliverable(t *testing.T, e *authHTTP, nodes bool, sections ...authoringFileSection) (uuid.UUID, []uuid.UUID) {
	t.Helper()
	deliverable := uuid.New()
	var prepare, review *string
	if nodes {
		prepare, review = new("Eng/Prep"), new("Eng/Review")
	}
	authoringFileExec(t, `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title, profile_version, eligibility,
		native_file, owning_department_id, prepare_node_key, review_node_key)
		VALUES ($1, $2, $3, $4, $5, 'Bid bond', 'v7', 'not_generatable', true, $6, $7, $8)`,
		deliverable, e.id.TenantID, e.tender, e.stage, "bond-"+deliverable.String(), engDept, prepare, review)
	ids := make([]uuid.UUID, len(sections))
	for i, s := range sections {
		ids[i] = uuid.New()
		authoringFileExec(t, `INSERT INTO section (id, tenant_id, deliverable_id, tender_id, position, title, mandatory, tiers)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			ids[i], e.id.TenantID, deliverable, e.tender, i+1, fmt.Sprintf("Section %d", i+1), s.mandatory, s.tiers)
	}
	return deliverable, ids
}

// authoringFileUploaded uploads a file to the first Section of a new Deliverable through the routes, as the
// preparator who holds the prepare step, and puts the object in the store.
func authoringFileUploaded(t *testing.T, e *authHTTP, nodes bool, sections ...authoringFileSection) authoringFileScene {
	t.Helper()
	deliverable, ids := authoringFileDeliverable(t, e, nodes, sections...)
	content := []byte("%PDF bid bond " + deliverable.String())
	slot := e.api.keyed(e.preparator, http.MethodPost, e.path("deliverables", deliverable.String(), "file-upload-urls"), map[string]any{
		"section_id": ids[0], "file_name": "bond.pdf", "media_type": "application/pdf", "size_bytes": len(content), "sha256": hexSum(content),
	}).ok(t, http.StatusCreated).JSON(t)
	upload := uuid.MustParse(slot["upload_id"].(string))
	e.stageUpload(ids[0], upload, content)
	return authoringFileScene{api: e.api, who: e.preparator, tender: e.tender, deliverable: deliverable, section: ids[0], upload: upload, content: content}
}

// authoringFileConfirm confirms the scene's upload with the Section record version, under the key or a fresh one.
func authoringFileConfirm(t *testing.T, s authoringFileScene, version int64, key string) *apiResponse {
	t.Helper()
	if key == "" {
		key = uuid.NewString()
	}
	return s.api.do(s.who, http.MethodPut, "/api/v1/tenders/"+s.tender.String()+"/deliverables/"+s.deliverable.String()+"/file",
		map[string]any{"upload_id": s.upload, "sha256": hexSum(s.content), "section_record_version": version}, "Idempotency-Key", key)
}

// authoringFileAPI is the Authoring routes over the real services of the env, with the dependencies replace swaps.
func authoringFileAPI(t *testing.T, e *authHTTP, replace func(d *svcauth.Deps)) *httpAPI {
	t.Helper()
	d := e.deps
	replace(&d)
	return newHTTPAPI(t, authoringhttp.Routes(authoringhttp.Services{Reads: e.reads, Authoring: svcauth.New(d)}))
}

// authoringFileRestrictedAPI restricts the Tender and answers the caller's one grant check with the grant.
func authoringFileRestrictedAPI(t *testing.T, e *authHTTP, caller identity.Identity, grant access.Grant) *httpAPI {
	t.Helper()
	authoringFileExec(t, `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	ctrl := gomock.NewController(t)
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	sysDepts.EXPECT().Resolve(gomock.Any(), e.id.TenantID).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().Check(gomock.Any(), e.id.TenantID, e.tender, caller.UserID, gomock.Any()).Return(grant, nil).Times(1)
	tenders := svclc.NewTenders(svclc.NewAccess(sysDepts, grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(), e.writes, openCrypto{})
	return authoringFileAPI(t, e, func(d *svcauth.Deps) { d.Tenders = svclc.NewGate(tenders) })
}

// authoringFileDownEngine is the workflow engine with the open-steps read failing.
type authoringFileDownEngine struct{ *fakeEngine }

func (authoringFileDownEngine) OpenSteps(context.Context, identity.Identity, *uuid.UUID, *uuid.UUID) ([]portlc.Step, error) {
	return nil, errors.New("engine unreachable")
}

// authoringFileSealedCrypto is the encrypter with every read of a sealed value failing.
type authoringFileSealedCrypto struct {
	openCrypto
	err error
}

func (c authoringFileSealedCrypto) Decrypt(context.Context, uuid.UUID, []port.Protected) ([][]byte, error) {
	return nil, c.err
}

// authoringUploadBody is a valid upload request for the content, with the Section and file name given.
func authoringUploadBody(section uuid.UUID, fileName string, content []byte) map[string]any {
	return map[string]any{"section_id": section, "file_name": fileName, "media_type": "application/pdf", "size_bytes": len(content), "sha256": hexSum(content)}
}

func TestFileUploadRoute_FileNameLength_AcceptsTheLimitAndRefusesOneOver(t *testing.T) {
	cases := []struct {
		name   string
		length int
		status int
	}{
		{"255 characters", 255, http.StatusCreated},
		{"256 characters", 256, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			deliverable, ids := authoringFileDeliverable(t, e, false, authoringFileTierless)
			content := []byte("%PDF " + deliverable.String())

			resp := e.api.keyed(e.preparator, http.MethodPost, e.path("deliverables", deliverable.String(), "file-upload-urls"),
				authoringUploadBody(ids[0], strings.Repeat("a", tc.length), content))

			if tc.status == http.StatusCreated {
				assert.NotEmpty(t, resp.ok(t, tc.status).JSON(t)["upload_id"])
				return
			}
			resp.refused(t, tc.status, "VALIDATION_FAILED")
			assert.Contains(t, string(resp.Body), "file_name")
		})
	}
}

func TestFileUploadRoute_RestrictedTenderBelowEdit_Returns403AndKeepsNoKey(t *testing.T) {
	cases := []struct {
		name  string
		grant access.Grant
	}{
		{"a view grant", access.Grant{Level: access.LevelView}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			deliverable, ids := authoringFileDeliverable(t, e, false, authoringFileTierless)
			content := []byte("%PDF " + deliverable.String())
			api := authoringFileRestrictedAPI(t, e, e.preparator, tc.grant)
			keys := func() (n int) {
				require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM idempotency_key WHERE tenant_id = $1`, e.id.TenantID).Scan(&n))
				return n
			}
			before := keys()

			api.keyed(e.preparator, http.MethodPost, e.path("deliverables", deliverable.String(), "file-upload-urls"),
				authoringUploadBody(ids[0], "bond.pdf", content)).refused(t, http.StatusForbidden, "GRANT_LEVEL_INSUFFICIENT")

			assert.Equal(t, before, keys(), "the refusal comes before the key is claimed")
		})
	}
}

func TestFileUploadRoute_SameKeyAfterTheDeliverableLeftPreparation_AnswersTheFirstUpload(t *testing.T) {
	e := newAuthHTTP(t)
	deliverable, ids := authoringFileDeliverable(t, e, false, authoringFileTierless)
	content := []byte("%PDF " + deliverable.String())
	path := e.path("deliverables", deliverable.String(), "file-upload-urls")
	body := authoringUploadBody(ids[0], "bond.pdf", content)
	key := uuid.NewString()
	first := e.api.do(e.preparator, http.MethodPost, path, body, "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
	authoringFileExec(t, `UPDATE deliverable SET state = 'in_preparation' WHERE id = $1`, deliverable)
	authoringFileExec(t, `UPDATE deliverable SET state = 'in_review' WHERE id = $1`, deliverable)

	replayed := e.api.do(e.preparator, http.MethodPost, path, body, "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)

	assert.Equal(t, first["upload_id"], replayed["upload_id"])
	assert.NotEmpty(t, replayed["url"], "the replay carries a presigned URL")
}

func TestFileUploadRoute_TieredSectionHolderWithNoLevelInTheOwningDepartment_Returns403AndKeepsNoKey(t *testing.T) {
	e := newAuthHTTP(t)
	deliverable, ids := authoringFileDeliverable(t, e, true, authoringFilePrepare)
	content := []byte("%PDF " + deliverable.String())
	elsewhere := identity.Identity{TenantID: e.id.TenantID, UserID: e.preparator.UserID, Departments: map[uuid.UUID]identity.Level{finDept: identity.LevelApprover}}
	keys := func() (n int) {
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM idempotency_key WHERE tenant_id = $1`, e.id.TenantID).Scan(&n))
		return n
	}
	before := keys()

	e.api.keyed(elsewhere, http.MethodPost, e.path("deliverables", deliverable.String(), "file-upload-urls"),
		authoringUploadBody(ids[0], "bond.pdf", content)).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")

	assert.Equal(t, before, keys(), "the refusal comes before the key is claimed")
}

func TestFileConfirmRoute_TieredSectionHolderWithNoLevelInTheOwningDepartment_Returns403AndWritesNothing(t *testing.T) {
	e := newAuthHTTP(t)
	s := authoringFileUploaded(t, e, true, authoringFilePrepare)
	s.who = identity.Identity{TenantID: e.id.TenantID, UserID: e.preparator.UserID, Departments: map[uuid.UUID]identity.Level{finDept: identity.LevelApprover}}
	before := authoringFileRowsOf(t, e, s.section)

	authoringFileConfirm(t, s, 1, "").refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")

	assert.Equal(t, before, authoringFileRowsOf(t, e, s.section), "a refused confirmation writes no version, entry or event")
}

// authoringFileMovedStore sends the Deliverable to review just before the confirmation locks it.
type authoringFileMovedStore struct {
	portauth.Store
	admin *pgx.Conn
}

func (s authoringFileMovedStore) LockDeliverable(ctx context.Context, tenantID, tenderID, deliverableID uuid.UUID) (authoring.Deliverable, error) {
	bounded, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := s.admin.Exec(bounded, `UPDATE deliverable SET state = 'in_review' WHERE id = $1`, deliverableID); err != nil {
		return authoring.Deliverable{}, err
	}
	return s.Store.LockDeliverable(ctx, tenantID, tenderID, deliverableID)
}

// A filed version takes its Section to the tier its declaration allows, and a Deliverable with no step to move it is
// approved with it; the version is recorded with its entry and event (§7.3.7).
func TestFileConfirmRoute_AcceptedFile_MovesTheSectionAndRecordsTheVersion(t *testing.T) {
	cases := []struct {
		name        string
		nodes       bool
		section     authoringFileSection
		state       string
		tier        float64
		deliverable string
		moved       int
	}{
		{"no tier and no node", false, authoringFileTierless, "approved", 0, "approved", 1},
		{"a prepare tier only", true, authoringFilePrepare, "approved", 1, "in_preparation", 1},
		{"a review tier above prepare", true, authoringFileSection{mandatory: true, tiers: []int16{1, 2}}, "in_review", 1, "in_preparation", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			s := authoringFileUploaded(t, e, tc.nodes, tc.section)
			before := authoringFileRowsOf(t, e, s.section)

			got := authoringFileConfirm(t, s, 1, "").ok(t, http.StatusCreated).JSON(t)

			assert.Equal(t, "drafting", got["section_state"])
			e.clearFile(t, uuid.MustParse(got["id"].(string)))
			var sectionState, deliverableState string
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT s.state::text, d.state::text FROM section s
				JOIN deliverable d ON d.id = s.deliverable_id WHERE s.id = $1`, s.section).Scan(&sectionState, &deliverableState))
			assert.Equal(t, tc.state, sectionState)
			assert.Equal(t, tc.deliverable, deliverableState)
			after := authoringFileRowsOf(t, e, s.section)
			assert.Equal(t, 1, after.versions)
			assert.Equal(t, before.content+1, after.content)
			assert.Equal(t, before.submitted+1, after.submitted)
			assert.Equal(t, before.moves+tc.moved, after.moves)
			assert.Equal(t, before.changed+tc.moved, after.changed)
			events := authoringIssueJSONRows(t, `SELECT (payload::jsonb -> 'data')::text FROM outbox_events WHERE ordering_key = $1
				AND event_type = 'TenderSectionSubmitted'`, e.tender.String())
			require.Len(t, events, 1)
			assert.Subset(t, events[0], map[string]any{"section_id": s.section.String(), "deliverable_id": s.deliverable.String(), "is_file": true,
				"from_generation": false, "section_state": tc.state, "tier_reached": tc.tier, "version_no": 1.0})
		})
	}
}

func TestFileConfirmRoute_Refused_AnswersItsCodeAndWritesNothing(t *testing.T) {
	setState := func(states ...string) func(*testing.T, *authHTTP, *authoringFileScene) {
		return func(t *testing.T, _ *authHTTP, s *authoringFileScene) {
			for _, state := range states {
				authoringFileExec(t, `UPDATE deliverable SET state = $2::deliverable_state WHERE id = $1`, s.deliverable, state)
			}
		}
	}
	cases := []struct {
		name    string
		tiered  bool
		status  int
		code    string
		arrange func(t *testing.T, e *authHTTP, s *authoringFileScene)
	}{
		{"a restricted Tender where the grant is below edit", false, http.StatusForbidden, "GRANT_LEVEL_INSUFFICIENT",
			func(t *testing.T, e *authHTTP, s *authoringFileScene) {
				s.api = authoringFileRestrictedAPI(t, e, s.who, access.Grant{Level: access.LevelView})
			}},
		{"a restricted Tender where the caller has no grant", false, http.StatusNotFound, "TENDER_NOT_FOUND",
			func(t *testing.T, e *authHTTP, s *authoringFileScene) {
				s.api = authoringFileRestrictedAPI(t, e, s.who, access.Grant{})
			}},
		{"a Section without tiers and a caller with no level in the owning department", false, http.StatusForbidden, "ROLE_INSUFFICIENT",
			func(t *testing.T, e *authHTTP, s *authoringFileScene) {
				s.who = identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{finDept: identity.LevelApprover}}
			}},
		{"a tiered Section while the workflow engine's open-steps read fails", true, http.StatusServiceUnavailable, "WORKFLOW_ENGINE_UNAVAILABLE",
			func(t *testing.T, e *authHTTP, s *authoringFileScene) {
				s.api = authoringFileAPI(t, e, func(d *svcauth.Deps) { d.Engine = authoringFileDownEngine{e.engine} })
			}},
		{"a Deliverable that is no longer a native-file one and has a tiered Section", true, http.StatusConflict, "FILE_UPLOAD_NOT_ALLOWED",
			func(t *testing.T, _ *authHTTP, s *authoringFileScene) {
				authoringFileExec(t, `UPDATE deliverable SET native_file = false WHERE id = $1`, s.deliverable)
			}},
		{"a Section that is no longer in the Deliverable", false, http.StatusConflict, "FILE_UPLOAD_NOT_ALLOWED",
			func(t *testing.T, _ *authHTTP, s *authoringFileScene) {
				authoringFileExec(t, `DELETE FROM section WHERE id = $1`, s.section)
			}},
		{"an abandoned Section", false, http.StatusConflict, "SECTION_STATE_CONFLICT",
			func(t *testing.T, _ *authHTTP, s *authoringFileScene) {
				authoringFileExec(t, `UPDATE section SET state = 'abandoned' WHERE id = $1`, s.section)
			}},
		{"a hash that is not the upload's", false, http.StatusUnprocessableEntity, "UPLOAD_HASH_MISMATCH",
			func(t *testing.T, _ *authHTTP, s *authoringFileScene) { s.content = []byte("another file") }},
		{"a Deliverable that goes to review between the check and the lock", false, http.StatusConflict, "DELIVERABLE_STATE_CONFLICT",
			func(t *testing.T, e *authHTTP, s *authoringFileScene) {
				authoringFileExec(t, `UPDATE deliverable SET state = 'in_preparation' WHERE id = $1`, s.deliverable)
				conn := admin(t)
				s.api = authoringFileAPI(t, e, func(d *svcauth.Deps) { d.Store = authoringFileMovedStore{Store: d.Store, admin: conn} })
			}},
		{"a closed Tender", false, http.StatusConflict, "TENDER_CLOSED",
			func(t *testing.T, e *authHTTP, _ *authoringFileScene) { closeTender(t, e.tender) }},
		{"a Deliverable in review", false, http.StatusConflict, "DELIVERABLE_STATE_CONFLICT", setState("in_preparation", "in_review")},
		{"an approved Deliverable", false, http.StatusConflict, "DELIVERABLE_STATE_CONFLICT", setState("in_preparation", "approved")},
		{"an abandoned Deliverable", false, http.StatusConflict, "DELIVERABLE_STATE_CONFLICT", setState("in_preparation", "abandoned")},
		{"a Deliverable that is not on the path's Tender", false, http.StatusNotFound, "DELIVERABLE_NOT_FOUND",
			func(t *testing.T, e *authHTTP, s *authoringFileScene) {
				require.NoError(t, admin(t).QueryRow(context.Background(), `INSERT INTO tender (id, tenant_id, title, received_at)
					VALUES (gen_random_uuid(), $1, 'Second works', now()) RETURNING id`, e.id.TenantID).Scan(&s.tender))
				s.who = e.id
			}},
		{"a stored upload record that cannot be decrypted", false, http.StatusServiceUnavailable, "ENCRYPTION_UNAVAILABLE",
			func(t *testing.T, e *authHTTP, s *authoringFileScene) {
				s.api = authoringFileAPI(t, e, func(d *svcauth.Deps) {
					d.Crypto = authoringFileSealedCrypto{err: errcode.New(errcode.EncryptionUnavailable, "")}
				})
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			section := authoringFileTierless
			if tc.tiered {
				section = authoringFilePrepare
			}
			s := authoringFileUploaded(t, e, tc.tiered, section)
			tc.arrange(t, e, &s)
			before := authoringFileRowsOf(t, e, s.section)

			authoringFileConfirm(t, s, 1, "").refused(t, tc.status, tc.code)

			assert.Equal(t, before, authoringFileRowsOf(t, e, s.section), "a refused confirmation writes no version, entry or event")
			assert.Zero(t, before.versions)
		})
	}
}

func TestFileConfirmRoute_FirstContent_DeliverableStateStaysWhenNothingMovesIt(t *testing.T) {
	cases := []struct {
		name     string
		state    string
		sections []authoringFileSection
		want     string
	}{
		{"no Prepare node and another mandatory Section open", "not_started",
			[]authoringFileSection{authoringFileTierless, authoringFileTierless}, "not_started"},
		{"a Deliverable already in preparation", "in_preparation", []authoringFileSection{authoringFileTierless}, "in_preparation"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			s := authoringFileUploaded(t, e, false, tc.sections...)
			if tc.state != "not_started" {
				authoringFileExec(t, `UPDATE deliverable SET state = $2::deliverable_state WHERE id = $1`, s.deliverable, tc.state)
			}
			before := authoringFileRowsOf(t, e, s.section)

			got := authoringFileConfirm(t, s, 1, "").ok(t, http.StatusCreated).JSON(t)

			assert.Equal(t, "drafting", got["section_state"])
			e.clearFile(t, uuid.MustParse(got["id"].(string)))
			assert.Equal(t, "approved", schemaScalar(t, `SELECT state::text FROM section WHERE id = $1`, s.section),
				"a Section declaring no tier is approved by its cleared file")
			var stored string
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM deliverable WHERE id = $1`, s.deliverable).Scan(&stored))
			assert.Equal(t, tc.want, stored)
			after := authoringFileRowsOf(t, e, s.section)
			assert.Equal(t, before.moves, after.moves, "no Deliverable move is logged")
			assert.Equal(t, before.changed, after.changed, "no Deliverable change is announced")
			assert.Equal(t, 1, after.versions)
			assert.Equal(t, before.submitted+1, after.submitted)
		})
	}
}

func TestFileConfirmRoute_SectionRecordVersionNotCurrent_Returns409(t *testing.T) {
	cases := []struct {
		name    string
		version int64
	}{
		{"zero", 0},
		{"negative", -1},
		{"ahead of the Section", 99},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			s := authoringFileUploaded(t, e, false, authoringFileTierless)
			var current int64
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT record_version FROM section WHERE id = $1`, s.section).Scan(&current))
			before := authoringFileRowsOf(t, e, s.section)

			resp := authoringFileConfirm(t, s, tc.version, "")

			resp.refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")
			assert.EqualValues(t, current, resp.JSON(t)["current_record_version"], "the problem names the version the Section holds")
			assert.Equal(t, before, authoringFileRowsOf(t, e, s.section), "the refusal under the locks rolls back the version")
			var state string
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM section WHERE id = $1`, s.section).Scan(&state))
			assert.Equal(t, "not_started", state)
		})
	}
}

// A refusal under the locks keeps no key, so the same key files the version once the request names the current one.
func TestFileConfirmRoute_SameKeyAfterAStaleSectionVersion_FilesTheVersion(t *testing.T) {
	e := newAuthHTTP(t)
	s := authoringFileUploaded(t, e, false, authoringFileTierless)
	key := uuid.NewString()

	authoringFileConfirm(t, s, 99, key).refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")
	authoringFileConfirm(t, s, 1, key).ok(t, http.StatusCreated)

	assert.Equal(t, 1, authoringFileRowsOf(t, e, s.section).versions)
}

func TestFileConfirmRoute_SameKeyReplayed_AnswersTheFirstVersionAndWritesNothingMore(t *testing.T) {
	e := newAuthHTTP(t)
	s := authoringFileUploaded(t, e, false, authoringFileTierless)
	key := uuid.NewString()

	first := authoringFileConfirm(t, s, 1, key).ok(t, http.StatusCreated).JSON(t)
	written := authoringFileRowsOf(t, e, s.section)
	replayed := authoringFileConfirm(t, s, 1, key).ok(t, http.StatusCreated).JSON(t)

	for _, field := range []string{"id", "version_no", "content_hash", "file_name", "section_state", "deliverable_state"} {
		assert.Equal(t, first[field], replayed[field], field)
	}
	assert.Equal(t, written, authoringFileRowsOf(t, e, s.section), "the replay writes no second version, entry or event")
	assert.Equal(t, authoringFileRows{versions: 1, submitted: 0, changed: written.changed, content: 1, moves: written.moves}, written,
		"the Section is announced once the file is clean")
}

func TestFileConfirmRoute_SameUploadWithTwoKeys_RecordsTwoVersionsOfOneObject(t *testing.T) {
	e := newAuthHTTP(t)
	s := authoringFileUploaded(t, e, false, authoringFileTierless, authoringFileTierless)

	first := authoringFileConfirm(t, s, 1, "").ok(t, http.StatusCreated).JSON(t)
	var current int64
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT record_version FROM section WHERE id = $1`, s.section).Scan(&current))
	second := authoringFileConfirm(t, s, current, "").ok(t, http.StatusCreated).JSON(t)

	assert.NotEqual(t, first["id"], second["id"], "a second key confirms the upload again")
	assert.EqualValues(t, 1, first["version_no"])
	assert.EqualValues(t, 2, second["version_no"])
	assert.Equal(t, first["content_hash"], second["content_hash"])
	var objects int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(DISTINCT object_key) FROM content_version WHERE section_id = $1`, s.section).Scan(&objects))
	assert.Equal(t, 1, objects, "both versions name the one object, which is never deleted")
	assert.Equal(t, 2, authoringFileRowsOf(t, e, s.section).versions)
}

func TestFileConfirmRoute_UnrestrictedTender_NamesTheDepartmentAndTheOtherOpenStepHolders(t *testing.T) {
	e := newAuthHTTP(t)
	other, reviewer, finished, stranger := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	step := func(node, status string, holders ...uuid.UUID) portlc.Step {
		return portlc.Step{ID: uuid.New(), InstanceID: e.instance, NodeKey: node, Status: status, RecordVersion: 1, Holders: holders}
	}
	e.engine.steps = []portlc.Step{
		step("Eng/Prep", "READY", e.preparator.UserID, other),
		step("Eng/Review", "IN_PROGRESS", reviewer, other, e.preparator.UserID),
		step("Eng/Prep", "COMPLETED", finished),
		step("Ops/Next", "READY", stranger),
	}
	s := authoringFileUploaded(t, e, true, authoringFilePrepare)

	got1 := authoringFileConfirm(t, s, 1, "").ok(t, http.StatusCreated).JSON(t)
	e.clearFile(t, uuid.MustParse(got1["id"].(string)))

	var raw []byte
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT (payload::jsonb -> 'data' -> 'recipients')::text FROM outbox_events
		WHERE ordering_key = $1 AND event_type = 'TenderSectionSubmitted'`, e.tender.String()).Scan(&raw))
	var got []map[string]any
	require.NoError(t, json.Unmarshal(raw, &got))
	assert.Equal(t, []map[string]any{
		{"kind": "department", "id": engDept.String()},
		{"kind": "user", "id": other.String()},
		{"kind": "user", "id": reviewer.String()},
	}, got, "the owning department first, then each other holder of an open step once, and never the caller")
}

func TestFileConfirmRoute_TenderWithNoKeyTenderInformation_Returns201WithNullVersion(t *testing.T) {
	e := newAuthHTTP(t)
	s := authoringFileUploaded(t, e, false, authoringFileTierless)

	got := authoringFileConfirm(t, s, 1, "").ok(t, http.StatusCreated).JSON(t)

	require.Contains(t, got, "kti_version_id")
	assert.Nil(t, got["kti_version_id"])
	e.clearFile(t, uuid.MustParse(got["id"].(string)))
	var kind *string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT jsonb_typeof(payload::jsonb -> 'data' -> 'kti_version_id') FROM outbox_events
		WHERE ordering_key = $1 AND event_type = 'TenderSectionSubmitted'`, e.tender.String()).Scan(&kind))
	require.NotNil(t, kind, "the event carries the field")
	assert.Equal(t, "null", *kind)
}

func TestFileConfirmRoute_LockFails_Answers500AndWritesNothing(t *testing.T) {
	for _, target := range []string{"Tenders.Lock", "Store.LockDeliverable", "Store.LockSection"} {
		t.Run(target, func(t *testing.T) {
			e := newAuthHTTP(t)
			s := authoringFileUploaded(t, e, false, authoringFileTierless)
			before := authoringFileRowsOf(t, e, s.section)
			f := newArmedFaults(t)
			s.api = authoringFileAPI(t, e, func(d *svcauth.Deps) { *d = faultyAuthoringDeps(f, *d) })

			var resp *apiResponse
			reached := false
			for call := 1; call <= 40 && !reached; call++ {
				f.arm(call)
				resp = authoringFileConfirm(t, s, 1, "")
				name, fired := f.result()
				f.arm(0)
				require.True(t, fired, "%s is called before the request ends", target)
				reached = name == target
			}
			require.True(t, reached, "the request never reached %s", target)

			resp.refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
			assert.Equal(t, before, authoringFileRowsOf(t, e, s.section), "a failed lock leaves no version, entry or event")
		})
	}
}

func TestFileConfirmRoute_UnknownUploadWithoutAccessToTheTender_AnswersTheAccessRefusalNotUploadNotFound(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		code    string
		arrange func(t *testing.T, e *authHTTP, s *authoringFileScene)
	}{
		{"a restricted Tender where the caller has no grant", http.StatusNotFound, "TENDER_NOT_FOUND",
			func(t *testing.T, e *authHTTP, s *authoringFileScene) {
				s.api = authoringFileRestrictedAPI(t, e, s.who, access.Grant{})
			}},
		{"a restricted Tender where the grant is below edit", http.StatusForbidden, "GRANT_LEVEL_INSUFFICIENT",
			func(t *testing.T, e *authHTTP, s *authoringFileScene) {
				s.api = authoringFileRestrictedAPI(t, e, s.who, access.Grant{Level: access.LevelView})
			}},
		{"a closed Tender", http.StatusConflict, "TENDER_CLOSED",
			func(t *testing.T, e *authHTTP, _ *authoringFileScene) { closeTender(t, e.tender) }},
		{"an open Tender", http.StatusNotFound, "UPLOAD_NOT_FOUND", func(*testing.T, *authHTTP, *authoringFileScene) {}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			s := authoringFileUploaded(t, e, false, authoringFileTierless)
			tc.arrange(t, e, &s)
			s.upload = uuid.New()
			before := authoringFileRowsOf(t, e, s.section)

			authoringFileConfirm(t, s, 1, "").refused(t, tc.status, tc.code)

			assert.Equal(t, before, authoringFileRowsOf(t, e, s.section))
		})
	}
}

func TestFileConfirmRoute_UploadOfAnotherDeliverable_Answers404UploadNotFound(t *testing.T) {
	e := newAuthHTTP(t)
	s := authoringFileUploaded(t, e, false, authoringFileTierless)
	other, _ := authoringFileDeliverable(t, e, false, authoringFileTierless)
	s.deliverable = other
	before := authoringFileRowsOf(t, e, s.section)

	authoringFileConfirm(t, s, 1, "").refused(t, http.StatusNotFound, "UPLOAD_NOT_FOUND")

	assert.Equal(t, before, authoringFileRowsOf(t, e, s.section))
}

func TestFileConfirmRoute_SectionIdOtherThanTheUploads_Answers404UploadNotFound(t *testing.T) {
	e := newAuthHTTP(t)
	s := authoringFileUploaded(t, e, false, authoringFileTierless)
	before := authoringFileRowsOf(t, e, s.section)

	s.api.keyed(s.who, http.MethodPut, "/api/v1/tenders/"+s.tender.String()+"/deliverables/"+s.deliverable.String()+"/file",
		map[string]any{"upload_id": s.upload, "section_id": uuid.New(), "sha256": hexSum(s.content), "section_record_version": 1}).
		refused(t, http.StatusNotFound, "UPLOAD_NOT_FOUND")

	assert.Equal(t, before, authoringFileRowsOf(t, e, s.section))
}

func TestFileConfirmRoute_TieredSectionWithoutAnOpenPrepareStep_Returns403NotStepHolder(t *testing.T) {
	cases := []struct {
		name    string
		arrange func(t *testing.T, e *authHTTP, s *authoringFileScene)
	}{
		{"the caller holds no open step", func(_ *testing.T, e *authHTTP, _ *authoringFileScene) { e.engine.steps = nil }},
		{"the Stage has no workflow instance", func(t *testing.T, e *authHTTP, s *authoringFileScene) {
			s.api = authoringFileAPI(t, e, func(d *svcauth.Deps) { d.Reads = authoringNoInstanceReads{d.Reads} })
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			s := authoringFileUploaded(t, e, true, authoringFilePrepare)
			tc.arrange(t, e, &s)
			before := authoringFileRowsOf(t, e, s.section)

			authoringFileConfirm(t, s, 1, "").refused(t, http.StatusForbidden, "NOT_STEP_HOLDER")

			assert.Equal(t, before, authoringFileRowsOf(t, e, s.section))
		})
	}
}

func TestFileUploadRoute_SizeAtTheLimit_Returns201AndOneByteOverReturns413(t *testing.T) {
	const limit = 1 << 30
	cases := []struct {
		name   string
		size   int64
		status int
	}{
		{"the maximum", limit, http.StatusCreated},
		{"one byte over", limit + 1, http.StatusRequestEntityTooLarge},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			deliverable, ids := authoringFileDeliverable(t, e, false, authoringFileTierless)
			body := authoringUploadBody(ids[0], "bond.pdf", []byte("%PDF"))
			body["size_bytes"] = tc.size

			resp := e.api.keyed(e.preparator, http.MethodPost, e.path("deliverables", deliverable.String(), "file-upload-urls"), body)

			if tc.status == http.StatusCreated {
				resp.ok(t, tc.status)
				return
			}
			resp.refused(t, tc.status, "UPLOAD_TOO_LARGE")
			assert.EqualValues(t, limit, resp.JSON(t)["max_bytes"])
		})
	}
}

func TestFileConfirmRoute_SameKeyAfterTheUploadRecordWasPurged_AnswersTheFirstVersion(t *testing.T) {
	e := newAuthHTTP(t)
	s := authoringFileUploaded(t, e, false, authoringFileTierless)
	key := uuid.NewString()
	first := authoringFileConfirm(t, s, 1, key).ok(t, http.StatusCreated).JSON(t)
	written := authoringFileRowsOf(t, e, s.section)
	authoringFileExec(t, `DELETE FROM idempotency_key WHERE tenant_id = $1 AND result_type = 'file_upload' AND result_id = $2`, e.id.TenantID, s.upload)

	replayed := authoringFileConfirm(t, s, 1, key).ok(t, http.StatusCreated).JSON(t)

	for _, field := range []string{"id", "version_no", "content_hash", "file_name", "section_state", "deliverable_state"} {
		assert.Equal(t, first[field], replayed[field], field)
	}
	assert.Equal(t, written, authoringFileRowsOf(t, e, s.section), "the replay writes nothing")
}

func TestFileConfirmRoute_StoredSizeDiffersFromTheRecordedOne_Returns422WithTheHashMismatchCode(t *testing.T) {
	e := newAuthHTTP(t)
	deliverable, ids := authoringFileDeliverable(t, e, false, authoringFileTierless)
	content := []byte("%PDF " + deliverable.String())
	body := authoringUploadBody(ids[0], "bond.pdf", content)
	body["size_bytes"] = len(content) + 1
	slot := e.api.keyed(e.preparator, http.MethodPost, e.path("deliverables", deliverable.String(), "file-upload-urls"), body).ok(t, http.StatusCreated).JSON(t)
	upload := uuid.MustParse(slot["upload_id"].(string))
	e.stageUpload(ids[0], upload, content)
	s := authoringFileScene{api: e.api, who: e.preparator, tender: e.tender, deliverable: deliverable, section: ids[0], upload: upload, content: content}

	authoringFileConfirm(t, s, 1, "").refused(t, http.StatusUnprocessableEntity, "UPLOAD_HASH_MISMATCH")

	assert.Zero(t, authoringFileRowsOf(t, e, s.section).versions, "the checksum matches, the size does not, and nothing is recorded")
}

func TestFileConfirmRoute_SectionWithAnOpenRequiredFactGap_Returns201AndLeavesTheGapOpen(t *testing.T) {
	e := newAuthHTTP(t)
	s := authoringFileUploaded(t, e, false, authoringFileTierless)
	gap := uuid.New()
	authoringFileExec(t, `INSERT INTO gap (id, tenant_id, tender_id, source, subject_key, section_id, protected)
		VALUES ($1, $2, $3, 'required_fact', 'liquidated_damages', $4, 'p')`, gap, e.id.TenantID, e.tender, s.section)

	authoringFileConfirm(t, s, 1, "").ok(t, http.StatusCreated)

	var state string
	var total int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM gap WHERE id = $1`, gap).Scan(&state))
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM gap WHERE section_id = $1`, s.section).Scan(&total))
	assert.Equal(t, "open", state, "a file version names no fact, so it closes no gap")
	assert.Equal(t, 1, total, "and raises none")
}

func TestFileUploadRoute_NoSectionResolves_Returns409FileUploadNotAllowed(t *testing.T) {
	cases := []struct {
		name  string
		build func(t *testing.T, e *authHTTP) (deliverable uuid.UUID, body func(content []byte) map[string]any)
	}{
		{"a section_id that names no Section", func(t *testing.T, e *authHTTP) (uuid.UUID, func([]byte) map[string]any) {
			d, _ := authoringFileDeliverable(t, e, false, authoringFileTierless)
			return d, func(c []byte) map[string]any { return authoringUploadBody(uuid.New(), "a.pdf", c) }
		}},
		{"a Section of another Deliverable", func(t *testing.T, e *authHTTP) (uuid.UUID, func([]byte) map[string]any) {
			d, _ := authoringFileDeliverable(t, e, false, authoringFileTierless)
			_, others := authoringFileDeliverable(t, e, false, authoringFileTierless)
			return d, func(c []byte) map[string]any { return authoringUploadBody(others[0], "a.pdf", c) }
		}},
		{"a Deliverable that is not native-file and names no Section", func(t *testing.T, e *authHTTP) (uuid.UUID, func([]byte) map[string]any) {
			d, _ := authoringFileDeliverable(t, e, false, authoringFileTierless)
			authoringFileExec(t, `UPDATE deliverable SET native_file = false WHERE id = $1`, d)
			return d, func(c []byte) map[string]any {
				b := authoringUploadBody(uuid.New(), "a.pdf", c)
				delete(b, "section_id")
				return b
			}
		}},
		{"a native-file Deliverable that has no Section", func(t *testing.T, e *authHTTP) (uuid.UUID, func([]byte) map[string]any) {
			d, _ := authoringFileDeliverable(t, e, false)
			return d, func(c []byte) map[string]any {
				b := authoringUploadBody(uuid.New(), "a.pdf", c)
				delete(b, "section_id")
				return b
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			deliverable, body := tc.build(t, e)
			keys := func() (n int) {
				require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM idempotency_key WHERE tenant_id = $1`, e.id.TenantID).Scan(&n))
				return n
			}
			before := keys()

			e.api.keyed(e.preparator, http.MethodPost, e.path("deliverables", deliverable.String(), "file-upload-urls"), body([]byte("%PDF"))).
				refused(t, http.StatusConflict, "FILE_UPLOAD_NOT_ALLOWED")

			assert.Equal(t, before, keys(), "no upload record is kept")
		})
	}
}

func TestFileUploadRoute_MediaTypeAbsentEmptyOrTooLong_Returns400NamingTheField(t *testing.T) {
	cases := []struct {
		name  string
		media func(body map[string]any)
		ok    bool
	}{
		{"absent", func(b map[string]any) { delete(b, "media_type") }, false},
		{"empty", func(b map[string]any) { b["media_type"] = "" }, false},
		{"255 characters", func(b map[string]any) { b["media_type"] = strings.Repeat("a", 255) }, true},
		{"256 characters", func(b map[string]any) { b["media_type"] = strings.Repeat("a", 256) }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			deliverable, ids := authoringFileDeliverable(t, e, false, authoringFileTierless)
			body := authoringUploadBody(ids[0], "bond.pdf", []byte("%PDF "+deliverable.String()))
			tc.media(body)

			resp := e.api.keyed(e.preparator, http.MethodPost, e.path("deliverables", deliverable.String(), "file-upload-urls"), body)

			if tc.ok {
				resp.ok(t, http.StatusCreated)
				return
			}
			resp.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
			assert.Contains(t, string(resp.Body), `"field":"media_type"`)
		})
	}
}

func TestFileUploadRoute_OversizeUpload_IsRefusedAfterTheAccessAndFileRuleChecks(t *testing.T) {
	const tooLarge = 1 << 40
	cases := []struct {
		name    string
		status  int
		code    string
		arrange func(t *testing.T, e *authHTTP, deliverable uuid.UUID) *httpAPI
	}{
		{"a restricted Tender where the caller has no grant", http.StatusNotFound, "TENDER_NOT_FOUND",
			func(t *testing.T, e *authHTTP, _ uuid.UUID) *httpAPI {
				return authoringFileRestrictedAPI(t, e, e.preparator, access.Grant{})
			}},
		{"a restricted Tender where the grant is below edit", http.StatusForbidden, "GRANT_LEVEL_INSUFFICIENT",
			func(t *testing.T, e *authHTTP, _ uuid.UUID) *httpAPI {
				return authoringFileRestrictedAPI(t, e, e.preparator, access.Grant{Level: access.LevelView})
			}},
		{"a closed Tender", http.StatusConflict, "TENDER_CLOSED",
			func(t *testing.T, e *authHTTP, _ uuid.UUID) *httpAPI { closeTender(t, e.tender); return e.api }},
		{"a Section that takes no file", http.StatusConflict, "FILE_UPLOAD_NOT_ALLOWED",
			func(t *testing.T, e *authHTTP, d uuid.UUID) *httpAPI {
				authoringFileExec(t, `UPDATE deliverable SET native_file = false WHERE id = $1`, d)
				authoringFileExec(t, `UPDATE section SET tiers = '{1}' WHERE deliverable_id = $1`, d)
				return e.api
			}},
		{"a file the Section takes", http.StatusRequestEntityTooLarge, "UPLOAD_TOO_LARGE",
			func(_ *testing.T, e *authHTTP, _ uuid.UUID) *httpAPI { return e.api }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			deliverable, ids := authoringFileDeliverable(t, e, false, authoringFileTierless)
			api := tc.arrange(t, e, deliverable)
			body := authoringUploadBody(ids[0], "bond.pdf", []byte("%PDF"))
			body["size_bytes"] = tooLarge

			api.keyed(e.preparator, http.MethodPost, e.path("deliverables", deliverable.String(), "file-upload-urls"), body).refused(t, tc.status, tc.code)
		})
	}
}

func TestFileConfirmRoute_ReplayAfterTheCallerLostAccessToTheTender_Returns404AndNamesNoVersion(t *testing.T) {
	e := newAuthHTTP(t)
	s := authoringFileUploaded(t, e, false, authoringFileTierless)
	key := uuid.NewString()
	authoringFileConfirm(t, s, 1, key).ok(t, http.StatusCreated)
	s.api = authoringFileRestrictedAPI(t, e, e.preparator, access.Grant{})

	resp := authoringFileConfirm(t, s, 1, key)

	resp.refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	assert.NotContains(t, string(resp.Body), "bond.pdf", "a refused replay names no file")
}
