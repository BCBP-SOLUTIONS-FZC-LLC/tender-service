//go:build integration

package postgres_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	libkeys "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/keys"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	sealenv "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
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

var markerSealedAt = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

func (m *marker) SealPDF(_ context.Context, _ uuid.UUID, in port.PDFSeal) (port.PDFSealed, error) {
	m.last = in
	return port.PDFSealed{PDF: append(bytes.Clone(in.PDF), []byte("\n%SEALED")...), KeyVersion: 3, TSAProfile: "test-profile", SealedAt: markerSealedAt}, nil
}

// rivalSealed lets a competing approval store its object under the artifact's key just before the caller's conditional put,
// the one point where a sealed object can appear after the caller's check found none.
type rivalSealed struct {
	*memSealed
	rival func()
}

func (r *rivalSealed) PutSealed(ctx context.Context, key string, body []byte, retain time.Time, meta map[string]string) error {
	if f := r.rival; f != nil {
		r.rival = nil
		f()
	}
	return r.memSealed.PutSealed(ctx, key, body, retain, meta)
}

// seed stores an object another caller sealed under the artifact's key.
func (m *memSealed) seed(key string, meta map[string]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[key] = sealedObject{body: []byte("sealed by another caller"), meta: meta, retain: time.Now().AddDate(10, 0, 0)}
}

type approvalEnv struct {
	*artifactEnv
	sealed *memSealed
	signed *marker
	// keys issues a data key of its own for every object the approval seals (LLD §7.2.19).
	keys *keyBook
}

func newApprovalEnv(t *testing.T) *approvalEnv {
	t.Helper()
	a := newArtifactEnv(t)
	e := &approvalEnv{artifactEnv: a, sealed: &memSealed{objects: map[string]sealedObject{}}, signed: &marker{}, keys: newKeyBook(t)}
	e.deps.Sealed, e.deps.Keys, e.deps.RecordKeys, e.deps.Signatures, e.deps.PDF = e.sealed, e.keys, e.keys, signatureImage{}, e.signed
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

// sealColumns reads the seal format version and the timestamp authority profile of a decision or Submission record.
func sealColumns(t *testing.T, table string, id uuid.UUID) (version int, profile string) {
	t.Helper()
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT seal_version, tsa_profile FROM `+table+` WHERE id = $1`, id).Scan(&version, &profile))
	return version, profile
}

// artifactProfile reads the timestamp authority profile of an artifact's seal.
func artifactProfile(t *testing.T, id uuid.UUID) string {
	t.Helper()
	var profile string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT tsa_profile FROM artifact WHERE id = $1`, id).Scan(&profile))
	return profile
}

func insertDocumentVersion(t *testing.T, tenant, tender uuid.UUID) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO document_version (id, tenant_id, tender_id, document_id, version_no, object_key,
		content_hash, size_bytes, media_type, received_at, document_role, role_source, role_confidence, scan_state, scan_completed_at)
		VALUES ($1, $2, $3, $4, 1, $5, $6, 4, 'application/pdf', now(), 'unknown', 'claim', 0, 'clean', now())`,
		id, tenant, tender, uuid.New(), "k-"+id.String(), id.String())
	require.NoError(t, err)
	return id
}

func documentCited(t *testing.T, id uuid.UUID) bool {
	t.Helper()
	var cited bool
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT cited FROM document_version WHERE id = $1`, id).Scan(&cited))
	return cited
}

// approvalStages records the stages an approval times, in order.
type approvalStages struct {
	port.NopMetrics
	stages []string
}

func (a *approvalStages) ApprovalStage(stage string, _ time.Duration) {
	a.stages = append(a.stages, stage)
}

func TestDeliverableApprovalRecordsItsStageDurations(t *testing.T) {
	e := newApprovalEnv(t)
	rec := &approvalStages{}
	e.deps.Metrics = rec
	e.svc = svcseal.NewArtifactService(e.deps)

	_, _, err := e.approve(e.signer(), "timed")
	require.NoError(t, err)
	assert.Equal(t, []string{"step_read", "checks", "data_key", "object_put", "completion", "total"}, rec.stages,
		"each timed step is recorded as it ends and the whole call last (§14.2 rule 3)")

	rec.stages = nil
	_, _, err = e.approve(e.signer(), "timed")
	require.NoError(t, err)
	assert.Equal(t, []string{"total"}, rec.stages, "a replayed key does no step and still records its total")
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
	object := e.sealed.objects[sealing.SealedKey(e.id.TenantID, e.artifact)]
	stored := sha256.Sum256(object.body)
	assert.Equal(t, hex.EncodeToString(stored[:]), object.meta["stored-hash"], "the object carries the hash of its stored bytes (TS-Q60)")
	assert.Equal(t, *got.Artifact.SealedHash, object.meta["sealed-hash"])
	assert.NotEqual(t, object.meta["stored-hash"], *got.Artifact.SealedHash, "the sealed hash is that of the plaintext, not the stored bytes")
	assert.Equal(t, sealing.ArtifactSealed, got.Artifact.State)
	require.NotNil(t, got.Artifact.SealedHash)
	assert.Equal(t, e.signer().UserID, *got.Artifact.ApproverID)
	assert.Equal(t, engDept, *got.Artifact.ApproverDepartmentID)
	assert.Equal(t, 3, *got.Artifact.SealingKeyVersion)
	assert.Equal(t, "test-profile", artifactProfile(t, e.artifact), "the artifact keeps the timestamp authority profile of its seal")
	assert.Equal(t, "test-profile", *got.Artifact.TSAProfile)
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
	key := e.keys.src.Unwrap(e.artifact, libkeys.WrappedKey(sealedObject.meta["wrapped-data-key"]))
	opened, err := io.ReadAll(sealenv.NewDecryptReader(key, int64(len(body)), bytes.NewReader(sealedObject.body)))
	require.NoError(t, err)
	assert.Equal(t, body, opened, "the stored object opens under the data key its metadata wraps")
	assert.Equal(t, e.signer().UserID.String(), sealedObject.meta["approver"])
	assert.True(t, sealedObject.retain.Equal(markerSealedAt.AddDate(10, 0, 0)), "locked for ARTIFACT_LOCK_YEARS after the seal")
}

func TestDeliverableApprovalWithTheTwoPersonRuleOffShowsTheReason(t *testing.T) {
	e := newApprovalEnv(t)
	ctx := context.Background()
	waiver := uuid.New()
	_, err := admin(t).Exec(ctx, `INSERT INTO two_person_rule_waiver (id, tenant_id, switched_off_at, switched_off_by, protected) VALUES ($1, $2, now(), $3, $4)`,
		waiver, e.id.TenantID, e.id.UserID, "vault:v1:"+base64.StdEncoding.EncodeToString([]byte(`{"reason":"one estimator on site"}`)))
	require.NoError(t, err)
	_, err = admin(t).Exec(ctx, `INSERT INTO tenant_settings (tenant_id, two_person_rule, two_person_rule_waiver_id) VALUES ($1, false, $2)
		ON CONFLICT (tenant_id) DO UPDATE SET two_person_rule = false, two_person_rule_waiver_id = $2`, e.id.TenantID, waiver)
	require.NoError(t, err)

	got, _, err := e.approve(e.signer(), "off")
	require.NoError(t, err)
	assert.Equal(t, new("one estimator on site"), got.Artifact.TwoPersonRuleOffReason)

	// Switching the rule on again closes the waiver and leaves the approval's reason in place.
	_, err = admin(t).Exec(ctx, `UPDATE tenant_settings SET two_person_rule = true, two_person_rule_waiver_id = NULL WHERE tenant_id = $1`, e.id.TenantID)
	require.NoError(t, err)
	read, err := e.svc.Get(e.ctx, e.id, e.tender, e.artifact)
	require.NoError(t, err)
	assert.Equal(t, new("one estimator on site"), read.TwoPersonRuleOffReason)
}

func TestSealedArtifactContent_CopyGoneOrTampered_AnswersEvidenceIntegrityFailedAndCounts(t *testing.T) {
	tests := []struct {
		name     string
		reason   string
		tampered int
		damage   func(o sealedObject, key string, e *approvalEnv)
	}{
		{"the sealed object is gone", "missing", 0, func(_ sealedObject, key string, e *approvalEnv) { delete(e.sealed.objects, key) }},
		// A part that fails authentication also counts as a tampered decrypt (LLD §16.16 rule 5).
		{"the stored bytes fail authentication", "mismatch", 1, func(o sealedObject, key string, e *approvalEnv) {
			body := append([]byte(nil), o.body...)
			body[0] ^= 1
			e.sealed.objects[key] = sealedObject{body: body, meta: o.meta, retain: o.retain}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newApprovalEnv(t)
			_, _, err := e.approve(e.signer(), "sealed")
			require.NoError(t, err)
			key := sealing.SealedKey(e.id.TenantID, e.artifact)
			e.sealed.mu.Lock()
			tt.damage(e.sealed.objects[key], key, e)
			e.sealed.mu.Unlock()
			metrics := mocks.NewMockMetrics(gomock.NewController(t))
			metrics.EXPECT().EvidenceIntegrityFailure("artifact", tt.reason).Times(1)
			metrics.EXPECT().DecryptFailure("tampered").Times(tt.tampered)
			e.deps.Metrics = metrics
			svc := svcseal.NewArtifactService(e.deps)

			got, err := svc.Content(e.ctx, e.id, e.tender, e.artifact)

			assert.Equal(t, "EVIDENCE_INTEGRITY_FAILED", codeName(t, err))
			assert.Nil(t, got.Body, "a refused download carries no bytes")
		})
	}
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

func TestUnattachedArtifactKeepsTheTwoPersonWaiverItWasSignedUnder(t *testing.T) {
	e := newApprovalEnv(t)
	ctx := context.Background()
	waiver := uuid.New()
	_, err := admin(t).Exec(ctx, `INSERT INTO two_person_rule_waiver (id, tenant_id, switched_off_at, switched_off_by, protected) VALUES ($1, $2, now(), $3, $4)`,
		waiver, e.id.TenantID, e.id.UserID, "vault:v1:"+base64.StdEncoding.EncodeToString([]byte(`{"reason":"one estimator on site"}`)))
	require.NoError(t, err)
	_, err = admin(t).Exec(ctx, `INSERT INTO tenant_settings (tenant_id, two_person_rule, two_person_rule_waiver_id) VALUES ($1, false, $2)
		ON CONFLICT (tenant_id) DO UPDATE SET two_person_rule = false, two_person_rule_waiver_id = $2`, e.id.TenantID, waiver)
	require.NoError(t, err)
	step := *e.approveStep()
	e.engine.completed = map[uuid.UUID]uuid.UUID{step.ID: uuid.New()}
	e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineInvalidState, Code: "INVALID_TASK_STATE"}

	_, _, err = e.approve(e.signer(), "unattached-waived")
	require.Equal(t, "STEP_ALREADY_COMPLETED", codeName(t, err))

	read, err := e.svc.Get(e.ctx, e.id, e.tender, e.artifact)
	require.NoError(t, err)
	assert.Equal(t, new("one estimator on site"), read.TwoPersonRuleOffReason, "§7.4.13 steps 22 and 28")
}

// sealingSignalOnlySteps accepts a completion and applies it later, as the engine's signal-only answer does.
type sealingSignalOnlySteps struct{ *fakeEngine }

func (sealingSignalOnlySteps) CompleteTask(context.Context, identity.Identity, portlc.Task, map[string]any, string) error {
	return nil
}

func TestApproval_CompletionNotYetAppliedByTheEngine_AnswersUnavailableAndKeepsTheArtifactRendered(t *testing.T) {
	e := newApprovalEnv(t)
	e.deps.Steps = sealingSignalOnlySteps{fakeEngine: e.engine}
	e.svc = svcseal.NewArtifactService(e.deps)

	_, _, err := e.approve(e.signer(), "signal-only")

	assert.Equal(t, "WORKFLOW_ENGINE_UNAVAILABLE", codeName(t, err), "the read-back shows the approver's own task still open, which is no conflict")
	assert.Equal(t, "rendered", artifactState(t, e.artifact))
	assert.NotContains(t, entryTypes(t, e.tender), "ApprovalAttemptUnattached")
	assert.NotContains(t, entryTypes(t, e.tender), "ArtifactSealed")
}

func TestPriceDecisionRuleBlocksTheApprovalOfACompiledOffer(t *testing.T) {
	e := newApprovalEnv(t)
	_, err := admin(t).Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id, approval_limits) VALUES ($1, $2)`+limitsUpsert, e.id.TenantID,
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

func TestApprovalFindsTheSealPendingForAnotherCaller(t *testing.T) {
	tests := []struct {
		name string
		// arrange stores the competing object, either before the approval starts or at the moment of its put.
		arrange func(e *approvalEnv, key string, step portlc.Step)
	}{
		{"an object of another approver", func(e *approvalEnv, key string, step portlc.Step) {
			e.sealed.seed(key, map[string]string{"approver": uuid.NewString(), "task-id": step.ID.String()})
		}},
		{"an object of the same approver on another task", func(e *approvalEnv, key string, _ portlc.Step) {
			e.sealed.seed(key, map[string]string{"approver": e.signer().UserID.String(), "task-id": uuid.NewString()})
		}},
		{"a conditional put that loses to an existing object", func(e *approvalEnv, key string, step portlc.Step) {
			rival := &rivalSealed{memSealed: e.sealed, rival: func() {
				e.sealed.seed(key, map[string]string{"approver": e.signer().UserID.String(), "task-id": step.ID.String()})
			}}
			e.deps.Sealed = rival
			e.svc = svcseal.NewArtifactService(e.deps)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newApprovalEnv(t)
			step := *e.approveStep()
			key := sealing.SealedKey(e.id.TenantID, e.artifact)
			tt.arrange(e, key, step)

			_, _, err := e.approve(e.signer(), "pending")
			assert.Equal(t, "ARTIFACT_SEAL_PENDING", codeName(t, err), "§7.4.13 steps 6 and 14")
			assert.Equal(t, "rendered", artifactState(t, e.artifact), "the artifact stays rendered")
			assert.Equal(t, "sealed by another caller", string(e.sealed.objects[key].body), "the existing object is left as it is")
			assert.Zero(t, e.sealed.puts, "this caller stored nothing")
			assert.NotContains(t, e.engine.completed, step.ID, "the step is not completed")
			assert.NotContains(t, outboxTypes(t, e.tender.String()), "TenderDeliverableApproved")
		})
	}
}

func TestApprovalOfAStepThatIsNotOpenIsRefused(t *testing.T) {
	tests := []struct {
		name string
		// arrange closes the way to the step; wantPuts is the sealed objects stored by the time of the refusal.
		arrange  func(t *testing.T, e *approvalEnv)
		wantPuts int
	}{
		{"a Deliverable with no approval node", func(t *testing.T, e *approvalEnv) {
			_, err := admin(t).Exec(context.Background(), `UPDATE deliverable SET approve_node_key = NULL WHERE id = $1`, e.deliverable)
			require.NoError(t, err)
		}, 0},
		{"a Stage with no instance", func(t *testing.T, e *approvalEnv) {
			unstarted := insertStage(t, e.id.TenantID, e.tender, "post_bid_award", false)
			_, err := admin(t).Exec(context.Background(), `UPDATE deliverable SET stage_id = $2 WHERE id = $1`, e.deliverable, unstarted)
			require.NoError(t, err)
		}, 0},
		{"a step that is no longer open", func(_ *testing.T, e *approvalEnv) {
			e.engine.steps = nil
		}, 0},
		{"an invalid instance state answered by the engine", func(_ *testing.T, e *approvalEnv) {
			e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineInvalidState, Code: "INVALID_INSTANCE_STATE"}
		}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newApprovalEnv(t)
			step := *e.approveStep()
			tt.arrange(t, e)

			_, _, err := e.approve(e.signer(), "closed")
			assert.Equal(t, "STEP_NOT_OPEN", codeName(t, err), "§7.4.13 steps 7 and 20")
			assert.Equal(t, tt.wantPuts, e.sealed.puts, "a refusal of the engine keeps the sealed object (§7.4.13 step 20)")
			assert.Equal(t, "rendered", artifactState(t, e.artifact), "the artifact stays rendered")
			assert.NotContains(t, e.engine.completed, step.ID)
			assert.NotContains(t, outboxTypes(t, e.tender.String()), "TenderDeliverableApproved")
		})
	}
}

// sealingOutboxDownOnce fails the first event it is given, which rolls the approval's write back.
type sealingOutboxDownOnce struct {
	port.Outbox
	failed *bool
}

func (o sealingOutboxDownOnce) Enqueue(ctx context.Context, events ...port.Event) error {
	if !*o.failed {
		*o.failed = true
		return errors.New("outbox down")
	}
	return o.Outbox.Enqueue(ctx, events...)
}

func TestApprovalRetriedAfterTheEngineAcceptedItAndTheWriteFailedIsFinished(t *testing.T) {
	e := newApprovalEnv(t)
	e.deps.Outbox = sealingOutboxDownOnce{Outbox: e.deps.Outbox, failed: new(bool)}
	e.svc = svcseal.NewArtifactService(e.deps)
	step := *e.approveStep()

	_, _, err := e.approve(e.signer(), "first")
	require.ErrorContains(t, err, "outbox down")
	require.Contains(t, e.engine.completed, step.ID, "the engine accepted the approval")
	require.Equal(t, "rendered", artifactState(t, e.artifact))

	other := e.signer()
	other.UserID = uuid.New()
	_, _, err = e.approve(other, "other")
	assert.Equal(t, "STEP_NOT_OPEN", codeName(t, err), "only the approver who completed the step finishes it")

	got, _, err := e.approve(e.signer(), "second")

	require.NoError(t, err, "a retry finishes the approval (§7.4.13 step 34)")
	assert.Equal(t, e.artifact, got.Artifact.ID)
	assert.Equal(t, "sealed", artifactState(t, e.artifact))
	assert.Equal(t, 1, e.sealed.puts, "the sealed object of the first attempt is used")
}

// replaceContent makes a new content version current on one Section without voiding the artifact, as a write that
// raced the render would.
func replaceContent(t *testing.T, e *approvalEnv) {
	t.Helper()
	id := uuid.New()
	for _, q := range []string{
		`INSERT INTO content_version (id, tenant_id, section_id, version_no, object_key, content_hash, author_subject_id)
			SELECT $1, tenant_id, section_id, 901, object_key, content_hash, author_subject_id FROM content_version
			WHERE id = (SELECT current_content_version_id FROM section WHERE deliverable_id = $2 AND skeleton_entry_key = 'scope')`,
		`UPDATE section SET current_content_version_id = $1 WHERE deliverable_id = $2 AND skeleton_entry_key = 'scope'`,
	} {
		tag, err := admin(t).Exec(context.Background(), q, id, e.deliverable)
		require.NoError(t, err)
		require.EqualValues(t, 1, tag.RowsAffected())
	}
}

func TestApprovalOfAnArtifactWhoseContentChangedSinceItsRenderSealsNothing(t *testing.T) {
	e := newApprovalEnv(t)
	step := *e.approveStep()
	replaceContent(t, e)

	_, _, err := e.approve(e.signer(), "stale")

	assert.Equal(t, "ARTIFACT_NOT_CURRENT", codeName(t, err), "§7.4.13 step 6")
	assert.Zero(t, e.sealed.puts)
	assert.Equal(t, "rendered", artifactState(t, e.artifact))
	assert.NotContains(t, e.engine.completed, step.ID)
	assert.Zero(t, documentsPurgeKeyRows(t, e.id.TenantID, "stale"))
}

func TestApprovalWithAStoredSealFinishesAfterTheContentChanged(t *testing.T) {
	e := newApprovalEnv(t)
	e.deps.Outbox = sealingOutboxDownOnce{Outbox: e.deps.Outbox, failed: new(bool)}
	e.svc = svcseal.NewArtifactService(e.deps)
	_, _, err := e.approve(e.signer(), "first")
	require.ErrorContains(t, err, "outbox down")
	require.Equal(t, 1, e.sealed.puts)
	replaceContent(t, e)

	_, _, err = e.approve(e.signer(), "second")

	require.NoError(t, err, "an artifact with a sealed object skips the comparison (§7.4.13 step 6)")
	assert.Equal(t, "sealed", artifactState(t, e.artifact))
}

// useNativeFile turns the Deliverable's artifact into a native file and returns the file's hash.
func useNativeFile(t *testing.T, e *approvalEnv) string {
	t.Helper()
	native := []byte("PK native file bytes")
	sum := sha256.Sum256(native)
	hash := hex.EncodeToString(sum[:])
	key := "tenants/" + e.id.TenantID.String() + "/native/" + e.artifact.String()
	file := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO content_version (id, tenant_id, section_id, version_no, object_key, content_hash,
		author_subject_id, file_name, media_type, scan_state, size_bytes)
		SELECT $1, tenant_id, id, 900, $5, $2, $3, 'bid-bond.docx', 'application/msword', 'pending', $6 FROM section WHERE deliverable_id = $4 AND skeleton_entry_key = 'scope'`,
		file, hash, uuid.New(), e.deliverable, key, len(native))
	require.NoError(t, err)
	e.sealFile(t, e.keys, file, native)
	_, err = admin(t).Exec(context.Background(), `UPDATE section SET current_content_version_id = $2 WHERE deliverable_id = $1 AND skeleton_entry_key = 'scope'`,
		e.deliverable, file)
	require.NoError(t, err)
	// The artifact's sources are what a render would use now.
	_, err = admin(t).Exec(context.Background(), `UPDATE artifact SET rendering_template = 'native_file', rendered_object_key = $2, rendered_hash = $3,
		source_versions = (SELECT jsonb_agg(current_content_version_id::text ORDER BY position) FROM section
			WHERE deliverable_id = $4 AND current_content_version_id IS NOT NULL AND state <> 'abandoned') WHERE id = $1`, e.artifact, key, hash, e.deliverable)
	require.NoError(t, err)
	return hash
}

func TestApprovalOfANativeFileKeepsTheEmbeddedFileOfALostAttempt(t *testing.T) {
	e := newApprovalEnv(t)
	hash := useNativeFile(t, e)
	embedded := sealing.EmbeddedKey(e.id.TenantID, e.artifact)
	e.sealed.seed(embedded, map[string]string{"approver": e.signer().UserID.String(), "task-id": e.approveStep().ID.String()})

	got, _, err := e.approve(e.signer(), "native-retry")
	require.NoError(t, err, "an embedded file stored by a failed attempt does not hold the seal pending (§7.4.13 steps 13 and 14)")
	assert.Equal(t, hash, *got.Artifact.EmbeddedFileHash)
	assert.Equal(t, "sealed by another caller", string(e.sealed.objects[embedded].body), "the locked object is left as it is")
	assert.Contains(t, e.sealed.objects, sealing.SealedKey(e.id.TenantID, e.artifact))
	assert.Equal(t, 1, e.sealed.puts, "only the wrapper is stored")
}

func TestApprovalOfANativeFileLocksTheFileBesideTheSeal(t *testing.T) {
	e := newApprovalEnv(t)
	hash := useNativeFile(t, e)
	got, _, err := e.approve(e.signer(), "native")
	require.NoError(t, err)
	assert.Equal(t, hash, *got.Artifact.EmbeddedFileHash)
	locked, ok := e.sealed.objects[sealing.EmbeddedKey(e.id.TenantID, e.artifact)]
	require.True(t, ok, "the native file is stored under object lock beside the sealed wrapper (§7.4.13 step 14)")
	assert.Equal(t, hash, locked.meta["embedded-file-hash"])
	wrapper := e.sealed.objects[sealing.SealedKey(e.id.TenantID, e.artifact)]
	for _, o := range []sealedObject{locked, wrapper} {
		stored := sha256.Sum256(o.body)
		assert.Equal(t, hex.EncodeToString(stored[:]), o.meta["stored-hash"], "each object carries the hash of its own stored bytes (TS-Q60)")
	}
	assert.Equal(t, 2, e.sealed.puts)
	assert.NotEmpty(t, locked.meta["wrapped-data-key"])
	assert.NotEqual(t, wrapper.meta["wrapped-data-key"], locked.meta["wrapped-data-key"],
		"the embedded file is sealed under its own data key: a key seals one content per part number (LLD §7.2.19)")
}

func TestDeliverableApprovalReturnsEveryStoreAndPeerFailure(t *testing.T) {
	sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
		e := newApprovalEnv(t)
		svc := faultyArtifacts(t, f, e.deps)
		hash := ""
		if live, err := e.deps.Store.Rendered(e.ctx, e.id.TenantID, e.deliverable); err == nil {
			hash = live.RenderedHash
		}
		return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
			_, _, err := svc.Approve(e.ctx, e.signer(), &write.Key{Value: "a", Fingerprint: "a"}, e.tender, e.deliverable,
				svcseal.ApproveInput{ArtifactID: e.artifact, RenderedHash: hash})
			return err
		}}
	}, nil, nil)
}

func TestReplayedDeliverableApprovalReturnsEveryStoreFailure(t *testing.T) {
	sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
		e := newApprovalEnv(t)
		first, _, err := e.approve(e.signer(), "a")
		require.NoError(t, err)
		svc := faultyArtifacts(t, f, e.deps)
		return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
			got, replayed, err := svc.Approve(e.ctx, e.signer(), &write.Key{Value: "a", Fingerprint: "a"}, e.tender, e.deliverable,
				svcseal.ApproveInput{ArtifactID: e.artifact, RenderedHash: *first.Checks.RenderedHash})
			if err == nil {
				require.True(t, replayed, "the key was completed by the first approval")
				require.Equal(t, first.Artifact.ID, got.Artifact.ID)
			}
			return err
		}}
	}, nil, nil)
}

// sealingSignatureHook runs a test's action at the approval's last read, between its checks and its claim.
type sealingSignatureHook struct {
	signatureImage
	before func()
}

func (h sealingSignatureHook) Signature(ctx context.Context, tenantID, userID uuid.UUID) ([]byte, string, error) {
	h.before()
	return h.signatureImage.Signature(ctx, tenantID, userID)
}

func TestApprovalOfAnArtifactARenderReplacedBeforeItsClaimSealsNothing(t *testing.T) {
	e := newApprovalEnv(t)
	step := *e.approveStep()
	var renderErr error
	renders := 0
	e.deps.Signatures = sealingSignatureHook{before: func() {
		renders++
		_, _, renderErr = e.render(e.approver, "replacing")
	}}
	e.svc = svcseal.NewArtifactService(e.deps)

	_, _, err := e.approve(e.signer(), "late")

	require.Equal(t, 1, renders)
	require.NoError(t, renderErr, "no approval was under way when the render committed")
	assert.Equal(t, "ARTIFACT_NOT_CURRENT", codeName(t, err), "§7.4.13 step 12")
	assert.Zero(t, e.sealed.puts, "nothing is sealed for a voided artifact")
	assert.NotContains(t, e.engine.completed, step.ID)
	assert.Zero(t, documentsPurgeKeyRows(t, e.id.TenantID, "late"), "the refused claim stores no key")
}

// sealingStepsHook runs a test's action just before the engine completes the task, the point between the approval's
// checks and its effect where another caller can change the artifact.
type sealingStepsHook struct {
	*fakeEngine
	before func()
}

func (h sealingStepsHook) CompleteTask(ctx context.Context, caller identity.Identity, task portlc.Task, outputs map[string]any, key string) error {
	if h.before != nil {
		h.before()
	}
	return h.fakeEngine.CompleteTask(ctx, caller, task, outputs, key)
}

// sealingNoSystemDepartments names a Tender BD department no caller belongs to, so only a grant opens a restricted Tender.
type sealingNoSystemDepartments struct{}

func (sealingNoSystemDepartments) Resolve(context.Context, uuid.UUID) (access.SystemDepartments, error) {
	return access.SystemDepartments{TenderBD: uuid.New()}, nil
}

func sealingApprove(e *approvalEnv, id identity.Identity, key string, tender, deliverable uuid.UUID) (svcseal.Approved, bool, error) {
	var hash string
	if live, err := e.deps.Store.Rendered(e.ctx, e.id.TenantID, e.deliverable); err == nil {
		hash = live.RenderedHash
	}
	return e.svc.Approve(asTenant(id.TenantID), id, &write.Key{Value: key, Fingerprint: key}, tender, deliverable,
		svcseal.ApproveInput{ArtifactID: e.artifact, RenderedHash: hash})
}

func sealingDeliverableState(t *testing.T, id uuid.UUID) string {
	t.Helper()
	var s string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM deliverable WHERE id = $1`, id).Scan(&s))
	return s
}

// sealingAssertNothingSealed checks an approval that was refused left the artifact as it was and published nothing.
func sealingAssertNothingSealed(t *testing.T, e *approvalEnv, wantState string) {
	t.Helper()
	assert.Equal(t, wantState, artifactState(t, e.artifact))
	assert.Equal(t, "awaiting_approval", sealingDeliverableState(t, e.deliverable), "the Deliverable does not change")
	assert.NotContains(t, entryTypes(t, e.tender), "ArtifactSealed")
	assert.NotContains(t, outboxTypes(t, e.tender.String()), "TenderDeliverableApproved")
}

func TestApproval_TenderNotVisible_Returns404(t *testing.T) {
	e := newApprovalEnv(t)
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	acc := svclc.NewAccess(sealingNoSystemDepartments{}, grantsFor{}, store)
	e.deps.Tenders = svclc.NewGate(svclc.NewTenders(acc, store, nil, nil, nil, nil))
	e.svc = svcseal.NewArtifactService(e.deps)
	stranger := e.signer()
	stranger.TenantID, stranger.UserID = uuid.New(), uuid.New()
	cases := []struct {
		name   string
		caller identity.Identity
		tender uuid.UUID
	}{
		{"an unknown Tender", e.signer(), uuid.New()},
		{"a Tender of another tenant", stranger, e.tender},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := sealingApprove(e, tc.caller, "notfound-"+uuid.NewString(), tc.tender, e.deliverable)
			assert.Equal(t, "TENDER_NOT_FOUND", codeName(t, err), "§12.4 order 4")
			assert.Zero(t, e.sealed.puts)
		})
	}
}

func TestApproval_DeliverableNotAwaitingApproval_Returns409(t *testing.T) {
	cases := []struct {
		name, state string
		// admin calls as a Tender admin, who keeps standing on the Tender when no working department is left.
		admin bool
	}{
		{"not started", "not_started", false},
		{"in preparation", "in_preparation", false},
		{"in review", "in_review", false},
		{"already approved", "approved", false},
		{"abandoned", "abandoned", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newApprovalEnv(t)
			asReplica(t, fmt.Sprintf(`UPDATE deliverable SET state = '%s' WHERE id = '%s'`, tc.state, e.deliverable))
			caller := e.signer()
			if tc.admin {
				caller.Roles = []string{identity.RoleTenderAdmin}
			}

			_, _, err := e.approve(caller, "state")
			assert.Equal(t, "DELIVERABLE_NOT_AWAITING_APPROVAL", codeName(t, err), "§7.4.13 step 2")
			assert.Equal(t, tc.state, sealingDeliverableState(t, e.deliverable))
			assert.Equal(t, "rendered", artifactState(t, e.artifact))
			assert.Zero(t, e.sealed.puts)
		})
	}
}

func TestApproval_NoRenderedArtifact_Returns409(t *testing.T) {
	cases := []struct{ name, state string }{
		{"the live artifact was voided", "voided"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newApprovalEnv(t)
			asReplica(t, fmt.Sprintf(`UPDATE artifact SET state = '%s' WHERE id = '%s'`, tc.state, e.artifact))

			_, _, err := sealingApprove(e, e.signer(), "norendered", e.tender, e.deliverable)
			assert.Equal(t, "NO_RENDERED_ARTIFACT", codeName(t, err), "§7.4.13 step 5")
			sealingAssertNothingSealed(t, e, tc.state)
			assert.Zero(t, e.sealed.puts)
		})
	}
}

func TestApprovalReplay_CallerLostViewAccess_Returns404(t *testing.T) {
	cases := []struct {
		name string
		// lose takes the caller's view of the Tender away after the first approval.
		lose func(t *testing.T, e *approvalEnv) identity.Identity
	}{
		{"a caller with no standing on the Tender", func(_ *testing.T, e *approvalEnv) identity.Identity {
			id := e.signer()
			id.UserID, id.Departments = uuid.New(), nil
			return id
		}},
		{"a restricted Tender whose grant is gone", func(t *testing.T, e *approvalEnv) identity.Identity {
			asReplica(t, fmt.Sprintf(`UPDATE tender SET restricted = true WHERE id = '%s'`, e.tender))
			store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
			acc := svclc.NewAccess(sealingNoSystemDepartments{}, grantsFor{}, store)
			e.deps.Tenders = svclc.NewGate(svclc.NewTenders(acc, store, nil, nil, nil, nil))
			e.svc = svcseal.NewArtifactService(e.deps)
			return e.signer()
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newApprovalEnv(t)
			first, _, err := e.approve(e.signer(), "replay")
			require.NoError(t, err)
			caller := tc.lose(t, e)

			got, _, err := sealingApprove(e, caller, "replay", e.tender, e.deliverable)
			assert.Equal(t, "TENDER_NOT_FOUND", codeName(t, err), "§10.3 rule 8")
			assert.Equal(t, uuid.Nil, got.Artifact.ID, "the first answer is not replayed")
			assert.Equal(t, first.Artifact.ID, e.artifact)
		})
	}
}

func TestApproval_ArtifactNoLongerRenderedWhenLocked_Returns409AndRollsBack(t *testing.T) {
	cases := []struct{ name, state, set string }{
		{"voided meanwhile", "voided", `state = 'voided'`},
		{"sealed meanwhile", "sealed", fmt.Sprintf(`state = 'sealed', sealed_object_key = 'other', sealed_hash = 'h', approver_subject_id = '%s', sealed_at = now(), auth_time = now()`, uuid.New())},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newApprovalEnv(t)
			e.deps.Steps = sealingStepsHook{fakeEngine: e.engine, before: func() {
				asReplica(t, fmt.Sprintf(`UPDATE artifact SET %s WHERE id = '%s'`, tc.set, e.artifact))
			}}
			e.svc = svcseal.NewArtifactService(e.deps)

			_, _, err := e.approve(e.signer(), "lock")
			assert.Equal(t, "ARTIFACT_NOT_CURRENT", codeName(t, err), "§7.4.13 step 21")
			sealingAssertNothingSealed(t, e, tc.state)
			assert.NotContains(t, entryTypes(t, e.tender), "ApprovalAttemptUnattached")
			var kept bool
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT result_type = 'artifact_approval' AND lease_until IS NOT NULL
				AND response_status IS NULL FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = 'lock'`, e.id.TenantID).Scan(&kept))
			assert.True(t, kept, "the reconciler finishes the attempt from the leased key row (§7.4.13 step 12, §7.4.14 step 8)")
		})
	}
}

// sealingEncryptFails is a key service that seals nothing for the database.
type sealingEncryptFails struct{ openCrypto }

func (sealingEncryptFails) Encrypt(context.Context, uuid.UUID, string, uuid.UUID, []byte) (string, error) {
	return "", errcode.New(errcode.EncryptionUnavailable, "")
}

// sealingPutFails refuses the put of one object.
type sealingPutFails struct {
	*memSealed
	key string
}

func (s sealingPutFails) PutSealed(ctx context.Context, key string, body []byte, retain time.Time, meta map[string]string) error {
	if key == s.key {
		return errcode.New(errcode.ObjectStoreUnavailable, "")
	}
	return s.memSealed.PutSealed(ctx, key, body, retain, meta)
}

func TestApproval_StoreOrKeyServiceFailsBeforeTheCompletion_Answers503AndSealsNothing(t *testing.T) {
	cases := []struct {
		name  string
		code  string
		setup func(t *testing.T, e *approvalEnv)
	}{
		{"the frozen source data cannot be encrypted", "ENCRYPTION_UNAVAILABLE", func(_ *testing.T, e *approvalEnv) { e.deps.Crypto = sealingEncryptFails{} }},
		{"the embedded native file cannot be put", "OBJECT_STORE_UNAVAILABLE", func(t *testing.T, e *approvalEnv) {
			useNativeFile(t, e)
			e.deps.Sealed = sealingPutFails{memSealed: e.sealed, key: sealing.EmbeddedKey(e.id.TenantID, e.artifact)}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newApprovalEnv(t)
			tc.setup(t, e)
			e.svc = svcseal.NewArtifactService(e.deps)

			_, _, err := e.approve(e.signer(), "fails")

			assert.Equal(t, tc.code, codeName(t, err))
			sealingAssertNothingSealed(t, e, "rendered")
			assert.NotContains(t, e.engine.completed, e.approveStep().ID, "the step is not completed")
		})
	}
}

func TestApproval_SealedRecordCitesItsSourcesAndNamesTheirHashes(t *testing.T) {
	cases := []struct {
		name   string
		native bool
	}{
		{"a rendered PDF", false},
		{"a native file", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newApprovalEnv(t)
			var fileHash string
			if tc.native {
				fileHash = useNativeFile(t, e)
			}
			cited := insertDocumentVersion(t, e.id.TenantID, e.tender)
			asReplica(t, fmt.Sprintf(`UPDATE content_version SET cited_document_version_ids = ARRAY['%s']::uuid[]
				WHERE section_id IN (SELECT id FROM section WHERE deliverable_id = '%s')`, cited, e.deliverable))

			got, _, err := e.approve(e.signer(), "record")
			require.NoError(t, err)

			assert.True(t, documentCited(t, cited), "a document the approved content cites is kept (§7.4.13 step 27)")
			var entry map[string]any
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload FROM evidence_log
				WHERE chain_key = $1 AND entry_type = 'ArtifactSealed'`, e.tender).Scan(&entry))
			assert.Equal(t, *got.Artifact.SealedHash, entry["sealed_hash"])
			if tc.native {
				assert.Equal(t, fileHash, entry["embedded_file_hash"])
			} else {
				assert.NotContains(t, entry, "embedded_file_hash")
			}
			var raw string
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT (payload::jsonb -> 'data')::text FROM outbox_events
				WHERE ordering_key = $1 AND event_type = 'TenderDeliverableApproved'`, e.tender.String()).Scan(&raw))
			var event map[string]any
			require.NoError(t, json.Unmarshal([]byte(raw), &event))
			assert.Equal(t, e.tender.String(), event["tender_id"])
			assert.Equal(t, e.deliverable.String(), event["deliverable_id"])
			assert.Equal(t, e.artifact.String(), event["artifact_id"])
			assert.Equal(t, e.signer().UserID.String(), event["approver_id"])
			assert.Equal(t, *got.Artifact.SealedHash, event["artifact_hash"])
			assert.NotEmpty(t, event["signature_hash"])
			assert.NotEmpty(t, event["section_ids"])
			assert.NotEmpty(t, event["mfa_verified_at"])
			assert.NotZero(t, event["chain_seq"])
			assert.NotContains(t, event, "package_id", "the Deliverable is in no Package")
		})
	}
}

func TestApproval_OutstandingReturnablesAreListedAndDoNotBlock(t *testing.T) {
	e := newApprovalEnv(t)
	e.deps.Roles = offerRole{}
	e.deps.Returnables = returnables{fields: []documents.KeyField{{Key: "bid_bond", Group: documents.ReturnablesGroup, Outcome: documents.OutcomeFound}}}
	e.svc = svcseal.NewArtifactService(e.deps)
	noApprovalLimits(t, e.id.TenantID)

	got, _, err := e.approve(e.signer(), "returnables")

	require.NoError(t, err)
	assert.Equal(t, sealing.ArtifactSealed, got.Artifact.State)
	require.Len(t, got.Checks.OutstandingReturnables, 1)
	assert.Equal(t, "bid_bond", got.Checks.OutstandingReturnables[0].Key)
}

func TestApproval_RenderedHashThatDiffersFromTheLiveArtifact_Answers409(t *testing.T) {
	e := newApprovalEnv(t)

	_, _, err := e.svc.Approve(e.ctx, e.signer(), &write.Key{Value: "hash", Fingerprint: "hash"}, e.tender, e.deliverable,
		svcseal.ApproveInput{ArtifactID: e.artifact, RenderedHash: "another-hash"})

	assert.Equal(t, "ARTIFACT_NOT_CURRENT", codeName(t, err))
	sealingAssertNothingSealed(t, e, "rendered")
}

func TestApproval_RenderedObjectMissing_Returns404(t *testing.T) {
	cases := []struct {
		name   string
		native bool
	}{
		{"a rendered PDF", false},
		{"a native file", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newApprovalEnv(t)
			if tc.native {
				useNativeFile(t, e)
			}
			live, err := e.deps.Store.Rendered(e.ctx, e.id.TenantID, e.deliverable)
			require.NoError(t, err)
			require.NoError(t, e.objects.Delete(e.ctx, live.RenderedObjectKey, ""))

			_, _, err = e.approve(e.signer(), "missing")
			assert.Equal(t, "ARTIFACT_NOT_FOUND", codeName(t, err))
			sealingAssertNothingSealed(t, e, "rendered")
			assert.Zero(t, e.sealed.puts)
		})
	}
}

func TestApproval_RenderedBytesChanged_Returns409AndSealsNothing(t *testing.T) {
	cases := []struct {
		name   string
		native bool
		// replacement is what the object store now holds under the rendered object's key.
		replacement []byte
		code        string
	}{
		{"a rendered PDF", false, []byte("vault:v1:" + base64.StdEncoding.EncodeToString([]byte("%PDF tampered"))), "ARTIFACT_NOT_CURRENT"},
		// A native file is stored encrypted, so altered bytes fail its integrity check before any hash is compared.
		{"a native file", true, []byte("PK native file bytes, altered"), "INTERNAL_ERROR"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newApprovalEnv(t)
			if tc.native {
				useNativeFile(t, e)
			}
			live, err := e.deps.Store.Rendered(e.ctx, e.id.TenantID, e.deliverable)
			require.NoError(t, err)
			e.objects.put(live.RenderedObjectKey, tc.replacement)

			_, _, err = e.approve(e.signer(), "tampered")
			assert.Equal(t, tc.code, codeName(t, err))
			sealingAssertNothingSealed(t, e, "rendered")
			assert.Zero(t, e.sealed.puts, "nothing is stored under object lock")
			assert.NotContains(t, e.engine.completed, e.approveStep().ID, "the step is not completed")
		})
	}
}

func TestApproval_EnvelopeEncryptionFails_Returns503(t *testing.T) {
	cases := []struct {
		name   string
		native bool
	}{
		{"a rendered PDF", false},
		{"a native file", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newApprovalEnv(t)
			if tc.native {
				useNativeFile(t, e)
			}
			e.deps.RecordKeys = closedKeys{e.keys}
			e.svc = svcseal.NewArtifactService(e.deps)

			_, _, err := e.approve(e.signer(), "encrypt")
			assert.Equal(t, "ENCRYPTION_UNAVAILABLE", codeName(t, err))
			sealingAssertNothingSealed(t, e, "rendered")
			assert.Zero(t, e.sealed.puts)
		})
	}
}

func TestApproval_ReplayOfAStoredConflictAfterLosingAccess_Answers404TenderNotFound(t *testing.T) {
	e := newApprovalEnv(t)
	denied := &sealingRenderAccess{TenderAccess: e.deps.Tenders}
	e.deps.Tenders = denied
	e.svc = svcseal.NewArtifactService(e.deps)
	step := *e.approveStep()
	e.engine.completed = map[uuid.UUID]uuid.UUID{step.ID: uuid.New()}
	e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineInvalidState, Code: "INVALID_TASK_STATE"}
	_, _, err := e.approve(e.signer(), "stored-conflict")
	require.Equal(t, "STEP_ALREADY_COMPLETED", codeName(t, err), "the first call stores a conflict")

	denied.lost.Store(true)
	_, _, err = e.approve(e.signer(), "stored-conflict")
	assert.Equal(t, "TENDER_NOT_FOUND", codeName(t, err), "a caller who lost access learns no artifact id from the stored answer (§10.3 rule 8)")
}

// sealingOpenStepsFailing fails the read of the open tasks with the error a test sets.
type sealingOpenStepsFailing struct {
	portlc.WorkflowEngine
	err error
}

func (e sealingOpenStepsFailing) OpenSteps(context.Context, identity.Identity, *uuid.UUID, *uuid.UUID) ([]portlc.Step, error) {
	return nil, e.err
}

func TestApproval_EngineAnswer_MapsByTheTableOfTheEngineCalls(t *testing.T) {
	forbidden := &portlc.EngineError{Kind: portlc.EngineForbidden, Code: "FORBIDDEN"}
	unmapped := &portlc.EngineError{Kind: portlc.EngineUnmapped, Code: "SOMETHING_NEW"}
	replay := &portlc.EngineError{Kind: portlc.EngineRefused, Code: "IDEMPOTENCY_KEY_REPLAY"}
	moved := func(code string) *portlc.EngineError {
		return &portlc.EngineError{Kind: portlc.EngineRefused, Code: code}
	}
	tests := []struct {
		name string
		call string
		err  *portlc.EngineError
		code string
	}{
		{"a completion refused as forbidden", "complete", forbidden, "INTERNAL_ERROR"},
		{"a completion the table does not map", "complete", unmapped, "INTERNAL_ERROR"},
		{"a completion answered as a key replay", "complete", replay, "IDEMPOTENCY_KEY_IN_FLIGHT"},
		{"a completion on a task already claimed", "complete", moved("TASK_ALREADY_CLAIMED"), "STEP_ALREADY_COMPLETED"},
		{"a completion on a node already resolved", "complete", moved("NODE_ALREADY_RESOLVED"), "STEP_ALREADY_COMPLETED"},
		{"a completion on an instance already terminal", "complete", moved("INSTANCE_ALREADY_TERMINAL"), "STEP_ALREADY_COMPLETED"},
		{"a read-back refused as forbidden", "task", forbidden, "INTERNAL_ERROR"},
		{"a read-back the table does not map", "task", unmapped, "INTERNAL_ERROR"},
		{"an open-step read refused as forbidden", "steps", forbidden, "INTERNAL_ERROR"},
		{"an open-step read the table does not map", "steps", unmapped, "INTERNAL_ERROR"},
		{"an open-step read answered as a key replay", "steps", replay, "IDEMPOTENCY_KEY_IN_FLIGHT"},
		{"an open-step read of a missing instance", "steps", moved("INSTANCE_NOT_FOUND"), "STEP_NOT_FOUND"},
		{"an open-step read of a missing task", "steps", moved("TASK_NOT_FOUND"), "STEP_NOT_FOUND"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newApprovalEnv(t)
			step := *e.approveStep()
			switch tt.call {
			case "complete":
				e.engine.completed = map[uuid.UUID]uuid.UUID{step.ID: uuid.New()}
				e.engine.completeErr = tt.err
			case "task":
				e.engine.taskErr = tt.err
			case "steps":
				e.deps.Engine = sealingOpenStepsFailing{WorkflowEngine: e.deps.Engine, err: tt.err}
				e.svc = svcseal.NewArtifactService(e.deps)
			}

			_, _, err := e.approve(e.signer(), "mapped")
			assert.Equal(t, tt.code, codeName(t, err), "§16.2.1 mapping table")
			assert.NotContains(t, outboxTypes(t, e.tender.String()), "TenderDeliverableApproved")
		})
	}
}

func TestApproval_EngineRefusalButCallerCompletedTask_Returns200(t *testing.T) {
	cases := []struct {
		name string
		err  *portlc.EngineError
	}{
		{"a record version conflict", &portlc.EngineError{Kind: portlc.EngineRefused, Code: "RECORD_VERSION_CONFLICT"}},
		{"not the assignee", &portlc.EngineError{Kind: portlc.EngineRefused, Code: "NOT_ASSIGNEE"}},
		{"an invalid task state", &portlc.EngineError{Kind: portlc.EngineInvalidState, Code: "INVALID_TASK_STATE"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newApprovalEnv(t)
			step := *e.approveStep()
			e.engine.completed = map[uuid.UUID]uuid.UUID{step.ID: e.signer().UserID}
			e.engine.completeErr = tc.err

			got, replayed, err := e.approve(e.signer(), "completed")
			require.NoError(t, err, "the read-back shows the caller's completion (§7.4.13 step 18)")
			assert.False(t, replayed)
			assert.Equal(t, sealing.ArtifactSealed, got.Artifact.State)
			assert.Equal(t, "sealed", artifactState(t, e.artifact))
			assert.Equal(t, "approved", sealingDeliverableState(t, e.deliverable))
			assert.Contains(t, entryTypes(t, e.tender), "ArtifactSealed")
			assert.NotContains(t, entryTypes(t, e.tender), "ApprovalAttemptUnattached")
			assert.Contains(t, outboxTypes(t, e.tender.String()), "TenderDeliverableApproved")
		})
	}
}

// plapRoles answers the Deliverable's role as the package list of a Stage-level procurement Stage, or another role.
type plapRoles struct{ role string }

func (r *plapRoles) DeliverableRole(_ context.Context, _, _, deliverableID uuid.UUID) (portauth.DeliverableRole, error) {
	return portauth.DeliverableRole{ID: deliverableID, StageType: "subcontractor_procurement", Role: r.role}, nil
}

// plapStarter records the package list plan and the start, and whether anything was sealed when the plan was read.
type plapStarter struct {
	sealed            *memSealed
	planned           int
	sealedAtPlan      int
	started           []any
	planErr, startErr error
}

func (s *plapStarter) PlanPackageStages(context.Context, identity.Identity, uuid.UUID) (any, error) {
	s.planned++
	s.sealedAtPlan = s.sealed.puts
	return "the plan", s.planErr
}

func (s *plapStarter) StartPackageStages(_ context.Context, _ identity.Identity, _ uuid.UUID, plan any) error {
	s.started = append(s.started, plan)
	return s.startErr
}

// plapWire makes the env's Deliverable answer the role and gives the service the recording starter.
func plapWire(e *approvalEnv, role string) (*plapRoles, *plapStarter) {
	roles, starter := &plapRoles{role: role}, &plapStarter{sealed: e.sealed}
	e.deps.Roles, e.deps.PackageStages = roles, starter
	e.svc = svcseal.NewArtifactService(e.deps)
	return roles, starter
}

func TestPackageListApprovalStartsThePackageWorkflows(t *testing.T) {
	e := newApprovalEnv(t)
	_, starter := plapWire(e, "package_list")

	_, _, err := e.approve(e.signer(), "plap-1")

	require.NoError(t, err)
	assert.Equal(t, 1, starter.planned)
	assert.Zero(t, starter.sealedAtPlan, "the reads run before anything is sealed (§7.4.13 step 9)")
	assert.Equal(t, []any{"the plan"}, starter.started, "the approval's transaction inserts the Stages (§7.4.13 step 32)")
	assert.Equal(t, "sealed", artifactState(t, e.artifact))
}

func TestPackageListApprovalWithAFailedReadSealsNothing(t *testing.T) {
	e := newApprovalEnv(t)
	_, starter := plapWire(e, "package_list")
	starter.planErr = errcode.New(errcode.AutomationPrincipalRevoked, "")

	_, _, err := e.approve(e.signer(), "plap-2")

	assert.Equal(t, "AUTOMATION_PRINCIPAL_REVOKED", codeName(t, err))
	assert.Empty(t, starter.started)
	assert.Zero(t, e.sealed.puts)
	sealingAssertNothingSealed(t, e, "rendered")
}

func TestPackageListApprovalRollsBackWhenTheStagesFail(t *testing.T) {
	e := newApprovalEnv(t)
	_, starter := plapWire(e, "package_list")
	starter.startErr = errcode.New(errcode.InternalError, "the Stage insert fails")

	_, _, err := e.approve(e.signer(), "plap-3")

	assert.Equal(t, "INTERNAL_ERROR", codeName(t, err))
	assert.Len(t, starter.started, 1)
	assert.Equal(t, "rendered", artifactState(t, e.artifact), "the approval and its Stages commit together (§7.4.13 step 34)")
	assert.NotContains(t, entryTypes(t, e.tender), "ArtifactSealed")
}

func TestApprovalOfAnotherDeliverableStartsNoPackageWorkflow(t *testing.T) {
	t.Run("another role", func(t *testing.T) {
		e := newApprovalEnv(t)
		_, starter := plapWire(e, "scope_notes")

		_, _, err := e.approve(e.signer(), "plap-4")

		require.NoError(t, err)
		assert.Zero(t, starter.planned)
		assert.Empty(t, starter.started)
	})
	t.Run("no starter, as in phase 1", func(t *testing.T) {
		e := newApprovalEnv(t)
		e.deps.Roles = &plapRoles{role: "package_list"}
		e.svc = svcseal.NewArtifactService(e.deps)

		_, _, err := e.approve(e.signer(), "plap-5")

		require.NoError(t, err, "a phase 1 approval seals the package list and touches no Package (§7.4.13 step 9)")
		assert.Equal(t, "sealed", artifactState(t, e.artifact))
	})
}
