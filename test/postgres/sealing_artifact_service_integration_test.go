//go:build integration

package postgres_test

import (
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/ratelimit"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// memCounter counts every call of a limiter window.
type memCounter struct {
	mu sync.Mutex
	n  map[string]int64
}

func (c *memCounter) Incr(_ context.Context, key string, _ time.Duration) (int64, error) {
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
