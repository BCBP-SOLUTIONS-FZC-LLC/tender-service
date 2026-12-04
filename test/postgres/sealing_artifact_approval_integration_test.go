//go:build integration

package postgres_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	sealenv "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

type sealedObject struct {
	body   []byte
	meta   map[string]string
	retain time.Time
}

// memSealed keeps sealed objects and refuses a second put under a key, as the artifact bucket does.
type memSealed struct {
	mu      sync.Mutex
	objects map[string]sealedObject
	puts    int
	down    error
}

func (m *memSealed) PutSealed(_ context.Context, key string, body []byte, retain time.Time, meta map[string]string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.down != nil {
		return m.down
	}
	if _, ok := m.objects[key]; ok {
		return port.ErrObjectExists
	}
	m.puts++
	m.objects[key] = sealedObject{body: body, meta: meta, retain: retain}
	return nil
}

func (m *memSealed) GetSealed(_ context.Context, key string) ([]byte, map[string]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objects[key]
	if !ok {
		return nil, nil, port.ErrObjectMissing
	}
	return o.body, o.meta, nil
}

func (m *memSealed) HeadSealed(_ context.Context, key string) (port.SealedInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objects[key]
	if !ok {
		return port.SealedInfo{}, port.ErrObjectMissing
	}
	return port.SealedInfo{Compliance: true, RetainUntil: o.retain, Metadata: o.meta}, nil
}

// dataKeys issues one fixed data key.
type dataKeys struct{}

func (dataKeys) DataKey(_ context.Context, _ uuid.UUID, _ string, row uuid.UUID) ([]byte, string, int, error) {
	return bytes.Repeat([]byte{9}, 32), "vault:v2:" + row.String(), 2, nil
}

func (dataKeys) UnwrapDataKey(context.Context, uuid.UUID, string, uuid.UUID, string) ([]byte, error) {
	return bytes.Repeat([]byte{9}, 32), nil
}

// signatureImage answers one image, or the error a test sets.
type signatureImage struct{ err error }

func (s signatureImage) Signature(context.Context, uuid.UUID, uuid.UUID) ([]byte, string, error) {
	if s.err != nil {
		return nil, "", s.err
	}
	sum := sha256.Sum256([]byte("image"))
	return []byte("image"), hex.EncodeToString(sum[:]), nil
}

// marker appends a mark to the PDF, as a seal would, and keeps what it was asked to seal.
type marker struct{ last port.PDFSeal }

func (m *marker) SealPDF(_ context.Context, _ uuid.UUID, in port.PDFSeal) (port.PDFSealed, error) {
	m.last = in
	return port.PDFSealed{PDF: append(bytes.Clone(in.PDF), []byte("\n%SEALED")...), KeyVersion: 3, SealedAt: time.Now().UTC()}, nil
}

type approvalEnv struct {
	*artifactEnv
	sealed *memSealed
	signed *marker
}

func newApprovalEnv(t *testing.T) *approvalEnv {
	t.Helper()
	a := newArtifactEnv(t)
	e := &approvalEnv{artifactEnv: a, sealed: &memSealed{objects: map[string]sealedObject{}}, signed: &marker{}}
	e.deps.Sealed, e.deps.Keys, e.deps.Signatures, e.deps.PDF = e.sealed, dataKeys{}, signatureImage{}, e.signed
	e.deps.Idempotency = pgidem.NewStore()
	e.deps.Returnables = returnables{}
	e.svc = svcseal.NewArtifactService(e.deps)
	return e
}

// signer is the approver with a fresh authentication.
func (e *approvalEnv) signer() identity.Identity {
	id := e.approver
	id.AuthTime = time.Now().UTC().Format(time.RFC3339)
	id.Roles = []string{"tender_bd"}
	return id
}

// approveStep is the engine's open task at the Deliverable's approval node.
func (e *approvalEnv) approveStep() *portlc.Step {
	for i := range e.engine.steps {
		if e.engine.steps[i].NodeKey == "Eng/Approve" {
			return &e.engine.steps[i]
		}
	}
	return nil
}

func (e *approvalEnv) approve(id identity.Identity, key string) (svcseal.Approved, bool, error) {
	var hash string
	if live, err := e.deps.Store.Rendered(e.ctx, e.id.TenantID, e.deliverable); err == nil {
		hash = live.RenderedHash
	}
	return e.svc.Approve(e.ctx, id, &write.Key{Value: key, Fingerprint: key}, e.tender, e.deliverable,
		svcseal.ApproveInput{ArtifactID: e.artifact, RenderedHash: hash})
}

func artifactState(t *testing.T, id uuid.UUID) string {
	t.Helper()
	var s string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM artifact WHERE id = $1`, id).Scan(&s))
	return s
}

func insertDocumentVersion(t *testing.T, tenant, tender uuid.UUID) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO document_version (id, tenant_id, tender_id, document_id, version_no, object_key,
		content_hash, size_bytes, media_type, received_at, document_role, role_source, role_confidence)
		VALUES ($1, $2, $3, $4, 1, $5, $6, 4, 'application/pdf', now(), 'unknown', 'claim', 0)`, id, tenant, tender, uuid.New(), "k-"+id.String(), id.String())
	require.NoError(t, err)
	return id
}

func documentCited(t *testing.T, id uuid.UUID) bool {
	t.Helper()
	var cited bool
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT cited FROM document_version WHERE id = $1`, id).Scan(&cited))
	return cited
}

func TestDeliverableApprovalSealsTheArtifactAndAdvancesTheWorkflow(t *testing.T) {
	e := newApprovalEnv(t)
	stepID := e.approveStep().ID

	_, _, err := e.approve(e.preparator, "a0")
	assert.Equal(t, "FRESH_AUTHENTICATION_REQUIRED", codeName(t, err), "§7.4.13 step 1")
	prep := e.preparator
	prep.AuthTime = time.Now().UTC().Format(time.RFC3339)
	_, _, err = e.approve(prep, "a1")
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err), "approver level in the owning department (§7.4.13 step 3)")
	_, _, err = e.svc.Approve(e.ctx, e.signer(), &write.Key{Value: "a2", Fingerprint: "a2"}, e.tender, e.deliverable,
		svcseal.ApproveInput{ArtifactID: uuid.New(), RenderedHash: "x"})
	assert.Equal(t, "ARTIFACT_NOT_CURRENT", codeName(t, err), "§7.4.13 step 5")
	other := e.signer()
	other.UserID = uuid.New()
	_, _, err = e.approve(other, "a3")
	assert.Equal(t, "NOT_STEP_HOLDER", codeName(t, err), "§7.4.13 step 7")
	_, _, err = e.svc.Approve(e.ctx, e.signer(), &write.Key{Value: "a3b", Fingerprint: "a3b"}, e.tender, uuid.New(), svcseal.ApproveInput{})
	assert.Equal(t, "DELIVERABLE_NOT_FOUND", codeName(t, err))

	author := e.signer()
	author.UserID = e.preparator.UserID
	e.approveStep().Holders = append(e.approveStep().Holders, author.UserID)
	_, _, err = e.approve(author, "a4")
	assert.Equal(t, "TWO_PERSON_RULE_VIOLATION", codeName(t, err), "the approver authored a content version (§7.4.13 step 9)")

	e.deps.Signatures = signatureImage{err: errcode.New(errcode.SignatureMissing, "")}
	e.svc = svcseal.NewArtifactService(e.deps)
	_, _, err = e.approve(e.signer(), "a5")
	assert.Equal(t, "SIGNATURE_MISSING", codeName(t, err), "§7.4.13 step 10")
	e.deps.Signatures = signatureImage{}
	e.sealed.down = errcode.New(errcode.ObjectStoreUnavailable, "")
	e.svc = svcseal.NewArtifactService(e.deps)
	_, _, err = e.approve(e.signer(), "a6")
	assert.Equal(t, "OBJECT_STORE_UNAVAILABLE", codeName(t, err), "§7.4.13 step 15")
	assert.Equal(t, "rendered", artifactState(t, e.artifact), "a failed put leaves the artifact rendered")
	e.sealed.down = nil

	e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}
	_, _, err = e.approve(e.signer(), "a7")
	assert.Equal(t, "WORKFLOW_ENGINE_UNAVAILABLE", codeName(t, err), "§7.4.13 step 20")
	assert.Equal(t, "rendered", artifactState(t, e.artifact), "the artifact stays rendered for the reconciler")
	require.Equal(t, 1, e.sealed.puts, "the sealed object is kept")
	e.engine.completeErr = nil
	assert.NotContains(t, outboxTypes(t, e.tender.String()), "TenderDeliverableApproved")

	got, replayed, err := e.approve(e.signer(), "a8")
	require.NoError(t, err, "a retry reuses the sealed object and completes the step (§7.4.13 step 6)")
	assert.False(t, replayed)
	assert.Equal(t, 1, e.sealed.puts, "no second put")
	assert.Equal(t, sealing.ArtifactSealed, got.Artifact.State)
	require.NotNil(t, got.Artifact.SealedHash)
	assert.Equal(t, e.signer().UserID, *got.Artifact.ApproverID)
	assert.Equal(t, engDept, *got.Artifact.ApproverDepartmentID)
	assert.Equal(t, 3, *got.Artifact.SealingKeyVersion)
	assert.Equal(t, e.approver.UserID, e.engine.completed[stepID])

	assert.Equal(t, "sealed", artifactState(t, e.artifact))
	var deliverable string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM deliverable WHERE id = $1`, e.deliverable).Scan(&deliverable))
	assert.Equal(t, "approved", deliverable, "§7.4.13 step 23")
	var outcomes int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM review_outcome WHERE tier = 3 AND approved AND actor_subject_id = $1`,
		e.approver.UserID).Scan(&outcomes))
	assert.Equal(t, 1, outcomes, "a tier 3 approve for the Section that declares tier 3")
	assert.Contains(t, entryTypes(t, e.tender), "ArtifactSealed")
	assert.Contains(t, outboxTypes(t, e.tender.String()), "TenderDeliverableApproved")
	assert.Equal(t, got.Artifact.ID, *got.Checks.ArtifactID, "the answer carries the checks (§7.4.13 step 33)")

	again, replayed, err := e.approve(e.signer(), "a8")
	require.NoError(t, err)
	assert.True(t, replayed, "a repeated key answers the first approval")
	assert.Equal(t, got.Artifact.ID, again.Artifact.ID)

	content, err := e.svc.Content(e.ctx, e.id, e.tender, e.artifact)
	require.NoError(t, err)
	body, err := io.ReadAll(content.Body)
	require.NoError(t, err)
	assert.True(t, bytes.HasSuffix(body, []byte("%SEALED")), "the content route serves the decrypted sealed PDF")
	sealedObject := e.sealed.objects[sealing.SealedKey(e.id.TenantID, e.artifact)]
	assert.NotContains(t, string(sealedObject.body), "%PDF", "the stored object is encrypted (§7.4.13 step 14)")
	plain, err := sealenv.SealAll(bytes.Repeat([]byte{9}, 32), body)
	require.NoError(t, err)
	assert.Equal(t, plain, sealedObject.body)
	assert.Equal(t, e.signer().UserID.String(), sealedObject.meta["approver"])
	assert.True(t, sealedObject.retain.After(time.Now().AddDate(9, 11, 0)), "locked for ARTIFACT_LOCK_YEARS after the seal")
}

func TestApprovalOfAStepThatMovedLeavesTheArtifactUnattached(t *testing.T) {
	e := newApprovalEnv(t)
	step := *e.approveStep()
	e.engine.completed = map[uuid.UUID]uuid.UUID{step.ID: uuid.New()}
	e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineInvalidState, Code: "INVALID_TASK_STATE"}

	_, _, err := e.approve(e.signer(), "u1")
	assert.Equal(t, "STEP_ALREADY_COMPLETED", codeName(t, err), "§7.4.13 step 31")
	assert.Equal(t, "unattached", artifactState(t, e.artifact))
	assert.Contains(t, entryTypes(t, e.tender), "ApprovalAttemptUnattached")
	assert.NotContains(t, entryTypes(t, e.tender), "ArtifactSealed")
	assert.NotContains(t, outboxTypes(t, e.tender.String()), "TenderDeliverableApproved", "an unattached artifact publishes nothing")
	var deliverable string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM deliverable WHERE id = $1`, e.deliverable).Scan(&deliverable))
	assert.Equal(t, "awaiting_approval", deliverable, "the Deliverable does not change (§7.4.13 step 31)")

	_, replayed, err := e.approve(e.signer(), "u1")
	assert.True(t, replayed)
	assert.Equal(t, "STEP_ALREADY_COMPLETED", codeName(t, err), "a replay of the key answers the same conflict")
}

func TestPriceDecisionRuleBlocksTheApprovalOfACompiledOffer(t *testing.T) {
	e := newApprovalEnv(t)
	_, err := admin(t).Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id, approval_limits) VALUES ($1, $2)`, e.id.TenantID,
		`[{"decision_kind":"price","min_value":"1","approver_role":"cfo"}]`)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET estimated_value = 500, estimated_value_currency = 'AED' WHERE id = $1`, e.tender)
	require.NoError(t, err)
	e.deps.Roles = offerRole{}
	e.svc = svcseal.NewArtifactService(e.deps)

	_, _, err = e.approve(e.signer(), "p1")
	assert.Equal(t, "PRICE_DECISION_REQUIRED", codeName(t, err), "§7.4.13 step 9")
	assert.Equal(t, "rendered", artifactState(t, e.artifact))
	assert.Zero(t, e.sealed.puts, "nothing is sealed before the checks pass")
	insertPriceDecision(t, e.artifactEnv, 1)
	_, _, err = e.approve(e.signer(), "p2")
	require.NoError(t, err)
}
