//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	libenv "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sealinghttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/ratelimit"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// memCounter counts every call of a limiter in one window. The limiter ends each key with the host's clock minute, which
// is dropped so that a test crossing a minute boundary still counts all its calls together.
type memCounter struct {
	mu sync.Mutex
	n  map[string]int64
}

func (c *memCounter) Incr(_ context.Context, key string, _ time.Duration) (int64, error) {
	key = key[:strings.LastIndex(key, ":")]
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n[key]++
	return c.n[key], nil
}

type artifactEnv struct {
	*reviewEnv
	svc      *svcseal.ArtifactService
	artifact uuid.UUID
	// owners hold the Deliverable's artifact and the approver level in the owning department.
	deps svcseal.ArtifactDeps
}

// newArtifactEnv takes a Deliverable to Awaiting approval with its rendered artifact.
func newArtifactEnv(t *testing.T) *artifactEnv {
	t.Helper()
	e := newReviewEnv(t)
	_, err := admin(t).Exec(context.Background(), `UPDATE deliverable SET approve_node_key = 'Eng/Approve' WHERE id = $1`, e.deliverable)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE section SET tiers = '{1,2,3}' WHERE deliverable_id = $1 AND skeleton_entry_key = 'scope'`, e.deliverable)
	require.NoError(t, err)
	scope, version := e.prepared(t)
	e.engine.afterComplete = []portlc.Step{e.step("Eng/Approve", e.approver.UserID)}
	res, _, err := e.outcome(e.reviewer, "approve", scope, version, authoring.TierReview, true)
	require.NoError(t, err)
	require.NotNil(t, res.ArtifactID)
	e.engine.afterComplete = nil

	pool := tenantPool(t, postgres.RoleApp)
	log := pgevidence.NewLog()
	store := pgseal.NewStore(pool)
	deps := svcseal.ArtifactDeps{
		Tx: postgres.NewTransactor(pool), Store: store, Decisions: store, Tenders: svclc.NewGate(e.tenders), Handoff: e.svc, Roles: e.svc,
		Artifacts: svcseal.NewArtifacts(store, e.objects, openCrypto{}, log), Returnables: nil, Cited: pgdoc.NewStore(pool), Engine: e.engine,
		Steps: e.engine, Objects: e.objects, Crypto: openCrypto{}, Evidence: log, Outbox: postgres.NewOutbox(), Writes: e.writes,
		Limiter: ratelimit.New(&memCounter{n: map[string]int64{}}), RenderLimit: ratelimit.Limit{PerUser: 1, PerTenant: 100}, LockYears: 10,
		Lease: 10 * time.Second, Sealed: &memSealed{objects: map[string]sealedObject{}}, Idempotency: pgidem.NewStore(),
	}
	return &artifactEnv{reviewEnv: e, svc: svcseal.NewArtifactService(deps), artifact: *res.ArtifactID, deps: deps}
}

func (e *artifactEnv) render(id identity.Identity, key string) (sealing.Artifact, bool, error) {
	return e.svc.Render(e.ctx, id, &write.Key{Value: key, Fingerprint: key}, e.tender, e.deliverable)
}

func TestArtifactListGetAndContent(t *testing.T) {
	e := newArtifactEnv(t)
	page, more, err := e.svc.List(e.ctx, e.id, e.tender, e.deliverable, nil, nil, 10)
	require.NoError(t, err)
	assert.False(t, more)
	require.Len(t, page, 1)
	assert.Equal(t, e.artifact, page[0].ID)
	assert.Equal(t, sealing.ArtifactRendered, page[0].State)
	assert.NotEmpty(t, page[0].SourceVersions, "the content versions the render used")

	voided := sealing.ArtifactVoided
	none, _, err := e.svc.List(e.ctx, e.id, e.tender, e.deliverable, &voided, nil, 10)
	require.NoError(t, err)
	assert.Empty(t, none, "the state filter")
	_, _, err = e.svc.List(e.ctx, e.id, e.tender, uuid.New(), nil, nil, 10)
	assert.Equal(t, "DELIVERABLE_NOT_FOUND", codeName(t, err))

	got, err := e.svc.Get(e.ctx, e.id, e.tender, e.artifact)
	require.NoError(t, err)
	assert.Equal(t, page[0].RenderedHash, got.RenderedHash)
	_, err = e.svc.Get(e.ctx, e.id, e.tender, uuid.New())
	assert.Equal(t, "ARTIFACT_NOT_FOUND", codeName(t, err))
	_, err = e.svc.Get(e.ctx, e.id, uuid.New(), e.artifact)
	assert.Error(t, err, "another Tender's artifact is not found (§7.4.11 step 1)")

	out, err := e.svc.Content(e.ctx, e.id, e.tender, e.artifact)
	require.NoError(t, err)
	body, err := io.ReadAll(out.Body)
	require.NoError(t, err)
	assert.Equal(t, "application/pdf", out.MediaType)
	assert.Equal(t, "%PDF", string(body[:4]), "the decrypted rendered PDF")

	_, _, err = e.render(e.approver, "again")
	require.NoError(t, err)
	_, err = e.svc.Content(e.ctx, e.id, e.tender, e.artifact)
	assert.Equal(t, "ARTIFACT_NOT_FOUND", codeName(t, err), "a voided artifact serves no bytes (§7.4.11 step 3)")
}

func TestArtifactRenderOverAStoredSealIsRefused(t *testing.T) {
	e := newApprovalEnv(t)
	e.sealed.seed(sealing.SealedKey(e.id.TenantID, e.artifact), map[string]string{"approver": uuid.NewString()})

	_, _, err := e.render(e.approver, "over-a-seal")

	assert.Equal(t, "ARTIFACT_SEAL_PENDING", codeName(t, err), "§7.4.10 step 7")
	assert.Equal(t, "rendered", artifactState(t, e.artifact))
	assert.Zero(t, documentsPurgeKeyRows(t, e.id.TenantID, "over-a-seal"))
}

func TestArtifactRenderDuringAnApprovalIsRefused(t *testing.T) {
	e := newApprovalEnv(t)
	var renderErr error
	renders := 0
	// The put is after the approval's claim and before any sealed object exists.
	e.deps.Sealed = &rivalSealed{memSealed: e.sealed, rival: func() {
		renders++
		_, _, renderErr = e.render(e.approver, "during")
	}}
	e.svc = svcseal.NewArtifactService(e.deps)

	_, _, err := e.approve(e.signer(), "sealing")

	require.NoError(t, err, "the approval finishes")
	require.Equal(t, 1, renders)
	assert.Equal(t, "ARTIFACT_SEAL_PENDING", codeName(t, renderErr), "§7.4.10 step 7")
	assert.Equal(t, "sealed", artifactState(t, e.artifact))
	assert.Zero(t, documentsPurgeKeyRows(t, e.id.TenantID, "during"), "the refused render stores no key")
}

func TestArtifactRenderAfterAReleasedApprovalReplacesTheArtifact(t *testing.T) {
	e := newApprovalEnv(t)
	e.deps.RenderLimit = ratelimit.Limit{PerUser: 10, PerTenant: 100}
	e.svc = svcseal.NewArtifactService(e.deps)
	e.sealed.down = errors.New("artifact store down")
	_, _, err := e.approve(e.signer(), "lost")
	require.ErrorIs(t, err, e.sealed.down)

	_, _, err = e.render(e.approver, "while-leased")
	assert.Equal(t, "ARTIFACT_SEAL_PENDING", codeName(t, err), "the attempt's key row is not yet released")

	require.NoError(t, e.writes.Release(e.ctx, e.id.TenantID, "lost"))
	got, _, err := e.render(e.approver, "released")

	require.NoError(t, err)
	assert.NotEqual(t, e.artifact, got.ID)
	assert.Equal(t, "voided", artifactState(t, e.artifact))
}

func TestArtifactRenderReplacesTheLiveArtifact(t *testing.T) {
	e := newArtifactEnv(t)
	got, replayed, err := e.render(e.approver, "r1")
	require.NoError(t, err)
	assert.False(t, replayed)
	assert.NotEqual(t, e.artifact, got.ID)
	assert.Equal(t, sealing.ArtifactRendered, got.State)
	assert.Equal(t, "builtin:plain", got.RenderingTemplate)
	var old string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM artifact WHERE id = $1`, e.artifact).Scan(&old))
	assert.Equal(t, "voided", old, "the render it replaces is voided (§7.4.10 step 7)")
	assert.Contains(t, entryTypes(t, e.tender), "ArtifactVoided")
	assert.NotContains(t, outboxTypes(t, e.tender.String()), "TenderDeliverableApproved", "a render publishes no event (§7.4.10 step 8)")

	again, replayed, err := e.render(e.approver, "r1")
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, got.ID, again.ID, "a repeated key answers the first render")

	_, _, err = e.render(e.preparator, "r2")
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err), "§7.4.10 step 1")
	_, _, err = e.render(e.id, "r3")
	require.NoError(t, err, "a Tender Admin may render")
	_, _, err = e.render(e.approver, "r4")
	assert.Equal(t, "RATE_LIMITED", codeName(t, err), "the render limiter admits one call a minute per user in this test (§7.4.10 step 3)")

	_, err = admin(t).Exec(context.Background(), `UPDATE deliverable SET state = 'in_review' WHERE id = $1`, e.deliverable)
	require.NoError(t, err)
	_, _, err = e.render(e.id, "r5")
	assert.Equal(t, "DELIVERABLE_NOT_AWAITING_APPROVAL", codeName(t, err), "§7.4.10 step 2")
}

func TestArtifactRender_ByAReviewerOfTheOwningDepartment_Answers201(t *testing.T) {
	e := newArtifactEnv(t)
	reviewer := e.preparator
	reviewer.Departments = map[uuid.UUID]identity.Level{}
	for d := range e.preparator.Departments {
		reviewer.Departments[d] = identity.LevelReviewer
	}

	_, _, err := e.render(reviewer, "reviewer")

	require.NoError(t, err)
}

func TestArtifactRender_NoRenderedArtifactYet_StoresAnUnsealedOneAndVoidsNothing(t *testing.T) {
	e := newArtifactEnv(t)
	asReplica(t, "DELETE FROM artifact WHERE id = '"+e.artifact.String()+"'")

	got, _, err := e.render(e.approver, "first")

	require.NoError(t, err)
	assert.Equal(t, sealing.ArtifactRendered, got.State)
	assert.NotContains(t, entryTypes(t, e.tender), "ArtifactVoided")
	assert.NotContains(t, entryTypes(t, e.tender), "ArtifactSealed")
	var row, objectKey string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT row_to_json(a)::text, rendered_object_key FROM artifact a WHERE id = $1`,
		got.ID).Scan(&row, &objectKey))
	var stored map[string]any
	require.NoError(t, json.Unmarshal([]byte(row), &stored))
	for column, value := range stored {
		if strings.HasPrefix(column, "sealed_") || strings.HasPrefix(column, "approv") {
			assert.Nil(t, value, "%s is set only by the approval", column)
		}
	}
	assert.True(t, strings.HasPrefix(string(e.objects.objects[objectKey]), "vault:"), "the rendered object is stored encrypted")
}

func TestArtifactLive_ListedDeliverables_AnswersOnlyTheRenderedArtifact(t *testing.T) {
	e := newArtifactEnv(t)
	other := uuid.New()

	got, err := e.deps.Artifacts.Live(e.ctx, e.id.TenantID, []uuid.UUID{e.deliverable, other})
	require.NoError(t, err)
	require.Len(t, got, 1, "a Deliverable with no artifact is absent")
	assert.Equal(t, e.artifact, got[e.deliverable].ID)
	assert.Equal(t, "rendered", got[e.deliverable].State)
	assert.NotEmpty(t, got[e.deliverable].RenderedHash)
	assert.False(t, got[e.deliverable].RenderedAt.IsZero())

	renewed, _, err := e.render(e.approver, "live-1")
	require.NoError(t, err)
	got, err = e.deps.Artifacts.Live(e.ctx, e.id.TenantID, []uuid.UUID{e.deliverable})
	require.NoError(t, err)
	assert.Equal(t, renewed.ID, got[e.deliverable].ID, "a voided artifact is not the live one")

	none, err := e.deps.Artifacts.Live(e.ctx, uuid.New(), []uuid.UUID{e.deliverable})
	require.NoError(t, err)
	assert.Empty(t, none, "another tenant reads nothing")
}

func TestArtifactContentOfANativeFile(t *testing.T) {
	tests := []struct {
		name      string
		fileName  *string
		mediaType *string
		wantType  string
		wantName  func(artifact uuid.UUID) string
	}{
		{"a file version names its media type and file", new("bid-bond.docx"),
			new("application/vnd.openxmlformats-officedocument.wordprocessingml.document"),
			"application/vnd.openxmlformats-officedocument.wordprocessingml.document", func(uuid.UUID) string { return "bid-bond.docx" }},
		{"a source that is not a file has nothing to serve", nil, nil, "", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newArtifactEnv(t)
			native := []byte("PK native file bytes")
			key := "tenants/" + e.id.TenantID.String() + "/native/" + e.artifact.String()
			keys := newKeyBook(t)
			e.deps.Keys = keys
			e.svc = svcseal.NewArtifactService(e.deps)
			_, err := admin(t).Exec(context.Background(), `UPDATE artifact SET rendering_template = 'native_file', rendered_object_key = $2 WHERE id = $1`, e.artifact, key)
			require.NoError(t, err)
			file := uuid.New()
			_, err = admin(t).Exec(context.Background(), `INSERT INTO content_version (id, tenant_id, section_id, version_no, object_key, content_hash,
				author_subject_id, file_name, media_type, scan_state, size_bytes)
				SELECT $1, tenant_id, id, 900, $6, $7, $2, $3::text, $4,
					CASE WHEN $3::text IS NOT NULL THEN 'pending'::document_scan_state END, CASE WHEN $3::text IS NOT NULL THEN $8::bigint END
				FROM section WHERE deliverable_id = $5 AND skeleton_entry_key = 'scope'`,
				file, uuid.New(), tt.fileName, tt.mediaType, e.deliverable, key, hexSum(native), len(native))
			require.NoError(t, err)
			_, err = admin(t).Exec(context.Background(), `UPDATE artifact SET source_versions = jsonb_build_array($2::text) WHERE id = $1`, e.artifact, file)
			require.NoError(t, err)
			if tt.fileName == nil {
				_, err = e.svc.Content(e.ctx, e.id, e.tender, e.artifact)
				assert.Equal(t, "ARTIFACT_NOT_FOUND", codeName(t, err))
				return
			}
			e.sealFile(t, keys, file, native)

			out, err := e.svc.Content(e.ctx, e.id, e.tender, e.artifact)
			require.NoError(t, err)
			body, err := io.ReadAll(out.Body)
			require.NoError(t, err)
			assert.Equal(t, native, body, "the file version's own bytes (§7.4.11 step 4)")
			assert.Equal(t, tt.wantType, out.MediaType)
			assert.Equal(t, tt.wantName(e.artifact), out.Name)
		})
	}
}

// faultyArtifacts is the artifact service with every port of its dependencies wrapped by f, and its write runner over a
// wrapped idempotency store.
func faultyArtifacts(t *testing.T, f *faults, deps svcseal.ArtifactDeps) *svcseal.ArtifactService {
	t.Helper()
	faultDeps(t, f, &deps)
	idem := deps.Idempotency
	if idem == nil {
		idem = pgidem.NewStore()
	}
	deps.Writes = write.NewRunner(deps.Tx, wrapped[port.IdempotencyStore](t, f, "Idem", mocks.NewMockIdempotencyStore, idem))
	return svcseal.NewArtifactService(deps)
}

func TestArtifactReadsReturnEveryStoreFailure(t *testing.T) {
	sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
		e := newArtifactEnv(t)
		live, _, err := e.render(e.approver, "again")
		require.NoError(t, err)
		svc := faultyArtifacts(t, f, e.deps)
		return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
			page, more, err := svc.List(e.ctx, e.id, e.tender, e.deliverable, nil, nil, 1)
			if err != nil {
				return err
			}
			require.True(t, more, "the voided artifact and the live one make two")
			require.Equal(t, live.ID, page[0].ID)
			if _, err := svc.Get(e.ctx, e.id, e.tender, live.ID); err != nil {
				return err
			}
			out, err := svc.Content(e.ctx, e.id, e.tender, live.ID)
			if err == nil {
				_, err = io.ReadAll(out.Body)
			}
			return err
		}}
	}, nil, nil)
}

func TestArtifactNativeFileContentReturnsEveryStoreFailure(t *testing.T) {
	sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
		e := newArtifactEnv(t)
		key := "tenants/" + e.id.TenantID.String() + "/native/" + e.artifact.String()
		keys := newKeyBook(t)
		e.deps.Keys = keys
		content := []byte("native file bytes")
		_, err := admin(t).Exec(context.Background(), `UPDATE artifact SET rendering_template = 'native_file', rendered_object_key = $2 WHERE id = $1`, e.artifact, key)
		require.NoError(t, err)
		file := uuid.New()
		_, err = admin(t).Exec(context.Background(), `INSERT INTO content_version (id, tenant_id, section_id, version_no, object_key, content_hash,
			author_subject_id, file_name, media_type, scan_state, size_bytes)
			SELECT $1, tenant_id, id, 900, $4, $5, $2, 'bond.docx', 'application/msword', 'pending', $6 FROM section WHERE deliverable_id = $3 AND skeleton_entry_key = 'scope'`,
			file, uuid.New(), e.deliverable, key, hexSum(content), len(content))
		require.NoError(t, err)
		e.sealFile(t, keys, file, content)
		_, err = admin(t).Exec(context.Background(), `UPDATE artifact SET source_versions = jsonb_build_array($2::text) WHERE id = $1`, e.artifact, file)
		require.NoError(t, err)
		svc := faultyArtifacts(t, f, e.deps)
		return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
			out, err := svc.Content(e.ctx, e.id, e.tender, e.artifact)
			if err == nil {
				_, err = io.ReadAll(out.Body)
			}
			return err
		}}
	}, nil, nil)
}

func TestArtifactRenderReturnsEveryStoreAndPeerFailure(t *testing.T) {
	sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
		e := newArtifactEnv(t)
		svc := faultyArtifacts(t, f, e.deps)
		return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
			_, _, err := svc.Render(e.ctx, e.approver, &write.Key{Value: "r", Fingerprint: "r"}, e.tender, e.deliverable)
			return err
		}}
	}, nil, nil)
}

// sealingRenderHandoff runs a hook just before the handoff step it names, so a test fixes where a render meets another change.
type sealingRenderHandoff struct {
	portauth.ApprovalHandoff
	beforeSource func() error
	beforeLock   func()
}

func (h *sealingRenderHandoff) RenderSource(ctx context.Context, tenantID uuid.UUID, d authoring.Deliverable) (portauth.RenderSource, error) {
	if h.beforeSource != nil {
		if err := h.beforeSource(); err != nil {
			return portauth.RenderSource{}, err
		}
	}
	return h.ApprovalHandoff.RenderSource(ctx, tenantID, d)
}

func (h *sealingRenderHandoff) LockDeliverable(ctx context.Context, tenantID, tenderID, deliverableID uuid.UUID) (authoring.Deliverable, error) {
	if h.beforeLock != nil {
		h.beforeLock()
	}
	return h.ApprovalHandoff.LockDeliverable(ctx, tenantID, tenderID, deliverableID)
}

// sealingRenderMeet holds each caller until n callers have arrived, and fails a caller that waits for longer than any
// healthy run would. The counter shows afterwards that the callers did meet.
func sealingRenderMeet(n int32) (meet func() error, arrived *atomic.Int32) {
	arrived = new(atomic.Int32)
	release := make(chan struct{})
	meet = func() error {
		if arrived.Add(1) == n {
			close(release)
		}
		select {
		case <-release:
			return nil
		case <-time.After(30 * time.Second):
			return errors.New("the other render never arrived")
		}
	}
	return meet, arrived
}

// sealingRenderHTTP is the approval env behind the real router, with a render limit that no test here reaches. tune
// changes the service's dependencies before the service is built.
func sealingRenderHTTP(t *testing.T, tune func(e *approvalEnv)) *artifactsHTTP {
	t.Helper()
	e := newApprovalEnv(t)
	e.deps.RenderLimit = ratelimit.Limit{PerUser: 1000, PerTenant: 1000}
	if tune != nil {
		tune(e)
	}
	e.svc = svcseal.NewArtifactService(e.deps)
	return &artifactsHTTP{approvalEnv: e, api: newHTTPAPI(t, sealinghttp.Routes(sealinghttp.Services{Artifacts: e.svc}))}
}

func sealingRenderSetState(t *testing.T, deliverable uuid.UUID, state string) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `UPDATE deliverable SET state = '`+state+`' WHERE id = $1`, deliverable)
	require.NoError(t, err)
}

// sealingRenderRows counts the artifacts of the Deliverable in the state.
func sealingRenderRows(t *testing.T, deliverable uuid.UUID, state string) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM artifact WHERE deliverable_id = $1 AND state::text = $2`,
		deliverable, state).Scan(&n))
	return n
}

func TestArtifactRender_NativeFileDeliverableWithATextVersion_RendersThePlainTemplate(t *testing.T) {
	e := sealingRenderHTTP(t, nil)
	_, err := admin(t).Exec(context.Background(), `UPDATE deliverable SET skeleton_key = NULL, eligibility = 'not_generatable', native_file = true WHERE id = $1`, e.deliverable)
	require.NoError(t, err)

	got := e.api.keyed(e.approver, http.MethodPost, e.deliverablePath("artifacts"), nil).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, "builtin:plain", got["rendering_template"], "no Section holds a file version, so the text is rendered (§7.4.10 step 4)")
	content := e.api.do(e.id, http.MethodGet, e.artifactPath(got["id"], "content"), nil).ok(t, http.StatusOK)
	assert.Equal(t, "%PDF", string(content.Body[:4]))
}

func TestArtifactRender_UnknownTender_Answers404(t *testing.T) {
	e := sealingRenderHTTP(t, nil)
	path := "/api/v1/tenders/" + uuid.NewString() + "/deliverables/" + e.deliverable.String() + "/artifacts"

	e.api.keyed(e.approver, http.MethodPost, path, nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	assert.Equal(t, 1, sealingRenderRows(t, e.deliverable, "rendered"), "the live artifact is untouched")
}

func TestArtifactRender_TenderOrDeliverableOfAnotherTenant_Answers404(t *testing.T) {
	e := sealingRenderHTTP(t, nil)
	other := sealingRenderHTTP(t, nil)
	require.NotEqual(t, e.id.TenantID, other.id.TenantID)
	cases := []struct {
		name, tender string
		deliverable  uuid.UUID
		code         string
	}{
		{"a Tender of another tenant", other.tender.String(), other.deliverable, "TENDER_NOT_FOUND"},
		{"a Deliverable of another tenant under the caller's Tender", e.tender.String(), other.deliverable, "DELIVERABLE_NOT_FOUND"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := "/api/v1/tenders/" + tc.tender + "/deliverables/" + tc.deliverable.String() + "/artifacts"
			e.api.keyed(e.approver, http.MethodPost, path, nil).refused(t, http.StatusNotFound, tc.code)
		})
	}
	assert.Equal(t, 1, sealingRenderRows(t, other.deliverable, "rendered"), "the other tenant's artifact is untouched")
	assert.Equal(t, 1, sealingRenderRows(t, e.deliverable, "rendered"))
}

func TestArtifactRender_ReplayOfACompletedKey_AnswersWhatTheFirstCallStored(t *testing.T) {
	cases := []struct {
		name   string
		change func(t *testing.T, e *artifactsHTTP, artifact string)
		code   string
	}{
		{"after the Deliverable left awaiting approval", func(t *testing.T, e *artifactsHTTP, _ string) {
			sealingRenderSetState(t, e.deliverable, "in_review")
		}, ""},
		{"after the artifact row can no longer be read", func(t *testing.T, _ *artifactsHTTP, artifact string) {
			asReplica(t, "DELETE FROM artifact WHERE id = '"+artifact+"'")
		}, "ARTIFACT_NOT_FOUND"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := sealingRenderHTTP(t, nil)
			key := uuid.NewString()
			first := e.api.do(e.approver, http.MethodPost, e.deliverablePath("artifacts"), nil, "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
			tc.change(t, e, first["id"].(string))

			replay := e.api.do(e.approver, http.MethodPost, e.deliverablePath("artifacts"), nil, "Idempotency-Key", key)
			if tc.code != "" {
				replay.refused(t, http.StatusNotFound, tc.code)
				return
			}
			assert.Equal(t, first["id"], replay.ok(t, http.StatusCreated).JSON(t)["id"], "the stored artifact, with no state check run again (§10.3 rule 8)")
		})
	}
}

func TestArtifactRender_DeliverableLeavesApprovalBeforeTheLock_Answers409(t *testing.T) {
	ran := false
	e := sealingRenderHTTP(t, func(e *approvalEnv) {
		e.deps.Handoff = &sealingRenderHandoff{ApprovalHandoff: e.deps.Handoff, beforeLock: func() {
			if !ran {
				ran = true
				sealingRenderSetState(t, e.deliverable, "in_review")
			}
		}}
	})
	key := uuid.NewString()
	post := func() *apiResponse {
		return e.api.do(e.approver, http.MethodPost, e.deliverablePath("artifacts"), nil, "Idempotency-Key", key)
	}

	post().refused(t, http.StatusConflict, "DELIVERABLE_NOT_AWAITING_APPROVAL")
	require.True(t, ran, "the state changed between the first check and the lock")
	assert.Equal(t, "rendered", artifactState(t, e.artifact), "the refused render voided nothing (§7.4.10 step 7)")
	assert.Equal(t, 1, sealingRenderRows(t, e.deliverable, "rendered"))
	assert.Zero(t, sealingRenderRows(t, e.deliverable, "voided"))

	sealingRenderSetState(t, e.deliverable, "awaiting_approval")
	post().ok(t, http.StatusCreated)
}

// sealingGoneHandoff answers the lock of a Deliverable that retention removed after the render's first read, as the
// store answers a lock that finds no row.
type sealingGoneHandoff struct {
	portauth.ApprovalHandoff
}

func (sealingGoneHandoff) LockDeliverable(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (authoring.Deliverable, error) {
	return authoring.Deliverable{}, authoring.ErrNotFound
}

func TestArtifactRender_DeliverableGoneAtTheLock_Answers404AndStoresNothing(t *testing.T) {
	e := sealingRenderHTTP(t, func(e *approvalEnv) {
		e.deps.Handoff = sealingGoneHandoff{ApprovalHandoff: e.deps.Handoff}
	})

	e.api.keyed(e.approver, http.MethodPost, e.deliverablePath("artifacts"), nil).refused(t, http.StatusNotFound, "DELIVERABLE_NOT_FOUND")
	assert.Equal(t, "rendered", artifactState(t, e.artifact), "the refused render voided nothing")
	assert.Equal(t, 1, sealingRenderRows(t, e.deliverable, "rendered"))
	assert.Zero(t, sealingRenderRows(t, e.deliverable, "voided"))
}

func TestArtifactRender_TwoRendersWithDifferentKeys_BothAnswer201AndTheSecondVoidsTheFirst(t *testing.T) {
	meet, arrived := sealingRenderMeet(2)
	e := sealingRenderHTTP(t, func(e *approvalEnv) {
		e.deps.Handoff = &sealingRenderHandoff{ApprovalHandoff: e.deps.Handoff, beforeSource: meet}
	})
	callers := []identity.Identity{e.approver, e.id}
	responses := make([]*apiResponse, len(callers))
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			responses[i] = e.api.keyed(callers[i], http.MethodPost, e.deliverablePath("artifacts"), nil)
		}()
	}
	wg.Wait()

	require.Equal(t, int32(len(callers)), arrived.Load(), "both renders passed the state check before either took the lock")
	first, second := responses[0].ok(t, http.StatusCreated).JSON(t), responses[1].ok(t, http.StatusCreated).JSON(t)
	require.NotEqual(t, first["id"], second["id"])
	states := []string{artifactState(t, uuid.MustParse(first["id"].(string))), artifactState(t, uuid.MustParse(second["id"].(string)))}
	assert.ElementsMatch(t, []string{"rendered", "voided"}, states, "the render that locked second voided the one the first inserted")
	assert.Equal(t, "voided", artifactState(t, e.artifact))
	assert.Equal(t, 1, sealingRenderRows(t, e.deliverable, "rendered"))
}

// sealingRenderAccess refuses every Tender load as TENDER_NOT_FOUND once lost is set, as a caller who lost access sees it.
type sealingRenderAccess struct {
	portlc.TenderAccess
	lost atomic.Bool
}

func (a *sealingRenderAccess) Load(ctx context.Context, id identity.Identity, tenderID uuid.UUID, need access.Level, strong bool) (lifecycle.Tender, error) {
	if a.lost.Load() {
		return lifecycle.Tender{}, errcode.New(errcode.TenderNotFound, "")
	}
	return a.TenderAccess.Load(ctx, id, tenderID, need, strong)
}

func TestArtifactRender_ReplayAfterLosingAccess_Answers404TenderNotFound(t *testing.T) {
	denied := &sealingRenderAccess{}
	e := sealingRenderHTTP(t, func(e *approvalEnv) {
		denied.TenderAccess = e.deps.Tenders
		e.deps.Tenders = denied
	})
	key := uuid.NewString()
	first := e.api.do(e.approver, http.MethodPost, e.deliverablePath("artifacts"), nil, "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
	denied.lost.Store(true)

	e.api.do(e.approver, http.MethodPost, e.deliverablePath("artifacts"), nil, "Idempotency-Key", key).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	e.api.do(e.approver, http.MethodPost, e.deliverablePath("artifacts"), map[string]any{"changed": true}, "Idempotency-Key", key).
		refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	assert.Equal(t, "rendered", artifactState(t, uuid.MustParse(first["id"].(string))), "the refused replays changed nothing")
}

func TestArtifactRender_ClosedTender_Answers409TenderClosedAndRendersNothing(t *testing.T) {
	e := sealingRenderHTTP(t, nil)
	closeTender(t, e.tender)

	e.api.keyed(e.approver, http.MethodPost, e.deliverablePath("artifacts"), nil).refused(t, http.StatusConflict, "TENDER_CLOSED")
	assert.Equal(t, "rendered", artifactState(t, e.artifact), "the live artifact is untouched")
	assert.Equal(t, 1, sealingRenderRows(t, e.deliverable, "rendered"))
	assert.Zero(t, sealingRenderRows(t, e.deliverable, "voided"))
}

func TestArtifactRender_ClosedTender_DoesNotCallTheRenderer(t *testing.T) {
	open := make(chan struct{})
	close(open)
	counted := &sealingRenderArtifacts{started: make(chan struct{}), release: open}
	e := sealingRenderHTTP(t, func(e *approvalEnv) {
		counted.Artifacts = e.deps.Artifacts
		e.deps.Artifacts = counted
	})
	closeTender(t, e.tender)

	e.api.keyed(e.approver, http.MethodPost, e.deliverablePath("artifacts"), nil).refused(t, http.StatusConflict, "TENDER_CLOSED")
	assert.Zero(t, counted.renders.Load(), "a closed Tender is refused before the renderer is called (§7.4.10)")
}

func TestArtifactRender_TenderClosesBeforeTheLock_Answers409AndStoresNothing(t *testing.T) {
	e := sealingRenderHTTP(t, func(e *approvalEnv) {
		e.deps.Handoff = &sealingRenderHandoff{ApprovalHandoff: e.deps.Handoff, beforeSource: func() error {
			closeTender(t, e.tender)
			return nil
		}}
	})

	e.api.keyed(e.approver, http.MethodPost, e.deliverablePath("artifacts"), nil).refused(t, http.StatusConflict, "TENDER_CLOSED")
	assert.Equal(t, "rendered", artifactState(t, e.artifact), "the refused render voided nothing")
	assert.Equal(t, 1, sealingRenderRows(t, e.deliverable, "rendered"))
	assert.Zero(t, sealingRenderRows(t, e.deliverable, "voided"))
}

func TestArtifactRender_TenderOnHold_Renders(t *testing.T) {
	e := sealingRenderHTTP(t, nil)
	asReplica(t, "UPDATE tender SET state = 'on_hold', held_from_state = 'assessing' WHERE id = '"+e.tender.String()+"'")

	e.api.keyed(e.approver, http.MethodPost, e.deliverablePath("artifacts"), nil).ok(t, http.StatusCreated)
}

// sealingRenderArtifacts runs a function when the first render starts, so a test holds a render where its key is claimed.
type sealingRenderArtifacts struct {
	portauth.Artifacts
	renders atomic.Int32
	started chan struct{}
	release chan struct{}
}

func (a *sealingRenderArtifacts) Render(ctx context.Context, tenantID, deliverableID uuid.UUID, src portauth.RenderSource) (portauth.Rendered, error) {
	if a.renders.Add(1) == 1 {
		close(a.started)
		select {
		case <-a.release:
		case <-time.After(30 * time.Second):
			return portauth.Rendered{}, errors.New("the held render was never released")
		}
	}
	return a.Artifacts.Render(ctx, tenantID, deliverableID, src)
}

func TestArtifactRender_SameKeyWhileTheFirstRenderRuns_Answers409InFlightAndRendersOnce(t *testing.T) {
	held := &sealingRenderArtifacts{started: make(chan struct{}), release: make(chan struct{})}
	e := sealingRenderHTTP(t, func(e *approvalEnv) {
		held.Artifacts = e.deps.Artifacts
		e.deps.Artifacts = held
	})
	key := uuid.NewString()
	var first *apiResponse
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		first = e.api.do(e.approver, http.MethodPost, e.deliverablePath("artifacts"), nil, "Idempotency-Key", key)
	}()
	released := false
	release := func() {
		if !released {
			released = true
			close(held.release)
		}
	}
	defer func() {
		release()
		wg.Wait()
	}()
	select {
	case <-held.started:
	case <-time.After(30 * time.Second):
		t.Fatal("the first render never started")
	}

	e.api.do(e.approver, http.MethodPost, e.deliverablePath("artifacts"), nil, "Idempotency-Key", key).refused(t, http.StatusConflict, "IDEMPOTENCY_KEY_IN_FLIGHT")
	assert.Equal(t, int32(1), held.renders.Load(), "the key was claimed before the render, so the second request rendered nothing (§10.3 rule 5)")
	release()
	wg.Wait()
	first.ok(t, http.StatusCreated)
	assert.Equal(t, 1, sealingRenderRows(t, e.deliverable, "rendered"))
}

func TestArtifactRender_Body_IsIgnoredAndKeptInTheKeyFingerprint(t *testing.T) {
	e := sealingRenderHTTP(t, nil)
	key := uuid.NewString()
	first := e.api.do(e.approver, http.MethodPost, e.deliverablePath("artifacts"), map[string]any{"note": 1}, "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
	replay := e.api.do(e.approver, http.MethodPost, e.deliverablePath("artifacts"), map[string]any{"note": 1}, "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, first["id"], replay["id"], "the same key and body replay the first render")
	e.api.do(e.approver, http.MethodPost, e.deliverablePath("artifacts"), nil, "Idempotency-Key", key, "Content-Type", "").
		refused(t, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED")
	e.api.do(e.approver, http.MethodPost, e.deliverablePath("artifacts"), "render", "Idempotency-Key", uuid.NewString(), "Content-Type", "text/plain").
		refused(t, http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE")
}

// sealingGetArtAccess is the Tender access of the artifact service: a department catalogue and a grant check that answer
// as given.
type sealingGetArtAccess struct {
	deptsErr error
	level    access.Level
	grantErr error
}

func (a sealingGetArtAccess) Resolve(context.Context, uuid.UUID) (access.SystemDepartments, error) {
	return access.SystemDepartments{TenderBD: uuid.New()}, a.deptsErr
}

func (a sealingGetArtAccess) Check(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, bool) (access.Grant, error) {
	return access.Grant{Level: a.level}, a.grantErr
}

func (a sealingGetArtAccess) BatchCheck(context.Context, uuid.UUID, []port.GrantPair) ([]access.Grant, error) {
	return nil, a.grantErr
}

// sealingGetArtGet reads the env's artifact over HTTP, with the artifact service reading Tenders through the access.
func sealingGetArtGet(t *testing.T, a sealingGetArtAccess, restricted bool) *apiResponse {
	t.Helper()
	e := newApprovalEnv(t)
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	e.deps.Tenders = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(a, a, store), store, nil, nil, nil, nil))
	e.svc = svcseal.NewArtifactService(e.deps)
	api := newHTTPAPI(t, sealinghttp.Routes(sealinghttp.Services{Artifacts: e.svc}))
	if restricted {
		asReplica(t, "UPDATE tender SET restricted = true WHERE id = '"+e.tender.String()+"'")
	}
	return api.do(e.approver, http.MethodGet, "/api/v1/tenders/"+e.tender.String()+"/artifacts/"+e.artifact.String(), nil)
}

func TestArtifactGet_RestrictedTender_AnswersByGrant(t *testing.T) {
	cases := []struct {
		name   string
		level  access.Level
		status int
	}{
		{"no grant", access.LevelNone, http.StatusNotFound},
		{"a grant at view level", access.LevelView, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := sealingGetArtGet(t, sealingGetArtAccess{level: tc.level}, true)
			if tc.status == http.StatusNotFound {
				res.refused(t, tc.status, "TENDER_NOT_FOUND")
				return
			}
			assert.NotEmpty(t, res.ok(t, tc.status).JSON(t)["id"], "the grant is what opened the read")
		})
	}
}

func TestArtifactGet_AccessDependencyDown_Answers503(t *testing.T) {
	cases := []struct {
		name       string
		restricted bool
		access     sealingGetArtAccess
		code       string
	}{
		{"the grant check is down", true, sealingGetArtAccess{grantErr: errcode.New(errcode.TenderACLUnavailable, "")}, "TENDER_ACL_UNAVAILABLE"},
		{"the department catalogue is down", false, sealingGetArtAccess{deptsErr: errcode.New(errcode.DepartmentsUnavailable, "")}, "DEPARTMENTS_UNAVAILABLE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sealingGetArtGet(t, tc.access, tc.restricted).refused(t, http.StatusServiceUnavailable, tc.code)
		})
	}
}

// sealingContentSealed fails the sealed read with the error a test sets after the approval has stored its object.
type sealingContentSealed struct {
	port.SealedObjects
	getErr error
}

func (s *sealingContentSealed) GetSealed(ctx context.Context, key string) ([]byte, map[string]string, error) {
	if s.getErr != nil {
		return nil, nil, s.getErr
	}
	return s.SealedObjects.GetSealed(ctx, key)
}

// sealingContentKeys fails the data key unwrap with the error a test sets.
type sealingContentKeys struct {
	port.RecordKeys
	unwrapErr error
}

func (k *sealingContentKeys) UnwrapRecordsDataKey(ctx context.Context, tenantID uuid.UUID, table string, row uuid.UUID, wrapped string) (*libenv.DataKey, error) {
	if k.unwrapErr != nil {
		return nil, k.unwrapErr
	}
	return k.RecordKeys.UnwrapRecordsDataKey(ctx, tenantID, table, row, wrapped)
}

// sealingContentHTTP is the approval env behind the real router. tune changes the service's dependencies before the
// service is built.
func sealingContentHTTP(t *testing.T, tune func(e *approvalEnv)) *artifactsHTTP {
	t.Helper()
	e := newApprovalEnv(t)
	if tune != nil {
		tune(e)
	}
	e.svc = svcseal.NewArtifactService(e.deps)
	return &artifactsHTTP{approvalEnv: e, api: newHTTPAPI(t, sealinghttp.Routes(sealinghttp.Services{Artifacts: e.svc}))}
}

func TestArtifactContent_TenderUnknownOrOfAnotherTenant_Answers404(t *testing.T) {
	e := sealingContentHTTP(t, nil)
	stranger := e.id
	stranger.TenantID, stranger.UserID = uuid.New(), uuid.New()
	cases := []struct {
		name   string
		caller identity.Identity
		tender uuid.UUID
	}{
		{"an unknown Tender", e.id, uuid.New()},
		{"a Tender of another tenant", stranger, e.tender},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := "/api/v1/tenders/" + tc.tender.String() + "/artifacts/" + e.artifact.String() + "/content"

			res := e.api.do(tc.caller, http.MethodGet, path, nil)
			res.refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
			assert.NotContains(t, string(res.Body), "%PDF", "no artifact bytes leave with the refusal")
		})
	}
}

// sealingContentAccess is the Tender access of the content route: a department catalogue and a grant check that answer
// the level as given.
type sealingContentAccess struct{ level access.Level }

func (sealingContentAccess) Resolve(context.Context, uuid.UUID) (access.SystemDepartments, error) {
	return access.SystemDepartments{TenderBD: uuid.New()}, nil
}

func (a sealingContentAccess) Check(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, bool) (access.Grant, error) {
	return access.Grant{Level: a.level}, nil
}

func (a sealingContentAccess) BatchCheck(context.Context, uuid.UUID, []port.GrantPair) ([]access.Grant, error) {
	return nil, nil
}

func TestArtifactContent_RestrictedTender_AnswersByGrant(t *testing.T) {
	cases := []struct {
		name   string
		level  access.Level
		status int
	}{
		{"no grant", access.LevelNone, http.StatusNotFound},
		{"a grant at view level", access.LevelView, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := sealingContentHTTP(t, func(e *approvalEnv) {
				store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
				acc := sealingContentAccess{level: tc.level}
				e.deps.Tenders = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(acc, acc, store), store, nil, nil, nil, nil))
			})
			asReplica(t, "UPDATE tender SET restricted = true WHERE id = '"+e.tender.String()+"'")

			res := e.api.do(e.approver, http.MethodGet, e.artifactPath(e.artifact.String(), "content"), nil)
			if tc.status == http.StatusNotFound {
				res.refused(t, tc.status, "TENDER_NOT_FOUND")
				assert.NotContains(t, string(res.Body), "%PDF", "no artifact bytes leave with the refusal")
				return
			}
			assert.Equal(t, "%PDF", string(res.ok(t, tc.status).Body[:4]), "the grant is what opened the read")
		})
	}
}

func TestArtifactContent_NativeFileNameWithQuotesOrNonASCII_AnswersAParseableDisposition(t *testing.T) {
	cases := []struct {
		name     string
		fileName string
	}{
		{"a name with quote characters", `bid "bond" v2.docx`},
		{"a name with non-ASCII letters", "Angebot für Größe.docx"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := sealingContentHTTP(t, nil)
			native := []byte("PK native file bytes")
			key := "tenants/" + e.id.TenantID.String() + "/native/" + e.artifact.String()
			_, err := admin(t).Exec(context.Background(), `UPDATE artifact SET rendering_template = 'native_file', rendered_object_key = $2 WHERE id = $1`, e.artifact, key)
			require.NoError(t, err)
			file := uuid.New()
			_, err = admin(t).Exec(context.Background(), `INSERT INTO content_version (id, tenant_id, section_id, version_no, object_key, content_hash,
				author_subject_id, file_name, media_type, scan_state, size_bytes)
				SELECT $1, tenant_id, id, 900, $5, $6, $2, $3, 'application/octet-stream', 'pending', $7 FROM section WHERE deliverable_id = $4 AND skeleton_entry_key = 'scope'`,
				file, uuid.New(), tc.fileName, e.deliverable, key, hexSum(native), len(native))
			require.NoError(t, err)
			e.sealFile(t, e.keys, file, native)
			_, err = admin(t).Exec(context.Background(), `UPDATE artifact SET source_versions = jsonb_build_array($2::text) WHERE id = $1`, e.artifact, file)
			require.NoError(t, err)

			res := e.api.do(e.id, http.MethodGet, e.artifactPath(e.artifact.String(), "content"), nil).ok(t, http.StatusOK)
			disposition, params, err := mime.ParseMediaType(res.Header.Get("Content-Disposition"))
			require.NoError(t, err, "the header is a valid RFC 6266 value: %s", res.Header.Get("Content-Disposition"))
			assert.Equal(t, "attachment", disposition)
			assert.Equal(t, tc.fileName, params["filename"], "the name survives the quoted or RFC 2231 form")
			assert.Equal(t, native, res.Body)
		})
	}
}

func TestArtifactContent_SealedArtifactReadFails_AnswersByFailure(t *testing.T) {
	cases := []struct {
		name   string
		fault  func(sealed *sealingContentSealed, keys *sealingContentKeys)
		status int
		code   string
	}{
		{"the sealed store read fails", func(sealed *sealingContentSealed, _ *sealingContentKeys) {
			sealed.getErr = errcode.New(errcode.ObjectStoreUnavailable, "")
		}, http.StatusServiceUnavailable, "OBJECT_STORE_UNAVAILABLE"},
		{"the key service cannot unwrap the data key", func(_ *sealingContentSealed, keys *sealingContentKeys) {
			keys.unwrapErr = errcode.New(errcode.EncryptionUnavailable, "")
		}, http.StatusServiceUnavailable, "ENCRYPTION_UNAVAILABLE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var sealed *sealingContentSealed
			var keys *sealingContentKeys
			e := sealingContentHTTP(t, func(e *approvalEnv) {
				sealed = &sealingContentSealed{SealedObjects: e.deps.Sealed}
				keys = &sealingContentKeys{RecordKeys: e.deps.RecordKeys}
				e.deps.Sealed, e.deps.RecordKeys = sealed, keys
			})
			_, _, err := e.approve(e.signer(), uuid.NewString())
			require.NoError(t, err)
			path := e.artifactPath(e.artifact.String(), "content")
			sealedBody := e.api.do(e.id, http.MethodGet, path, nil).ok(t, http.StatusOK).Body
			require.True(t, strings.HasSuffix(string(sealedBody), "%SEALED"), "the sealed PDF is what the route serves before the fault")

			tc.fault(sealed, keys)
			res := e.api.do(e.id, http.MethodGet, path, nil)
			res.refused(t, tc.status, tc.code)
			assert.NotContains(t, string(res.Body), "%PDF")
		})
	}
}

func TestArtifactGet_RestrictedTenderGrantBelowView_Answers404(t *testing.T) {
	for _, tc := range sealingBelowViewCases() {
		t.Run(tc.name, func(t *testing.T) {
			e := sealingChecksHTTP(t, sealingChecksAccess{grants: &sealingRejectGrants{grant: tc.grant}})
			asReplica(t, "UPDATE tender SET restricted = true WHERE id = '"+e.tender.String()+"'")
			writes := tenderWrites(t, e.tender)
			before := writes()

			res := e.api.do(e.approver, http.MethodGet, "/api/v1/tenders/"+e.tender.String()+"/artifacts/"+e.artifact.String(), nil)

			res.refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
			assert.NotContains(t, res.JSON(t), "id", "a refused read carries no artifact")
			assert.Equal(t, before, writes(), "the refusal wrote no evidence entry or event")
		})
	}
}
