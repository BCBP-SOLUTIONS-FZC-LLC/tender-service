//go:build integration

package postgres_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	domenvelope "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// subSealed is the artifact bucket of a test: every object written once, with what it was written with.
type subSealed struct {
	mu      sync.Mutex
	objects map[string][]byte
	meta    map[string]map[string]string
	retain  map[string]time.Time
}

func (s *subSealed) PutSealed(_ context.Context, key string, body []byte, retainUntil time.Time, metadata map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.objects[key]; ok {
		return port.ErrObjectExists
	}
	s.objects[key], s.meta[key], s.retain[key] = body, metadata, retainUntil
	return nil
}

func (s *subSealed) GetSealed(_ context.Context, key string) ([]byte, map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	body, ok := s.objects[key]
	if !ok {
		return nil, nil, port.ErrObjectMissing
	}
	return body, s.meta[key], nil
}

func (s *subSealed) HeadSealed(context.Context, string) (port.SealedInfo, error) {
	return port.SealedInfo{}, nil
}

// subDataKeys hands every record the same data key.
type subDataKeys struct{}

var subKey = bytes.Repeat([]byte{7}, 32)

func (subDataKeys) DataKey(context.Context, uuid.UUID, string, uuid.UUID) ([]byte, string, int, error) {
	return subKey, "wrapped-key", 2, nil
}

func (subDataKeys) UnwrapDataKey(context.Context, uuid.UUID, string, uuid.UUID, string) ([]byte, error) {
	return subKey, nil
}

func (subDataKeys) WrapDataKey(context.Context, uuid.UUID, string, uuid.UUID, []byte) (string, int, error) {
	return "wrapped-key", 2, nil
}

// subRoles gives each Deliverable the role a test names.
type subRoles map[uuid.UUID]string

func (r subRoles) DeliverableRole(_ context.Context, _, _, deliverable uuid.UUID) (portauth.DeliverableRole, error) {
	role, ok := r[deliverable]
	if !ok {
		return portauth.DeliverableRole{}, authoring.ErrNotFound
	}
	return portauth.DeliverableRole{Role: role}, nil
}

type subEnv struct {
	*registerEnv
	submissions *svcseal.Submissions
	lock        *lockHook
	sealed      *subSealed
	roles       subRoles
	artifact    uuid.UUID
	proof       uuid.UUID
	stamps      *decisionKeys
}

func newSubEnv(t *testing.T) *subEnv {
	t.Helper()
	return newSubEnvWith(t, nil)
}

// newSubEnvWith builds the service with every port of its dependencies wrapped by f, when f is set.
func newSubEnvWith(t *testing.T, f *faults) *subEnv {
	t.Helper()
	r := newRegisterEnv(t)
	pool := tenantPool(t, postgres.RoleApp)
	e := &subEnv{registerEnv: r, sealed: &subSealed{objects: map[string][]byte{}, meta: map[string]map[string]string{}, retain: map[string]time.Time{}},
		roles: subRoles{r.deliverable: sealing.RoleCompiledOffer}, stamps: &decisionKeys{}, lock: &lockHook{TenderAccess: svclc.NewGate(r.tenders)}}
	deps := svcseal.SubmissionDeps{
		Tx: postgres.NewTransactor(pool), Store: pgseal.NewStore(pool), Tenders: e.lock, Moves: r.tenders, Roles: e.roles,
		Authoring: r.svc, Keys: r.keys, Cited: pgdoc.NewStore(pool), Addenda: pgdoc.NewStore(pool), Sealer: svcseal.NewSealer(e.stamps, decisionStamps{}), KeyService: subDataKeys{},
		Sealed: e.sealed, Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(), Writes: r.writes, LockYears: 10, Lease: 10 * time.Second,
	}
	if f != nil {
		faultDeps(t, f, &deps)
		deps.Writes = write.NewRunner(deps.Tx, wrapped[port.IdempotencyStore](t, f, "Idem", mocks.NewMockIdempotencyStore, pgidem.NewStore()))
	}
	e.submissions = svcseal.NewSubmissions(deps)
	// The bodies take sent_at from the host clock, so received_at comes from it too (one clock).
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET received_at = $2 WHERE id = $1`, e.tender, time.Now().Add(-time.Hour))
	require.NoError(t, err)
	e.artifact = e.sealedArtifact(t, r.deliverable)
	e.proof = e.document(t, sealing.RoleProofOfDelivery)
	return e
}

func (e *subEnv) sealedArtifact(t *testing.T, deliverable uuid.UUID) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO artifact (id, tenant_id, deliverable_id, rendering_template, source_versions,
		rendered_object_key, rendered_hash) VALUES ($1, $2, $3, 'builtin:plain', '[]', 'r', 'rh')`, id, e.id.TenantID, deliverable)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE artifact SET state = 'sealed', sealed_object_key = 's', sealed_hash = 'sealed-artifact-hash',
		approver_subject_id = $2, auth_time = now(), sealing_key_version = 1, sealed_at = now() WHERE id = $1`, id, uuid.New())
	require.NoError(t, err)
	return id
}

func (e *subEnv) document(t *testing.T, role string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO document_version (id, tenant_id, tender_id, document_id, version_no, object_key,
		content_hash, size_bytes, media_type, received_at, document_role, role_source, role_confidence)
		VALUES ($1, $2, $3, $4, 1, 'k', $5, 4, 'application/pdf', now(), $6, 'claim', 0)`, id, e.id.TenantID, e.tender, uuid.New(), "hash-"+id.String(), role)
	require.NoError(t, err)
	return id
}

func (e *subEnv) activate(t *testing.T) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = 'active' WHERE id = $1`, e.tender)
	require.NoError(t, err)
}

func (e *subEnv) offer() sealing.SubmissionBody {
	return sealing.SubmissionBody{Kind: sealing.SubmissionMainOffer, Channel: "portal", SentAt: time.Now().UTC(), ProofDocumentVersion: &e.proof,
		ArtifactIDs: []uuid.UUID{e.artifact}, ExternalInputs: []sealing.ExternalInput{{Name: "Price book", Hash: hex.EncodeToString(make([]byte, 32))}}}
}

func (e *subEnv) record(key string, b sealing.SubmissionBody) (sealing.Submission, bool, error) {
	return e.submissions.Record(e.ctx, e.id, &write.Key{Value: key, Fingerprint: key}, e.tender, b)
}

func (e *subEnv) correct(key string, of uuid.UUID, in svcseal.CorrectionInput) (sealing.Submission, bool, error) {
	return e.submissions.Correct(e.ctx, e.id, &write.Key{Value: key, Fingerprint: key}, e.tender, of, in)
}

// open reads a stored record back with the data key the metadata wraps.
func (e *subEnv) open(t *testing.T, r sealing.Submission) map[string]any {
	t.Helper()
	raw, meta, err := e.sealed.GetSealed(context.Background(), r.SealedObjectKey)
	require.NoError(t, err)
	assert.Equal(t, "wrapped-key", meta["wrapped-data-key"])
	assert.Equal(t, e.tender.String(), meta["tender-id"], "the object names its Tender (§7.4.15 step 14)")
	stored := sha256.Sum256(raw)
	assert.Equal(t, hex.EncodeToString(stored[:]), meta["stored-hash"], "the object carries the hash of its stored bytes")
	plain, err := io.ReadAll(domenvelope.NewDecryptReader(subKey, bytes.NewReader(raw)))
	require.NoError(t, err)
	sum := sha256.Sum256(plain)
	assert.Equal(t, hex.EncodeToString(sum[:]), r.SealedHash, "the hash is that of the unencrypted record (TS-Q60)")
	var obj struct {
		Record       map[string]any `json:"record"`
		RecordSHA256 string         `json:"record_sha256"`
		Signature    []byte         `json:"signature"`
	}
	require.NoError(t, json.Unmarshal(plain, &obj))
	assert.Equal(t, []byte("signature"), obj.Signature)
	assert.Len(t, obj.RecordSHA256, 64)
	return obj.Record
}

func stageStateOf(t *testing.T, tender uuid.UUID, stageType string) string {
	t.Helper()
	var s string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM stage WHERE tender_id = $1 AND stage_type = $2`, tender, stageType).Scan(&s))
	return s
}

func TestRecordMainOffer(t *testing.T) {
	e := newSubEnv(t)
	gap := e.insertGap(t, authoring.GapKeyInformationField, "bid_bond")
	item := e.question(t, "q1", "Which rate applies?")

	_, _, err := e.record("assessing", e.offer())
	assert.Equal(t, "SUBMISSION_NOT_ALLOWED_IN_STATE", codeName(t, err), "a main offer needs an Active Tender (§7.4.15 step 3)")
	e.activate(t)

	revised := e.offer()
	revised.Kind = sealing.SubmissionRevisedOffer
	_, _, err = e.record("revised", revised)
	assert.Equal(t, "SUBMISSION_NOT_ALLOWED_IN_STATE", codeName(t, err), "a revised offer is phase 2")
	vendor := e.offer()
	vendor.Kind = sealing.SubmissionVendorPackage
	_, _, err = e.record("vendor", vendor)
	assert.Equal(t, "SUBMISSION_REFERENCE_INVALID", codeName(t, err), "no Package exists in phase 1")

	noProof := e.offer()
	noProof.ProofDocumentVersion = nil
	_, _, err = e.record("no-proof", noProof)
	assert.Equal(t, "PROOF_OF_DELIVERY_REQUIRED", codeName(t, err), "§7.4.15 step 5")
	wrongRole := e.offer()
	other := e.document(t, "unknown")
	wrongRole.ProofDocumentVersion = &other
	_, _, err = e.record("wrong-role", wrongRole)
	assert.Equal(t, "SUBMISSION_REFERENCE_INVALID", codeName(t, err), "the proof carries the proof of delivery role")
	unknown := e.offer()
	missing := uuid.New()
	unknown.ArtifactIDs = []uuid.UUID{missing}
	_, _, err = e.record("unknown-artifact", unknown)
	assert.Equal(t, "SUBMISSION_REFERENCE_INVALID", codeName(t, err), "§7.4.15 step 8")
	notOffer := e.offer()
	notOffer.ArtifactIDs = nil
	_, _, err = e.record("no-offer", notOffer)
	assert.Equal(t, "OFFER_NOT_APPROVED", codeName(t, err), "a main offer includes a sealed artifact of the compiled offer (step 6)")
	late := e.offer()
	late.SentAt = time.Now().Add(time.Hour)
	_, _, err = e.record("late", late)
	assert.Equal(t, "VALIDATION_FAILED", codeName(t, err), "§7.4.15 step 4")
	enveloped := e.offer()
	technical := sealing.EnvelopeTechnical
	group := uuid.New()
	enveloped.Envelope, enveloped.GroupID = &technical, &group
	_, _, err = e.record("enveloped", enveloped)
	assert.Equal(t, "ENVELOPE_INVALID", codeName(t, err), "a single-envelope Tender takes no envelope (step 11)")
	invited := e.offer()
	invited.InvitationIDs = []uuid.UUID{uuid.New()}
	_, _, err = e.record("invited", invited)
	assert.Equal(t, "SUBMISSION_REFERENCE_INVALID", codeName(t, err))
	packaged := e.offer()
	packaged.SubmissionPackageID = &missing
	_, _, err = e.record("packaged", packaged)
	assert.Equal(t, "SUBMISSION_REFERENCE_INVALID", codeName(t, err), "Client Packaging is phase 2")
	assert.Empty(t, e.sealed.objects, "a refused record stores nothing")

	got, replayed, err := e.record("offer", e.offer())
	require.NoError(t, err)
	assert.False(t, replayed)
	assert.Equal(t, sealing.SubmissionMainOffer, got.Kind)
	assert.Equal(t, []uuid.UUID{e.artifact}, got.IncludedArtifactIDs)
	assert.Equal(t, "submitted", tenderState(t, e.tender), "a main offer moves the Tender to Submitted (§7.4.15 step 16)")
	assert.Equal(t, "submitted", stageStateOf(t, e.tender, "bid_preparation"))
	assert.Equal(t, 1, e.stamps.signs)
	require.Len(t, e.sealed.objects, 1)
	assert.WithinDuration(t, got.SentAt.UTC().AddDate(10, 0, 0), e.sealed.retain[got.SealedObjectKey], time.Second, "locked until ARTIFACT_LOCK_YEARS after sent_at")
	rec := e.open(t, got)
	assert.Equal(t, "main_offer", rec["kind"])
	assert.Equal(t, e.id.UserID.String(), rec["issuer_id"])
	assert.Len(t, rec["open_gaps"], 1, "the open gaps are in the sealed record (step 13)")
	assert.Equal(t, gap.ID.String(), rec["open_gaps"].([]any)[0].(map[string]any)["gap_id"])
	assert.Len(t, rec["unresolved_register_items"], 1)
	assert.Equal(t, item.ID.String(), rec["unresolved_register_items"].([]any)[0].(map[string]any)["item_id"])
	assert.Equal(t, "sealed-artifact-hash", rec["artifacts"].([]any)[0].(map[string]any)["sealed_hash"])
	assert.Contains(t, rec["proof_of_delivery"], "content_hash")
	assert.Subset(t, outboxTypes(t, e.tender.String()), []string{"TenderSubmissionIssued", "TenderSubmitted"})
	types := entryTypes(t, e.tender)
	assert.Contains(t, types, "SubmissionRecorded")
	var cited bool
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT cited FROM document_version WHERE id = $1`, e.proof).Scan(&cited))
	assert.True(t, cited, "the proof is cited (step 20)")

	again, replayed, err := e.record("offer", e.offer())
	require.NoError(t, err)
	assert.True(t, replayed, "a repeated key answers the first record")
	assert.Equal(t, got.ID, again.ID)
	assert.Len(t, e.sealed.objects, 1)

	_, _, err = e.record("second", e.offer())
	assert.Equal(t, "SUBMISSION_NOT_ALLOWED_IN_STATE", codeName(t, err), "a Submitted Tender takes no main offer")
}

func TestRecordMainOfferOfATwoEnvelopeTender(t *testing.T) {
	e := newSubEnv(t)
	e.activate(t)
	insertKey(t, e.id.TenantID, e.tender, 1, documents.KeyInformation{Fields: []documents.KeyField{{
		Key: sealing.FieldEnvelopes, Group: "submission", Outcome: documents.OutcomeFound, Provenance: documents.ProvenanceDocument,
		Verification: documents.Unverified, Extracts: []documents.Extract{}, Interpretation: map[string]any{"value": "two"}}}})
	group := uuid.New()
	technical, commercial := sealing.EnvelopeTechnical, sealing.EnvelopeCommercial
	envelopeOf := func(name string) sealing.SubmissionBody {
		b := e.offer()
		b.Envelope, b.GroupID = &name, &group
		return b
	}

	_, _, err := e.record("plain", e.offer())
	assert.Equal(t, "ENVELOPE_INVALID", codeName(t, err), "a two-envelope Tender takes main offers with an envelope")
	half := e.offer()
	half.Envelope = &technical
	_, _, err = e.record("half", half)
	assert.Equal(t, "ENVELOPE_INVALID", codeName(t, err), "the envelope and the group are both present or both absent")

	first, _, err := e.record("technical", envelopeOf(technical))
	require.NoError(t, err)
	assert.Equal(t, "active", tenderState(t, e.tender), "the first envelope moves nothing (§7.4.15 step 16)")
	assert.Equal(t, "in_progress", stageStateOf(t, e.tender, "bid_preparation"))
	_, _, err = e.record("technical-again", envelopeOf(technical))
	assert.Equal(t, "ENVELOPE_INVALID", codeName(t, err), "each envelope appears once per group")
	second, _, err := e.record("commercial", envelopeOf(commercial))
	require.NoError(t, err)
	assert.Equal(t, "submitted", tenderState(t, e.tender), "the second envelope moves the Tender")
	assert.Equal(t, "submitted", stageStateOf(t, e.tender, "bid_preparation"))
	assert.Equal(t, group, *second.GroupID)
	assert.Equal(t, 1, countOf(outboxTypes(t, e.tender.String()), "TenderSubmitted"), "the pair announces the move once")
	assert.NotEqual(t, first.ID, second.ID)
}

func countOf(list []string, s string) int {
	n := 0
	for _, v := range list {
		if v == s {
			n++
		}
	}
	return n
}

func TestRecordOtherKinds(t *testing.T) {
	e := newSubEnv(t)
	eoi := insertStage(t, e.id.TenantID, e.tender, "expression_of_interest", false)
	prequal := insertStage(t, e.id.TenantID, e.tender, "prequalification", false)
	record := func(key string, kind sealing.SubmissionKind) sealing.SubmissionBody {
		return sealing.SubmissionBody{Kind: kind, Channel: "email", SentAt: time.Now().UTC()}
	}

	_, _, err := e.record("eoi", record("eoi", sealing.SubmissionEOI))
	require.NoError(t, err)
	assert.Equal(t, "responded", respStageState(t, eoi), "an expression of interest moves its Stage to responded (§7.4.15 step 17)")
	assert.Equal(t, "assessing", tenderState(t, e.tender))
	_, _, err = e.record("prequal", record("prequal", sealing.SubmissionPrequal))
	require.NoError(t, err)
	assert.Equal(t, "submitted", respStageState(t, prequal))
	letter, _, err := e.record("letter", record("letter", sealing.SubmissionClientLetter))
	require.NoError(t, err)
	assert.Equal(t, "assessing", tenderState(t, e.tender), "a client letter moves nothing")
	assert.Nil(t, letter.SubmissionPackageID)

	issued := e.question(t, "q-issued", "Which rate applies?")
	body := record("clarification", sealing.SubmissionClarification)
	body.RegisterItemIDs = []uuid.UUID{issued.ID}
	got, _, err := e.record("clarification", body)
	require.NoError(t, err)
	var by uuid.UUID
	var state string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text, issued_in_submission_id FROM clarification_item WHERE id = $1`, issued.ID).Scan(&state, &by))
	assert.Equal(t, "issued", state, "a clarification issues the Drafted items it names (step 18)")
	assert.Equal(t, got.ID, by)
	assert.Contains(t, outboxTypes(t, e.tender.String()), "TenderClarificationIssued")
	rec := e.open(t, got)
	assert.Equal(t, []any{issued.ID.String()}, rec["register_items"])

	again := record("again", sealing.SubmissionClarification)
	again.RegisterItemIDs = []uuid.UUID{issued.ID}
	_, _, err = e.record("clarification-2", again)
	assert.Equal(t, "SUBMISSION_REFERENCE_INVALID", codeName(t, err), "an issued item is not Drafted (step 12)")
	none := record("none", sealing.SubmissionClarification)
	_, _, err = e.record("clarification-3", none)
	assert.Equal(t, "SUBMISSION_REFERENCE_INVALID", codeName(t, err))
	missing := record("missing", sealing.SubmissionClarification)
	missing.RegisterItemIDs = []uuid.UUID{uuid.New()}
	_, _, err = e.record("clarification-4", missing)
	assert.Equal(t, "SUBMISSION_REFERENCE_INVALID", codeName(t, err))
	named := record("named", sealing.SubmissionEOI)
	named.RegisterItemIDs = []uuid.UUID{issued.ID}
	_, _, err = e.record("eoi-items", named)
	assert.Equal(t, "SUBMISSION_REFERENCE_INVALID", codeName(t, err), "only a clarification names items")

	_, _, err = e.record("eoi-again", record("eoi-again", sealing.SubmissionEOI))
	require.NoError(t, err, "a second expression of interest finds no live Stage to move and moves nothing")

	bad := e.id
	bad.Roles = []string{"tender_member"}
	_, _, err = e.submissions.Record(e.ctx, bad, &write.Key{Value: "role", Fingerprint: "role"}, e.tender, record("role", sealing.SubmissionEOI))
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err))

	closeTender(t, e.tender)
	_, _, err = e.record("closed-eoi", record("closed-eoi", sealing.SubmissionEOI))
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err), "§7.4.15 step 3")
	_, _, err = e.record("closed-letter", record("closed-letter", sealing.SubmissionClientLetter))
	require.NoError(t, err, "a client letter is recorded in any state but Received")
}

func TestCorrectSubmission(t *testing.T) {
	e := newSubEnv(t)
	e.activate(t)
	first, _, err := e.record("offer", e.offer())
	require.NoError(t, err)
	before := len(outboxTypes(t, e.tender.String()))

	fixed := e.offer()
	fixed.Channel = "email"
	fixed.ExternalInputs = nil
	got, _, err := e.correct("fix", first.ID, svcseal.CorrectionInput{SubmissionBody: fixed})
	require.NoError(t, err)
	assert.Equal(t, first.ID, *got.CorrectsID)
	assert.Equal(t, "email", got.Channel)
	assert.Equal(t, sealing.SubmissionMainOffer, got.Kind, "a correction takes the kind of the record it corrects (§7.4.16 step 3)")
	assert.Equal(t, "submitted", tenderState(t, e.tender), "a correction moves no state (step 9)")
	assert.Len(t, outboxTypes(t, e.tender.String()), before, "and enqueues no event")
	rec := e.open(t, got)
	assert.Equal(t, first.ID.String(), rec["corrects_submission_id"])
	assert.Empty(t, rec["external_inputs"], "the correction restates the external inputs in full")
	types := entryTypes(t, e.tender)
	assert.Equal(t, "SubmissionCorrected", types[len(types)-1])
	old, err := e.submissions.Get(e.ctx, e.id, e.tender, first.ID)
	require.NoError(t, err)
	assert.True(t, old.Corrected, "the corrected record stays stored and shows as corrected (step 10)")

	_, _, err = e.correct("fix-2", first.ID, svcseal.CorrectionInput{SubmissionBody: fixed})
	assert.Equal(t, "SUBMISSION_ALREADY_CORRECTED", codeName(t, err), "§7.4.16 step 2")
	letter := sealing.SubmissionClientLetter
	_, _, err = e.correct("fix-3", got.ID, svcseal.CorrectionInput{SubmissionBody: fixed, SameKind: &letter})
	assert.Equal(t, "CORRECTION_MISMATCH", codeName(t, err), "a body cannot change the kind (step 3)")
	revises := uuid.New()
	changed := fixed
	changed.RevisesID = &revises
	_, _, err = e.correct("fix-4", got.ID, svcseal.CorrectionInput{SubmissionBody: changed})
	assert.Equal(t, "CORRECTION_MISMATCH", codeName(t, err))
	noProof := fixed
	noProof.ProofDocumentVersion = nil
	_, _, err = e.correct("fix-5", got.ID, svcseal.CorrectionInput{SubmissionBody: noProof})
	assert.Equal(t, "PROOF_OF_DELIVERY_REQUIRED", codeName(t, err), "step 5")
	bogus := fixed
	bogus.ArtifactIDs = []uuid.UUID{uuid.New()}
	_, _, err = e.correct("fix-6", got.ID, svcseal.CorrectionInput{SubmissionBody: bogus})
	assert.Equal(t, "SUBMISSION_REFERENCE_INVALID", codeName(t, err))
	_, _, err = e.correct("fix-7", uuid.New(), svcseal.CorrectionInput{SubmissionBody: fixed})
	assert.Equal(t, "SUBMISSION_NOT_FOUND", codeName(t, err))

	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET state = 'lost' WHERE id = $1`, e.tender)
	require.NoError(t, err)
	third, _, err := e.correct("fix-8", got.ID, svcseal.CorrectionInput{SubmissionBody: fixed})
	require.NoError(t, err, "a correction runs on a closed Tender, with no state check")
	assert.Equal(t, got.ID, *third.CorrectsID)
}

func TestListAndGetSubmissions(t *testing.T) {
	e := newSubEnv(t)
	sent := time.Now().UTC().Truncate(time.Second)
	body := func(kind sealing.SubmissionKind, at time.Time) sealing.SubmissionBody {
		return sealing.SubmissionBody{Kind: kind, Channel: "portal", SentAt: at}
	}
	first, _, err := e.record("one", body(sealing.SubmissionEOI, sent.Add(time.Minute)))
	require.NoError(t, err)
	fixed, _, err := e.correct("two", first.ID, svcseal.CorrectionInput{SubmissionBody: body(sealing.SubmissionEOI, sent.Add(2*time.Minute))})
	require.NoError(t, err)
	letter, _, err := e.record("three", body(sealing.SubmissionClientLetter, sent.Add(3*time.Minute)))
	require.NoError(t, err)

	page, more, err := e.submissions.List(e.ctx, e.id, e.tender, sealing.SubmissionFilter{Limit: 10})
	require.NoError(t, err)
	assert.False(t, more)
	require.Len(t, page, 2, "the corrected record is hidden")
	assert.Equal(t, []uuid.UUID{letter.ID, fixed.ID}, []uuid.UUID{page[0].ID, page[1].ID}, "newest sent first")

	all, _, err := e.submissions.List(e.ctx, e.id, e.tender, sealing.SubmissionFilter{Limit: 10, IncludeCorrected: true})
	require.NoError(t, err)
	require.Len(t, all, 3)
	assert.True(t, all[2].Corrected)
	kind := sealing.SubmissionClientLetter
	byKind, _, err := e.submissions.List(e.ctx, e.id, e.tender, sealing.SubmissionFilter{Limit: 10, IncludeCorrected: true, Kind: &kind})
	require.NoError(t, err)
	assert.Len(t, byKind, 1)
	paged, more, err := e.submissions.List(e.ctx, e.id, e.tender, sealing.SubmissionFilter{Limit: 1, IncludeCorrected: true})
	require.NoError(t, err)
	assert.True(t, more)
	next, _, err := e.submissions.List(e.ctx, e.id, e.tender, sealing.SubmissionFilter{Limit: 5, IncludeCorrected: true, After: &paged[0]})
	require.NoError(t, err)
	assert.Len(t, next, 2)

	got, err := e.submissions.Get(e.ctx, e.id, e.tender, first.ID)
	require.NoError(t, err)
	assert.Equal(t, first.SealedHash, got.SealedHash)
	assert.Len(t, got.SealedHash, 64)
	_, err = e.submissions.Get(e.ctx, e.id, e.tender, uuid.New())
	assert.Equal(t, "SUBMISSION_NOT_FOUND", codeName(t, err))
	elsewhere := newSubEnv(t)
	_, err = elsewhere.submissions.Get(elsewhere.ctx, elsewhere.id, elsewhere.tender, first.ID)
	assert.Equal(t, "SUBMISSION_NOT_FOUND", codeName(t, err), "another tenant's record is not found")
}

// addendumMark reads the acknowledgement of a document version: the mark and whether a person and a time are set.
func addendumMark(t *testing.T, version uuid.UUID) (mark *string, by *uuid.UUID, at *time.Time) {
	t.Helper()
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT addendum_acknowledged_mark, addendum_acknowledged_by, addendum_acknowledged_at
		FROM document_version WHERE id = $1`, version).Scan(&mark, &by, &at))
	return mark, by, at
}

func TestClientLetterMarksTheAddendumItNames(t *testing.T) {
	e := newSubEnv(t)
	addendum, second := e.document(t, documents.RoleAddendum), e.document(t, documents.RoleAddendum)
	other := e.document(t, "unknown")
	letter := func(key string, about uuid.UUID) sealing.SubmissionBody {
		return sealing.SubmissionBody{Kind: sealing.SubmissionClientLetter, Channel: "email", SentAt: time.Now().UTC(), AboutDocumentVersion: &about}
	}
	marked := func() int { return countOf(entryTypes(t, e.tender), documents.EntryReturnableMark) }

	first, _, err := e.record("letter-1", letter("letter-1", addendum))
	require.NoError(t, err)
	mark, by, at := addendumMark(t, addendum)
	require.NotNil(t, mark)
	assert.Equal(t, documents.ReturnableSupplied, *mark, "a client letter marks the addendum's returnable supplied (§7.4.15 step 20)")
	require.NotNil(t, by)
	assert.Equal(t, e.id.UserID, *by)
	assert.NotNil(t, at)
	assert.Equal(t, 1, marked(), "the mark has its evidence entry")
	var field, status string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload ->> 'field_key', payload ->> 'status' FROM evidence_log
		WHERE chain_key = $1 AND entry_type = 'ReturnableMarked'`, e.tender).Scan(&field, &status))
	assert.Equal(t, documents.AddendumKey(addendum), field)
	assert.Equal(t, "supplied", status)
	untouched, _, _ := addendumMark(t, second)
	assert.Nil(t, untouched, "only the named addendum is marked")

	_, _, err = e.record("letter-2", letter("letter-2", addendum))
	require.NoError(t, err)
	assert.Equal(t, 1, marked(), "a version already supplied changes nothing and has no second entry")
	_, _, err = e.record("letter-3", letter("letter-3", other))
	require.NoError(t, err)
	assert.Equal(t, 1, marked(), "a document that is no addendum is marked nothing")
	none, _, _ := addendumMark(t, other)
	assert.Nil(t, none)

	_, err = admin(t).Exec(context.Background(), `UPDATE document_version SET addendum_acknowledged_mark = 'not_applicable' WHERE id = $1`, addendum)
	require.NoError(t, err)
	_, _, err = e.correct("fix", first.ID, svcseal.CorrectionInput{SubmissionBody: letter("fix", second)})
	require.NoError(t, err)
	got, _, _ := addendumMark(t, second)
	require.NotNil(t, got)
	assert.Equal(t, documents.ReturnableSupplied, *got, "a correction that names another addendum marks it")
	assert.Equal(t, 2, marked())
	_, _, err = e.record("letter-4", letter("letter-4", addendum))
	require.NoError(t, err)
	again, _, _ := addendumMark(t, addendum)
	assert.Equal(t, documents.ReturnableSupplied, *again, "a letter moves a version marked not applicable to supplied")
	assert.Equal(t, 3, marked())
}

func TestSealedRecordCarriesTheSentTimeTheRowKeeps(t *testing.T) {
	e := newSubEnv(t)
	sent := time.Now().UTC().Add(time.Minute).Truncate(time.Second).Add(123456789 * time.Nanosecond)
	rec, _, err := e.record("micro", sealing.SubmissionBody{Kind: sealing.SubmissionClientLetter, Channel: "email", SentAt: sent})
	require.NoError(t, err)

	row, err := e.submissions.Get(e.ctx, e.id, e.tender, rec.ID)
	require.NoError(t, err)
	assert.Equal(t, row.SentAt.UTC().Format(time.RFC3339Nano), e.open(t, rec)["sent_at"], "the sealed record and the row agree on sent_at (§7.4.15 step 14)")
}

func TestSubmissionContentDecryptsTheSealedRecord(t *testing.T) {
	e := newSubEnv(t)
	letter, _, err := e.record("content", sealing.SubmissionBody{Kind: sealing.SubmissionClientLetter, Channel: "email", SentAt: time.Now().UTC()})
	require.NoError(t, err)

	out, err := e.submissions.Content(e.ctx, e.id, e.tender, letter.ID)
	require.NoError(t, err)
	defer func() { _ = out.Body.Close() }()
	assert.Equal(t, "application/json", out.MediaType)
	assert.Equal(t, letter.ID.String()+".json", out.Name)
	plain, err := io.ReadAll(out.Body)
	require.NoError(t, err)
	sum := sha256.Sum256(plain)
	assert.Equal(t, letter.SealedHash, hex.EncodeToString(sum[:]), "the stream is the unencrypted record whose hash the record carries (§7.4.23 step 5)")
	var obj struct {
		Record map[string]any `json:"record"`
	}
	require.NoError(t, json.Unmarshal(plain, &obj))
	assert.Equal(t, letter.ID.String(), obj.Record["submission_id"])

	_, err = e.submissions.Content(e.ctx, e.id, e.tender, uuid.New())
	assert.Equal(t, "SUBMISSION_NOT_FOUND", codeName(t, err))
	_, err = e.submissions.Content(e.ctx, e.id, uuid.New(), letter.ID)
	assert.Error(t, err, "a record is read through its own Tender")
	elsewhere := newSubEnv(t)
	_, err = elsewhere.submissions.Content(elsewhere.ctx, elsewhere.id, elsewhere.tender, letter.ID)
	assert.Equal(t, "SUBMISSION_NOT_FOUND", codeName(t, err), "another tenant's record is not found")

	e.sealed.mu.Lock()
	delete(e.sealed.objects, letter.SealedObjectKey)
	e.sealed.mu.Unlock()
	_, err = e.submissions.Content(e.ctx, e.id, e.tender, letter.ID)
	assert.Equal(t, "SUBMISSION_NOT_FOUND", codeName(t, err), "a record whose object is gone has no content")
}

func TestRecordReusesTheObjectOfALostAttempt(t *testing.T) {
	e := newSubEnv(t)
	body := sealing.SubmissionBody{Kind: sealing.SubmissionClientLetter, Channel: "portal", SentAt: time.Now().UTC()}
	id := uuid.NewSHA1(e.id.TenantID, []byte("submission:lost"))
	key := "tenants/" + e.id.TenantID.String() + "/submissions/" + id.String() + "/record.json"
	stored := []byte("sealed by an attempt that lost its lease")
	plainSum := sha256.Sum256([]byte("the record before encryption"))
	plainHash := hex.EncodeToString(plainSum[:])
	require.NoError(t, e.sealed.PutSealed(context.Background(), key, stored, time.Now().AddDate(10, 0, 0),
		map[string]string{"key-version": "5", "sealed-at": "2026-12-04T09:00:00Z", "sealed-hash": plainHash}))

	got, _, err := e.record("lost", body)
	require.NoError(t, err)
	assert.Equal(t, id, got.ID, "the record id is the key's, so a repeat finds the object")
	assert.Equal(t, plainHash, got.SealedHash, "the stored object is reused with the plaintext hash its metadata carries (§7.4.15 step 14)")
	assert.Equal(t, 5, got.SealKeyVersion)
	assert.Len(t, e.sealed.objects, 1)
}

func TestSubmissionEventNamesTheWorkingDepartmentsAndTheIssuer(t *testing.T) {
	e := newSubEnv(t)
	_, _, err := e.record("eoi", sealing.SubmissionBody{Kind: sealing.SubmissionEOI, Channel: "portal", SentAt: time.Now().UTC()})
	require.NoError(t, err)

	rows, err := admin(t).Query(context.Background(), `SELECT DISTINCT unnest(owning_department_id || contributing_department_ids) FROM deliverable
		WHERE tender_id = $1 AND state <> 'abandoned'`, e.tender)
	require.NoError(t, err)
	want := []map[string]string{{"kind": "user", "id": e.id.UserID.String()}}
	for rows.Next() {
		var d uuid.UUID
		require.NoError(t, rows.Scan(&d))
		want = append(want, map[string]string{"kind": "department", "id": d.String()})
	}
	rows.Close()
	require.NoError(t, rows.Err())
	assert.Greater(t, len(want), 1, "the Tender has working departments")
	assert.ElementsMatch(t, want, eventRecipients(t, e.tender, "TenderSubmissionIssued"), "§6.2.4.3")
}

// lateAttempt is a write the test starts, the change that lands after its checks and before its Tender lock, and what
// undoes the change.
type lateAttempt struct {
	record func(key string) (sealing.Submission, bool, error)
	late   func()
	undo   func()
}

func TestSubmissionRefusedUnderTheTenderLockReleasesItsKey(t *testing.T) {
	setState := func(t *testing.T, e *subEnv, state string) {
		_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = $2::tender_state WHERE id = $1`, e.tender, state)
		require.NoError(t, err)
	}
	offerWhileStateMoves := func(state string, restore bool) func(t *testing.T, e *subEnv) lateAttempt {
		return func(t *testing.T, e *subEnv) lateAttempt {
			e.activate(t)
			return lateAttempt{
				record: func(key string) (sealing.Submission, bool, error) { return e.record(key, e.offer()) },
				late:   func() { setState(t, e, state) },
				undo: func() {
					if restore {
						setState(t, e, "active")
					}
				},
			}
		}
	}
	tests := []struct {
		name    string
		arrange func(t *testing.T, e *subEnv) lateAttempt
		code    string
		// retryCode is what the retry answers when the cause stays; empty when the retry succeeds once the cause is undone.
		retryCode string
	}{
		{"a Tender closed after the object was stored", offerWhileStateMoves("withdrawn", false), "TENDER_CLOSED", "TENDER_CLOSED"},
		{"a Tender that no longer takes the kind", offerWhileStateMoves("on_hold", true), "SUBMISSION_NOT_ALLOWED_IN_STATE", ""},
		{"an envelope another record took first", func(t *testing.T, e *subEnv) lateAttempt {
			e.activate(t)
			insertKey(t, e.id.TenantID, e.tender, 1, documents.KeyInformation{Fields: []documents.KeyField{{
				Key: sealing.FieldEnvelopes, Group: "submission", Outcome: documents.OutcomeFound, Provenance: documents.ProvenanceDocument,
				Verification: documents.Unverified, Extracts: []documents.Extract{}, Interpretation: map[string]any{"value": "two"}}}})
			group, technical := uuid.New(), sealing.EnvelopeTechnical
			body := e.offer()
			body.Envelope, body.GroupID = &technical, &group
			return lateAttempt{
				record: func(key string) (sealing.Submission, bool, error) { return e.record(key, body) },
				late: func() {
					_, _, err := e.record("rival", body)
					require.NoError(t, err, "another record takes the envelope and commits first")
				},
			}
		}, "ENVELOPE_INVALID", "ENVELOPE_INVALID"},
		{"a correction another record made first", func(t *testing.T, e *subEnv) lateAttempt {
			e.activate(t)
			first, _, err := e.record("first", e.offer())
			require.NoError(t, err)
			return lateAttempt{
				record: func(key string) (sealing.Submission, bool, error) {
					return e.correct(key, first.ID, svcseal.CorrectionInput{SubmissionBody: e.offer()})
				},
				late: func() {
					_, _, err := e.correct("rival", first.ID, svcseal.CorrectionInput{SubmissionBody: e.offer()})
					require.NoError(t, err, "another correction of the record commits first")
				},
			}
		}, "SUBMISSION_ALREADY_CORRECTED", "SUBMISSION_ALREADY_CORRECTED"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newSubEnv(t)
			a := tt.arrange(t, e)
			e.lock.before = a.late

			_, _, err := a.record("late")
			assert.Equal(t, tt.code, codeName(t, err), "the check repeated under the lock refuses (§7.4.15 step 15)")
			recordID := uuid.NewSHA1(e.id.TenantID, []byte("submission:late"))
			assert.Contains(t, e.sealed.objects, "tenants/"+e.id.TenantID.String()+"/submissions/"+recordID.String()+"/record.json", "the object was stored before the refusal")
			var rows int
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM submission_record WHERE id = $1`, recordID).Scan(&rows))
			assert.Zero(t, rows, "the refused attempt wrote no record")
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = 'late'`,
				e.id.TenantID).Scan(&rows))
			assert.Zero(t, rows, "the key is released (§7.4.15 step 15)")

			if a.undo != nil {
				a.undo()
			}
			got, _, err := a.record("late")
			if tt.retryCode == "" {
				require.NoError(t, err, "the key was released, so the retry runs again")
				assert.Equal(t, recordID, got.ID, "and reuses the stored object")
			} else {
				assert.Equal(t, tt.retryCode, codeName(t, err), "a released key answers the fresh refusal, never IDEMPOTENCY_KEY_IN_FLIGHT")
			}
		})
	}
}

func TestRecordingASubmissionReturnsEveryStoreAndPeerFailure(t *testing.T) {
	t.Run("a main offer", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newSubEnvWith(t, f)
			e.insertGap(t, authoring.GapKeyInformationField, "bid_bond")
			e.question(t, "q1", "Which rate applies?")
			e.activate(t)
			return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
				_, _, err := e.record("offer", e.offer())
				return err
			}}
		}, nil, nil)
	})
	t.Run("a clarification that issues register items", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newSubEnvWith(t, f)
			issued := e.question(t, "q-issued", "Which rate applies?")
			body := sealing.SubmissionBody{Kind: sealing.SubmissionClarification, Channel: "email", SentAt: time.Now().UTC(),
				RegisterItemIDs: []uuid.UUID{issued.ID}}
			return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
				_, _, err := e.record("clarification", body)
				return err
			}}
		}, nil, nil)
	})
	t.Run("a client letter that names an addendum", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newSubEnvWith(t, f)
			about := e.document(t, documents.RoleAddendum)
			return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
				_, _, err := e.record("letter", sealing.SubmissionBody{Kind: sealing.SubmissionClientLetter, Channel: "email", SentAt: time.Now().UTC(),
					AboutDocumentVersion: &about})
				return err
			}}
		}, nil, nil)
	})
	t.Run("an expression of interest", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newSubEnvWith(t, f)
			insertStage(t, e.id.TenantID, e.tender, "expression_of_interest", false)
			attached, about := e.document(t, "unknown"), e.document(t, "unknown")
			return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
				_, _, err := e.record("eoi", sealing.SubmissionBody{Kind: sealing.SubmissionEOI, Channel: "email", SentAt: time.Now().UTC(),
					AttachmentVersions: []uuid.UUID{attached}, AboutDocumentVersion: &about})
				return err
			}}
		}, nil, nil)
	})
}

func TestCorrectingAndReadingSubmissionsReturnEveryStoreFailure(t *testing.T) {
	sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
		e := newSubEnvWith(t, f)
		e.activate(t)
		first, _, err := e.record("offer", e.offer())
		require.NoError(t, err)
		fixed := e.offer()
		fixed.Channel = "email"
		return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
			got, _, err := e.correct("fix", first.ID, svcseal.CorrectionInput{SubmissionBody: fixed})
			if err != nil {
				return err
			}
			if _, err := e.submissions.Get(e.ctx, e.id, e.tender, got.ID); err != nil {
				return err
			}
			if _, _, err := e.submissions.List(e.ctx, e.id, e.tender, sealing.SubmissionFilter{Limit: 10, IncludeCorrected: true}); err != nil {
				return err
			}
			out, err := e.submissions.Content(e.ctx, e.id, e.tender, got.ID)
			if err == nil {
				_ = out.Body.Close()
			}
			return err
		}}
	}, nil, nil)
}

func TestRecordNamesOnlyDocumentsAndArtifactsOfTheTender(t *testing.T) {
	e := newSubEnv(t)
	e.activate(t)
	elsewhere := e.document(t, "unknown")
	_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET deleted_at = now(), deleted_reason = 'person', purge_due_at = now() + interval '30 days' WHERE id = $1`, elsewhere)
	require.NoError(t, err)

	letter := sealing.SubmissionBody{Kind: sealing.SubmissionClientLetter, Channel: "email", SentAt: time.Now().UTC(), AttachmentVersions: []uuid.UUID{elsewhere}}
	_, _, err = e.record("deleted", letter)
	assert.Equal(t, "SUBMISSION_REFERENCE_INVALID", codeName(t, err), "a deleted document version is not an undeleted document of the Tender (§7.4.15 step 5)")
	assert.Empty(t, e.sealed.objects, "a refused record stores nothing")

	live := e.document(t, "unknown")
	letter.AttachmentVersions = []uuid.UUID{live}
	got, _, err := e.record("live", letter)
	require.NoError(t, err)
	rec := e.open(t, got)
	assert.Len(t, rec["attachments"], 1, "the attachment is in the sealed record")

	about := e.offer()
	about.AboutDocumentVersion = &live
	twice := about
	twice.ArtifactIDs = []uuid.UUID{e.artifact, e.artifact}
	delete(e.roles, e.deliverable)
	_, _, err = e.record("no-role", twice)
	assert.Equal(t, "OFFER_NOT_APPROVED", codeName(t, err), "an artifact of a Deliverable with no role never makes the offer (§7.4.15 step 6)")
	e.roles[e.deliverable] = sealing.RoleCompiledOffer
	main, _, err := e.record("twice", twice)
	require.NoError(t, err)
	sealed := e.open(t, main)
	assert.Len(t, sealed["artifacts"], 1, "an artifact named twice is sealed into the record once")
	assert.Contains(t, sealed, "about_document")
}
