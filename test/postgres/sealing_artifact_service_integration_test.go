//go:build integration

package postgres_test

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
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
		Lease: 10 * time.Second,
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
		{"a version with no file facts serves a binary stream named by the artifact", nil, nil,
			"application/octet-stream", func(a uuid.UUID) string { return a.String() }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newArtifactEnv(t)
			native := []byte("PK native file bytes, never decrypted")
			key := "tenants/" + e.id.TenantID.String() + "/native/" + e.artifact.String()
			e.objects.put(key, native)
			_, err := admin(t).Exec(context.Background(), `UPDATE artifact SET rendering_template = 'native_file', rendered_object_key = $2 WHERE id = $1`, e.artifact, key)
			require.NoError(t, err)
			file := uuid.New()
			_, err = admin(t).Exec(context.Background(), `INSERT INTO content_version (id, tenant_id, section_id, version_no, object_key, content_hash,
				author_subject_id, file_name, media_type)
				SELECT $1, tenant_id, id, 900, 'file-object', 'file-hash', $2, $3, $4 FROM section WHERE deliverable_id = $5 AND skeleton_entry_key = 'scope'`,
				file, uuid.New(), tt.fileName, tt.mediaType, e.deliverable)
			require.NoError(t, err)
			_, err = admin(t).Exec(context.Background(), `UPDATE artifact SET source_versions = jsonb_build_array($2::text) WHERE id = $1`, e.artifact, file)
			require.NoError(t, err)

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
		e.objects.put(key, []byte("native file bytes"))
		_, err := admin(t).Exec(context.Background(), `UPDATE artifact SET rendering_template = 'native_file', rendered_object_key = $2 WHERE id = $1`, e.artifact, key)
		require.NoError(t, err)
		file := uuid.New()
		_, err = admin(t).Exec(context.Background(), `INSERT INTO content_version (id, tenant_id, section_id, version_no, object_key, content_hash,
			author_subject_id, file_name, media_type)
			SELECT $1, tenant_id, id, 900, 'file-object', 'file-hash', $2, 'bond.docx', 'application/msword' FROM section WHERE deliverable_id = $3 AND skeleton_entry_key = 'scope'`,
			file, uuid.New(), e.deliverable)
		require.NoError(t, err)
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
