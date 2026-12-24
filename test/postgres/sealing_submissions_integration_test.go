//go:build integration

package postgres_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	libenv "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
	libkeys "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/keys"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	sealinghttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/procurement"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	domenvelope "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	commercialmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/commercial"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/procurement"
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
	packages    *subPackages
	// dataKeys issues a data key of its own for every record (LLD §7.2.19).
	dataKeys *keyBook
	subDeps  svcseal.SubmissionDeps
}

// subPackages stands in for the Procurement module's side of a Package issue.
type subPackages struct {
	vendors  []uuid.UUID
	checkErr error
	applied  []uuid.UUID
	applyErr error
	inTx     bool
	roles    []string
}

func (p *subPackages) CheckIssue(context.Context, identity.Identity, uuid.UUID, uuid.UUID, int64, []uuid.UUID, *uuid.UUID) ([]uuid.UUID, error) {
	return p.vendors, p.checkErr
}

func (p *subPackages) CorrectionVendors(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, []uuid.UUID) ([]uuid.UUID, error) {
	return p.vendors, p.checkErr
}

func (p *subPackages) IssueRoles(context.Context, uuid.UUID) ([]string, error) {
	if p.roles == nil {
		return []string{documents.RoleAddendum}, nil
	}
	return p.roles, nil
}

func (p *subPackages) ApplyIssue(ctx context.Context, _ identity.Identity, _, _ uuid.UUID, _ int64, _ []uuid.UUID, _ *uuid.UUID, submissionID uuid.UUID) error {
	if p.applyErr != nil {
		return p.applyErr
	}
	_, p.inTx = postgres.TxFrom(ctx)
	p.applied = append(p.applied, submissionID)
	return nil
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
		roles: subRoles{r.deliverable: sealing.RoleCompiledOffer}, stamps: &decisionKeys{}, lock: &lockHook{TenderAccess: svclc.NewGate(r.tenders)},
		packages: &subPackages{}, dataKeys: newKeyBook(t)}
	deps := svcseal.SubmissionDeps{
		Tx: postgres.NewTransactor(pool), Store: pgseal.NewStore(pool), Tenders: e.lock, Moves: r.tenders, Roles: e.roles, Packages: e.packages,
		Authoring: r.svc, Keys: r.keys, Returnables: r.keys, Cited: pgdoc.NewStore(pool), Addenda: pgdoc.NewStore(pool), Sealer: newRecordSealer(e.stamps, decisionStamps{}), RecordKeys: e.dataKeys,
		Sealed: e.sealed, Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(), Writes: r.writes, LockYears: 10, Lease: 10 * time.Second,
	}
	if f != nil {
		faultDeps(t, f, &deps)
		deps.Writes = write.NewRunner(deps.Tx, wrapped[port.IdempotencyStore](t, f, "Idem", mocks.NewMockIdempotencyStore, pgidem.NewStore()))
	}
	e.submissions, e.subDeps = svcseal.NewSubmissions(deps), deps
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
		content_hash, size_bytes, media_type, received_at, document_role, role_source, role_confidence, scan_state, scan_completed_at)
		VALUES ($1, $2, $3, $4, 1, 'k', $5, 4, 'application/pdf', now(), $6, 'claim', 0, 'clean', now())`,
		id, e.id.TenantID, e.tender, uuid.New(), "hash-"+id.String(), role)
	require.NoError(t, err)
	return id
}

func (e *subEnv) activate(t *testing.T) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = 'active' WHERE id = $1`, e.tender)
	require.NoError(t, err)
}

func (e *subEnv) offer() sealing.SubmissionBody {
	kind := sealing.ProofPortalReceipt
	return sealing.SubmissionBody{Kind: sealing.SubmissionMainOffer, Channel: "portal", SentAt: time.Now().UTC(), ProofDocumentVersion: &e.proof,
		ProofKind: &kind, ArtifactIDs: []uuid.UUID{e.artifact}, ExternalInputs: []sealing.ExternalInput{{Name: "Price book", Hash: hex.EncodeToString(make([]byte, 32))}}}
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
	assert.NotEmpty(t, meta["wrapped-data-key"])
	assert.Equal(t, e.tender.String(), meta["tender-id"], "the object names its Tender (§7.4.15 step 14)")
	stored := sha256.Sum256(raw)
	assert.Equal(t, hex.EncodeToString(stored[:]), meta["stored-hash"], "the object carries the hash of its stored bytes")
	key := e.dataKeys.src.Unwrap(r.ID, libkeys.WrappedKey(meta["wrapped-data-key"]))
	plain, err := io.ReadAll(domenvelope.NewDecryptReader(key, domenvelope.PlainSize(int64(len(raw))), bytes.NewReader(raw)))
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

// revisedSetup records the main offer, then reopens the Tender the way a sealed revised-offer make does. On the database
// clock the main offer's artifact is sealed now, the decision an hour later and the new compiled-offer artifact two.
func revisedSetup(t *testing.T, e *subEnv) (mainOffer sealing.Submission, newArtifact uuid.UUID) {
	t.Helper()
	e.activate(t)
	mainOffer, _, err := e.record("offer", e.offer())
	require.NoError(t, err)
	revisedMake(t, e, "1 hour")
	e.activate(t)
	return mainOffer, revisedArtifact(t, e, "2 hours")
}

// revisedMake inserts a sealed revised-offer make decision sealed the given interval after the database's now.
func revisedMake(t *testing.T, e *subEnv, after string) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO decision_record (id, tenant_id, tender_id, kind, outcome, state, accountable_subject_id,
		taken_at, auth_time, inputs, rationale_hash, canonical_hash, seal, seal_key_version, sealed_at, protected)
		VALUES ($1, $2, $3, 'revised_offer', 'make', 'sealed', $4, now(), now(), '{}', 'h', 'c', '\x01', 1, now() + $5::interval, 'p')`,
		uuid.New(), e.id.TenantID, e.tender, e.id.UserID, after)
	require.NoError(t, err)
}

// revisedArtifact inserts a sealed artifact of the compiled offer sealed the given interval after the database's now.
func revisedArtifact(t *testing.T, e *subEnv, after string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO artifact (id, tenant_id, deliverable_id, rendering_template, source_versions,
		rendered_object_key, rendered_hash) VALUES ($1, $2, $3, 'builtin:plain', '[]', 'r', 'rh')`, id, e.id.TenantID, e.deliverable)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE artifact SET state = 'sealed', sealed_object_key = 's', sealed_hash = 'sealed-artifact-hash',
		approver_subject_id = $2, auth_time = now(), sealing_key_version = 1, sealed_at = now() + $3::interval WHERE id = $1`, id, uuid.New(), after)
	require.NoError(t, err)
	return id
}

func (e *subEnv) revised(artifact uuid.UUID, revises *uuid.UUID) sealing.SubmissionBody {
	b := e.offer()
	b.Kind, b.ArtifactIDs, b.RevisesID = sealing.SubmissionRevisedOffer, []uuid.UUID{artifact}, revises
	return b
}

func TestRecordRevisedOfferRevisesTheCurrentOfferAndResubmits(t *testing.T) {
	e := newSubEnv(t)
	mainOffer, fresh := revisedSetup(t, e)

	got, _, err := e.record("revised", e.revised(fresh, &mainOffer.ID))

	require.NoError(t, err)
	assert.Equal(t, sealing.SubmissionRevisedOffer, got.Kind)
	require.NotNil(t, got.RevisesID)
	assert.Equal(t, mainOffer.ID, *got.RevisesID)
	assert.Equal(t, "submitted", tenderState(t, e.tender), "a revised offer moves the Tender Active to Submitted (§7.4.15 step 16)")
	assert.Contains(t, outboxTypes(t, e.tender.String()), "TenderSubmitted")

	revisedMake(t, e, "3 hours")
	e.activate(t)
	latest := revisedArtifact(t, e, "4 hours")
	_, _, err = e.record("again-main", e.revised(latest, &mainOffer.ID))
	assert.Equal(t, "SUBMISSION_REFERENCE_INVALID", codeName(t, err), "the latest revised offer is the current offer once recorded (step 7)")
	second, _, err := e.record("again", e.revised(latest, &got.ID))
	require.NoError(t, err)
	assert.Equal(t, got.ID, *second.RevisesID)
}

func TestCorrectRevisedOfferMeasuresAgainstTheDecisionBeforeTheRecord(t *testing.T) {
	e := newSubEnv(t)
	e.activate(t)
	mainOffer, _, err := e.record("offer", e.offer())
	require.NoError(t, err)
	revisedMake(t, e, "-1 hour")
	e.activate(t)
	unapproved := revisedArtifact(t, e, "-2 hours")
	approved := revisedArtifact(t, e, "-30 minutes")
	revised, _, err := e.record("revised", e.revised(approved, &mainOffer.ID))
	require.NoError(t, err)
	revisedMake(t, e, "1 hour")

	_, _, err = e.correct("stale", revised.ID, svcseal.CorrectionInput{SubmissionBody: e.revised(unapproved, &mainOffer.ID)})
	assert.Equal(t, "OFFER_NOT_APPROVED", codeName(t, err), "the decision the record answered still applies to its correction")
	first, _, err := e.correct("first", revised.ID, svcseal.CorrectionInput{SubmissionBody: e.revised(approved, &mainOffer.ID)})
	require.NoError(t, err, "a later decision to revise does not close the record to correction")
	_, _, err = e.correct("second", first.ID, svcseal.CorrectionInput{SubmissionBody: e.revised(approved, &mainOffer.ID)})
	require.NoError(t, err, "nor does it close the correction of the correction")
}

func TestRecordRevisedOfferRefusals(t *testing.T) {
	e := newSubEnv(t)
	mainOffer, fresh := revisedSetup(t, e)
	other := uuid.New()

	_, _, err := e.record("old-artifact", e.revised(e.artifact, &mainOffer.ID))
	assert.Equal(t, "OFFER_NOT_APPROVED", codeName(t, err), "the compiled offer must be sealed after the latest make (step 6)")
	_, _, err = e.record("no-revises", e.revised(fresh, nil))
	assert.Equal(t, "SUBMISSION_REFERENCE_INVALID", codeName(t, err), "a revised offer names the record it revises (step 7)")
	_, _, err = e.record("unknown", e.revised(fresh, &other))
	assert.Equal(t, "SUBMISSION_REFERENCE_INVALID", codeName(t, err))
	setTenderState(t, e.tender, "submitted")
	_, _, err = e.record("submitted", e.revised(fresh, &mainOffer.ID))
	assert.Equal(t, "SUBMISSION_NOT_ALLOWED_IN_STATE", codeName(t, err), "a revised offer needs an Active Tender (step 3)")
}

func TestRecordMainOffer(t *testing.T) {
	e := newSubEnv(t)
	gap := e.insertGap(t, authoring.GapKeyInformationField, "bid_bond")
	item := e.question(t, "q1", "Which rate applies?")

	_, _, err := e.record("assessing", e.offer())
	assert.Equal(t, "SUBMISSION_NOT_ALLOWED_IN_STATE", codeName(t, err), "a main offer needs an Active Tender (§7.4.15 step 3)")
	e.activate(t)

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
	ofPackage := e.offer()
	ofPackage.PackageID = &missing
	_, _, err = e.record("of-package", ofPackage)
	assert.Equal(t, "SUBMISSION_REFERENCE_INVALID", codeName(t, err), "only the Package issue route names a Package")
	assert.Empty(t, e.sealed.objects, "a refused record stores nothing")
	attached, about := e.document(t, "unknown"), e.document(t, "unknown")
	offer := e.offer()
	offer.AttachmentVersions, offer.AboutDocumentVersion = []uuid.UUID{attached}, &about
	for _, v := range []uuid.UUID{e.proof, attached, about} {
		require.False(t, documentCited(t, v), "a refused record cites nothing")
	}

	got, replayed, err := e.record("offer", offer)
	require.NoError(t, err)
	assert.False(t, replayed)
	assert.Equal(t, sealing.SubmissionMainOffer, got.Kind)
	assert.Equal(t, []uuid.UUID{e.artifact}, got.IncludedArtifactIDs)
	assert.Equal(t, "submitted", tenderState(t, e.tender), "a main offer moves the Tender to Submitted (§7.4.15 step 16)")
	assert.Equal(t, "submitted", stageStateOf(t, e.tender, "bid_preparation"))
	assert.Equal(t, 1, e.stamps.signs)
	version, profile := sealColumns(t, "submission_record", got.ID)
	assert.Equal(t, 1, version, "the record stores the seal's format version")
	assert.Equal(t, "platform", profile, "and its timestamp authority profile")
	assert.Equal(t, 1, got.SealVersion)
	assert.Equal(t, "platform", got.TSAProfile)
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
	for _, v := range []uuid.UUID{e.proof, attached, about} {
		assert.True(t, documentCited(t, v), "a named version is cited (step 20)")
	}
	entries := responseJSONRows(t, `SELECT payload::text FROM evidence_log WHERE chain_key = $1 AND entry_type = 'SubmissionRecorded'`, e.tender)
	require.Len(t, entries, 1)
	assert.Subset(t, entries[0], map[string]any{"submission_id": got.ID.String(), "kind": "main_offer", "channel": "portal",
		"sealed_hash": got.SealedHash, "seal_key_version": float64(got.SealKeyVersion)})
	assert.NotEmpty(t, entries[0]["sent_at"])
	assert.NotContains(t, entries[0], "envelope", "no envelope was sent")

	again, replayed, err := e.record("offer", e.offer())
	require.NoError(t, err)
	assert.True(t, replayed, "a repeated key answers the first record")
	assert.Equal(t, got.ID, again.ID)
	assert.Len(t, e.sealed.objects, 1)

	_, _, err = e.record("second", e.offer())
	assert.Equal(t, "SUBMISSION_NOT_ALLOWED_IN_STATE", codeName(t, err), "a Submitted Tender takes no main offer")
}

func proofKindPtr(kind string) *string { return &kind }

func TestRecordMainOffer_ProofKindFitsTheChannel_StoresItInTheRowAndTheSealedRecord(t *testing.T) {
	tests := []struct{ channel, kind string }{
		{"portal", sealing.ProofPortalReceipt},
		{"email", sealing.ProofEmailWithReceipt},
		{"physical_delivery", sealing.ProofCourierReceipt},
		{"physical_delivery", sealing.ProofSignedStampedReceipt},
	}
	for _, tt := range tests {
		t.Run(tt.channel+" "+tt.kind, func(t *testing.T) {
			e := newSubEnv(t)
			e.activate(t)
			body := e.offer()
			body.Channel, body.ProofKind = tt.channel, proofKindPtr(tt.kind)

			got, _, err := e.record("fitting", body)

			require.NoError(t, err)
			require.NotNil(t, got.ProofKind)
			assert.Equal(t, tt.kind, *got.ProofKind)
			var stored string
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT proof_kind FROM submission_record WHERE id = $1`, got.ID).Scan(&stored))
			assert.Equal(t, tt.kind, stored)
			proof, ok := e.open(t, got)["proof_of_delivery"].(map[string]any)
			require.True(t, ok)
			assert.Equal(t, tt.kind, proof["kind"], "the sealed record holds the proof's kind (§7.4.15 step 13)")
			assert.Equal(t, "hash-"+e.proof.String(), proof["content_hash"], "and the proof's hash")
		})
	}
}

func TestRecordMainOffer_ProofKindMissingOrMisfit_RefusesBeforeAnythingIsStored(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(b *sealing.SubmissionBody)
	}{
		{"a proof with no kind", func(b *sealing.SubmissionBody) { b.ProofKind = nil }},
		{"an email receipt on the portal", func(b *sealing.SubmissionBody) { b.ProofKind = proofKindPtr(sealing.ProofEmailWithReceipt) }},
		{"a portal receipt on email", func(b *sealing.SubmissionBody) {
			b.Channel, b.ProofKind = "email", proofKindPtr(sealing.ProofPortalReceipt)
		}},
		{"a portal receipt on hand delivery", func(b *sealing.SubmissionBody) {
			b.Channel, b.ProofKind = "physical_delivery", proofKindPtr(sealing.ProofPortalReceipt)
		}},
		{"a kind with no proof", func(b *sealing.SubmissionBody) { b.ProofDocumentVersion = nil }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newSubEnv(t)
			e.activate(t)
			body := e.offer()
			tt.mutate(&body)

			_, _, err := e.record("misfit", body)

			sealingRefused(t, err, "PROOF_OF_DELIVERY_REQUIRED", 422)
			assert.Empty(t, e.sealed.objects)
			assert.Equal(t, "active", tenderState(t, e.tender))
		})
	}
}

func TestRecordOtherKind_ProofKind_AppliesTheSameFitRule(t *testing.T) {
	e := newSubEnv(t)
	letter := func(proof *uuid.UUID, kind *string, channel string) sealing.SubmissionBody {
		return sealing.SubmissionBody{Kind: sealing.SubmissionClientLetter, Channel: channel, SentAt: time.Now().UTC(), ProofDocumentVersion: proof, ProofKind: kind}
	}

	_, _, err := e.record("misfit", letter(&e.proof, proofKindPtr(sealing.ProofPortalReceipt), "email"))
	sealingRefused(t, err, "PROOF_OF_DELIVERY_REQUIRED", 422)
	_, _, err = e.record("no-kind", letter(&e.proof, nil, "email"))
	sealingRefused(t, err, "PROOF_OF_DELIVERY_REQUIRED", 422)
	_, _, err = e.record("kind-only", letter(nil, proofKindPtr(sealing.ProofEmailWithReceipt), "email"))
	sealingRefused(t, err, "VALIDATION_FAILED", 400)
	assert.Empty(t, e.sealed.objects)

	got, _, err := e.record("fitting", letter(&e.proof, proofKindPtr(sealing.ProofEmailWithReceipt), "email"))
	require.NoError(t, err)
	assert.Equal(t, sealing.ProofEmailWithReceipt, *got.ProofKind)
	plain, _, err := e.record("plain", letter(nil, nil, "email"))
	require.NoError(t, err, "a record that names no proof names no kind")
	assert.Nil(t, plain.ProofKind)
}

func TestRecordMainOffer_ProofRoleIsCheckedAfterTheKind(t *testing.T) {
	e := newSubEnv(t)
	e.activate(t)
	body := e.offer()
	other := e.document(t, "unknown")
	body.ProofDocumentVersion, body.ProofKind = &other, nil

	_, _, err := e.record("both", body)
	sealingRefused(t, err, "PROOF_OF_DELIVERY_REQUIRED", 422)

	body.ProofKind = proofKindPtr(sealing.ProofPortalReceipt)
	_, _, err = e.record("role-only", body)
	sealingRefused(t, err, "SUBMISSION_REFERENCE_INVALID", 422)
}

func TestSubmissionRecord_ProofKindColumn_RefusesWhatDoesNotFitItsChannelOrItsProof(t *testing.T) {
	e := newSubEnv(t)
	insert := func(channel string, proof *uuid.UUID, kind *string) error {
		_, err := admin(t).Exec(context.Background(), `INSERT INTO submission_record (id, tenant_id, tender_id, kind, channel, sent_at,
			issued_by_subject_id, proof_document_version_id, proof_kind, sealed_object_key, sealed_hash, seal_key_version, sealed_at)
			VALUES ($1, $2, $3, 'client_letter', $4, now(), $5, $6, $7, 'k', 'h', 1, now())`,
			uuid.New(), e.id.TenantID, e.tender, channel, uuid.New(), proof, kind)
		return err
	}
	for _, ok := range []struct{ channel, kind string }{
		{"portal", sealing.ProofPortalReceipt}, {"email", sealing.ProofEmailWithReceipt},
		{"physical_delivery", sealing.ProofCourierReceipt}, {"physical_delivery", sealing.ProofSignedStampedReceipt},
	} {
		assert.NoError(t, insert(ok.channel, &e.proof, &ok.kind), "%s with %s", ok.channel, ok.kind)
	}
	for _, bad := range []struct{ channel, kind string }{
		{"portal", sealing.ProofEmailWithReceipt}, {"portal", sealing.ProofCourierReceipt}, {"email", sealing.ProofPortalReceipt},
		{"email", sealing.ProofSignedStampedReceipt}, {"physical_delivery", sealing.ProofPortalReceipt},
		{"physical_delivery", sealing.ProofEmailWithReceipt}, {"portal", "fax_receipt"},
	} {
		assert.ErrorContains(t, insert(bad.channel, &e.proof, &bad.kind), "violates check constraint", "%s with %s", bad.channel, bad.kind)
	}
	assert.ErrorContains(t, insert("portal", &e.proof, nil), "violates check constraint", "a proof with no kind")
	assert.ErrorContains(t, insert("portal", nil, proofKindPtr(sealing.ProofPortalReceipt)), "violates check constraint", "a kind with no proof")
	assert.NoError(t, insert("portal", nil, nil), "neither")
}

func TestCorrectionOfAnOffer_ProofKindMissingOrMisfit_AnswersProofRequired(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(b *sealing.SubmissionBody)
	}{
		{"no kind", func(b *sealing.SubmissionBody) { b.ProofKind = nil }},
		{"a kind that does not fit the channel", func(b *sealing.SubmissionBody) { b.ProofKind = proofKindPtr(sealing.ProofCourierReceipt) }},
		{"no proof", func(b *sealing.SubmissionBody) { b.ProofDocumentVersion, b.ProofKind = nil, nil }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, first := sealingCorrectable(t)
			fixed := e.offer()
			tt.mutate(&fixed)
			objects := len(e.sealed.objects)

			_, _, err := e.correct("fix", first.ID, svcseal.CorrectionInput{SubmissionBody: fixed})

			sealingRefused(t, err, "PROOF_OF_DELIVERY_REQUIRED", 422)
			assert.Len(t, e.sealed.objects, objects)
		})
	}
	e, first := sealingCorrectable(t)
	fixed := e.offer()
	fixed.Channel, fixed.ProofKind = "email", proofKindPtr(sealing.ProofEmailWithReceipt)
	got, _, err := e.correct("fits", first.ID, svcseal.CorrectionInput{SubmissionBody: fixed})
	require.NoError(t, err)
	assert.Equal(t, sealing.ProofEmailWithReceipt, *got.ProofKind, "a fitting kind is recorded with the correction")
}

func TestCorrectionOfAnOffer_FailingARepeatedCheckAndTheProofCheck_AnswersTheRepeatedCheck(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(t *testing.T, e *subEnv, b *sealing.SubmissionBody)
		code   string
		status int
	}{
		{"a proof that is not of the proof role", func(t *testing.T, e *subEnv, b *sealing.SubmissionBody) {
			other := e.document(t, "unknown")
			b.ProofDocumentVersion = &other
		}, "SUBMISSION_REFERENCE_INVALID", 422},
		{"no artifact of the compiled offer", func(_ *testing.T, _ *subEnv, b *sealing.SubmissionBody) {
			b.ArtifactIDs = nil
		}, "OFFER_NOT_APPROVED", 409},
		{"a Package named", func(_ *testing.T, _ *subEnv, b *sealing.SubmissionBody) {
			id := uuid.New()
			b.SubmissionPackageID = &id
		}, "SUBMISSION_REFERENCE_INVALID", 422},
		{"a list over its bound", func(_ *testing.T, _ *subEnv, b *sealing.SubmissionBody) {
			b.AttachmentVersions = make([]uuid.UUID, 101)
		}, "VALIDATION_FAILED", 400},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, first := sealingCorrectable(t)
			fixed := e.offer()
			fixed.ProofKind = proofKindPtr(sealing.ProofEmailWithReceipt)
			tt.mutate(t, e, &fixed)

			_, _, err := e.correct("both", first.ID, svcseal.CorrectionInput{SubmissionBody: fixed})

			sealingRefused(t, err, tt.code, tt.status)
		})
	}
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
	enveloped := map[string]any{"submission_id": first.ID.String(), "envelope": technical, "submission_group_id": group.String()}
	entries := responseJSONRows(t, `SELECT payload::text FROM evidence_log WHERE chain_key = $1 AND entry_type = 'SubmissionRecorded'`, e.tender)
	require.Len(t, entries, 1)
	assert.Subset(t, entries[0], enveloped, "the entry binds the envelope and its group (step 21)")
	events := responseJSONRows(t, `SELECT (payload::jsonb -> 'data')::text FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderSubmissionIssued'`,
		e.tender.String())
	require.Len(t, events, 1)
	assert.Subset(t, events[0], enveloped)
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

func TestClarificationSubmissionNamesTheIssuedItemRecipients(t *testing.T) {
	issue := func(t *testing.T, acl func(actor uuid.UUID) *fakeACL, restrict bool) (*subEnv, uuid.UUID) {
		t.Helper()
		e := newSubEnv(t)
		e.tenders.WithGrantList(acl(e.id.UserID))
		department := workingDepartment(t, e.id.TenantID, e.tender)
		item := e.question(t, "q-issued", "Which rate applies?")
		if restrict {
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true, shared_department_ids = '{}' WHERE id = $1`, e.tender)
			require.NoError(t, err)
		}
		_, _, err := e.record("clarification", sealing.SubmissionBody{Kind: sealing.SubmissionClarification, Channel: "email", SentAt: time.Now().UTC(),
			RegisterItemIDs: []uuid.UUID{item.ID}})
		require.NoError(t, err)
		return e, department
	}
	t.Run("an ordinary Tender names its working departments", func(t *testing.T) {
		e, department := issue(t, func(uuid.UUID) *fakeACL { return &fakeACL{} }, false)
		got := recipientsOf(t, e.tender, "TenderClarificationIssued")
		assert.Contains(t, got, "department:"+department.String())
		for _, r := range got {
			assert.True(t, strings.HasPrefix(r, "department:"), r)
		}
	})
	t.Run("a restricted Tender names its grant holders but not the person who sent the record", func(t *testing.T) {
		holder := uuid.New()
		e, _ := issue(t, func(actor uuid.UUID) *fakeACL {
			return &fakeACL{grants: map[uuid.UUID]lifecycle.AccessGrant{
				holder: {UserID: holder, Level: access.LevelView},
				actor:  {UserID: actor, Level: access.LevelApprove},
			}}
		}, true)
		assert.Equal(t, []string{"user:" + holder.String()}, recipientsOf(t, e.tender, "TenderClarificationIssued"))
	})
	t.Run("a grant list that cannot be read names no one, and the record commits", func(t *testing.T) {
		e, _ := issue(t, func(uuid.UUID) *fakeACL { return &fakeACL{listErr: errors.New("tender ACL service down")} }, true)
		assert.Equal(t, []string{}, recipientsOf(t, e.tender, "TenderClarificationIssued"))
	})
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
	fixed.Channel, fixed.ProofKind = "email", proofKindPtr(sealing.ProofEmailWithReceipt)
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

func TestRecordAndCorrectSubmission_WriteTheirEvidenceAndEventFacts(t *testing.T) {
	e := newSubEnv(t)
	e.activate(t)
	first, _, err := e.record("offer", e.offer())
	require.NoError(t, err)
	fixed, _, err := e.correct("fix", first.ID, svcseal.CorrectionInput{SubmissionBody: e.offer()})
	require.NoError(t, err)

	entries := responseJSONRows(t, `SELECT payload::text FROM evidence_log WHERE chain_key = $1 AND entry_type = 'SubmissionRecorded'`, e.tender)
	require.Len(t, entries, 1)
	assert.Subset(t, entries[0], map[string]any{"submission_id": first.ID.String(), "kind": "main_offer", "channel": first.Channel,
		"sent_at": first.SentAt.UTC().Format(time.RFC3339Nano), "sealed_hash": first.SealedHash, "seal_key_version": float64(first.SealKeyVersion)}, "§7.4.15 step 21")
	corrections := responseJSONRows(t, `SELECT payload::text FROM evidence_log WHERE chain_key = $1 AND entry_type = 'SubmissionCorrected'`, e.tender)
	require.Len(t, corrections, 1)
	assert.Subset(t, corrections[0], map[string]any{"corrected_submission_id": first.ID.String(), "submission_id": fixed.ID.String(),
		"sealed_hash": fixed.SealedHash}, "§7.4.16 step 8")

	events := responseJSONRows(t, `SELECT (payload::jsonb -> 'data')::text FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderSubmissionIssued'`,
		e.tender.String())
	require.Len(t, events, 1, "a correction enqueues no event")
	assert.Subset(t, events[0], map[string]any{"tender_id": e.tender.String(), "submission_id": first.ID.String(), "kind": "main_offer",
		"channel": first.Channel, "source": "person", "issuer_id": e.id.UserID.String(), "sealed_hash": first.SealedHash,
		"included_artifact_ids": []any{e.artifact.String()}, "invitation_ids": []any{}}, "§6.2.4.3")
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
	assert.Equal(t, "TENDER_NOT_FOUND", codeName(t, err), "a record is read through its own Tender")
	elsewhere := newSubEnv(t)
	_, err = elsewhere.submissions.Content(elsewhere.ctx, elsewhere.id, elsewhere.tender, letter.ID)
	assert.Equal(t, "SUBMISSION_NOT_FOUND", codeName(t, err), "another tenant's record is not found")

	e.sealed.mu.Lock()
	delete(e.sealed.objects, letter.SealedObjectKey)
	e.sealed.mu.Unlock()
	_, err = e.submissions.Content(e.ctx, e.id, e.tender, letter.ID)
	assert.Equal(t, "EVIDENCE_INTEGRITY_FAILED", codeName(t, err), "a record whose object is gone is an integrity fault of retained evidence")
}

func TestRecordReusesTheObjectOfALostAttempt(t *testing.T) {
	e := newSubEnv(t)
	body := sealing.SubmissionBody{Kind: sealing.SubmissionClientLetter, Channel: "portal", SentAt: time.Now().UTC()}
	id := svcseal.SubmissionRecordID(e.id.TenantID, &write.Key{Value: "lost", Fingerprint: "lost"})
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
	version, profile := sealColumns(t, "submission_record", got.ID)
	assert.Equal(t, 1, version, "an object whose metadata names no seal version reads as version 1")
	assert.Equal(t, "platform", profile, "and no TSA profile as platform")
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

func TestCorrectSubmission_TheSealedRecordListsWhatIsOpenNow(t *testing.T) {
	e := newSubEnv(t)
	e.activate(t)
	first, _, err := e.record("offer", e.offer())
	require.NoError(t, err)
	require.Empty(t, e.open(t, first)["open_gaps"])
	gap := e.insertGap(t, authoring.GapKeyInformationField, "bid_bond")
	item := e.question(t, "q1", "Which rate applies?")

	got, _, err := e.correct("fix", first.ID, svcseal.CorrectionInput{SubmissionBody: e.offer()})
	require.NoError(t, err)

	rec := e.open(t, got)
	assert.Equal(t, first.ID.String(), rec["corrects_submission_id"])
	gaps, unresolved := rec["open_gaps"].([]any), rec["unresolved_register_items"].([]any)
	require.Len(t, gaps, 1)
	require.Len(t, unresolved, 1)
	assert.Equal(t, gap.ID.String(), gaps[0].(map[string]any)["gap_id"])
	assert.Equal(t, item.ID.String(), unresolved[0].(map[string]any)["item_id"])
}

func TestRecordSubmission_PackageSupersededUnderTheTenderLock_ReleasesItsKey(t *testing.T) {
	e := newSubEnv(t)
	e.activate(t)
	deps := e.subDeps
	reader := commercialmocks.NewMockPackageReader(gomock.NewController(t))
	offered := portcomm.OfferPackage{ID: uuid.New(), TenderID: e.tender, Kind: string(sealing.SubmissionMainOffer), Assembled: true,
		Hash: hex.EncodeToString(make([]byte, 32)), ArtifactIDs: []uuid.UUID{e.artifact}}
	superseded := offered
	superseded.Assembled = false
	gomock.InOrder(
		reader.EXPECT().OfferPackage(gomock.Any(), e.id.TenantID, offered.ID).Return(offered, nil),
		reader.EXPECT().OfferPackage(gomock.Any(), e.id.TenantID, offered.ID).Return(superseded, nil),
	)
	deps.PackageReader = reader
	body := e.offer()
	body.SubmissionPackageID = &offered.ID

	_, _, err := svcseal.NewSubmissions(deps).Record(e.ctx, e.id, &write.Key{Value: "packaged", Fingerprint: "packaged"}, e.tender, body)

	assert.Equal(t, "SUBMISSION_PACKAGE_NOT_READY", codeName(t, err))
	assert.Zero(t, sealingKeyRows(t, e.id.TenantID, "packaged"), "a refusal of the effect transaction releases the key (LLD §10.3 rule 10)")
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
		{"an addendum another issue took first", func(t *testing.T, e *subEnv) lateAttempt {
			e.activate(t)
			pkg := sealingPackage(t, e, 31)
			invitation, addendum := uuid.New(), e.document(t, documents.RoleAddendum)
			e.packages.vendors = []uuid.UUID{uuid.New()}
			body := subIssueBody(invitation)
			body.AboutDocumentVersion = &addendum
			return lateAttempt{
				record: func(key string) (sealing.Submission, bool, error) { return e.issue(key, pkg, body) },
				late: func() {
					_, _, err := e.issue("rival", pkg, body)
					require.NoError(t, err, "another issue of the addendum commits first")
					e.packages.checkErr = errcode.New(errcode.IssueNotProposed, "")
					e.packages.applyErr = e.packages.checkErr
				},
			}
		}, "ISSUE_NOT_PROPOSED", "ISSUE_NOT_PROPOSED"},
		{"a Package issue on a Tender that no longer takes one", func(t *testing.T, e *subEnv) lateAttempt {
			e.activate(t)
			pkg := sealingPackage(t, e, 31)
			e.packages.vendors = []uuid.UUID{uuid.New()}
			body := subIssueBody(uuid.New())
			return lateAttempt{
				record: func(key string) (sealing.Submission, bool, error) { return e.issue(key, pkg, body) },
				late:   func() { setState(t, e, "on_hold") },
				undo:   func() { setState(t, e, "active") },
			}
		}, "SUBMISSION_NOT_ALLOWED_IN_STATE", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newSubEnv(t)
			a := tt.arrange(t, e)
			e.lock.before = a.late

			_, _, err := a.record("late")
			assert.Equal(t, tt.code, codeName(t, err), "the check repeated under the lock refuses (§7.4.15 step 15)")
			recordID := svcseal.SubmissionRecordID(e.id.TenantID, &write.Key{Value: "late", Fingerprint: "late"})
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
		assert.Equal(t, sealing.SubmissionMainOffer, first.Kind)
		fixed := e.offer()
		fixed.Channel, fixed.ProofKind = "email", proofKindPtr(sealing.ProofEmailWithReceipt)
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

	other := uuid.New()
	require.NoError(t, insertTender(asTenant(e.id.TenantID), tenantPool(t, postgres.RoleApp), other, e.id.TenantID))
	for name, ref := range map[string]uuid.UUID{"unknown": uuid.New(), "of another Tender": insertDocumentVersion(t, e.id.TenantID, other), "deleted": elsewhere} {
		for field, set := range map[string]func(*sealing.SubmissionBody){
			"attachment": func(b *sealing.SubmissionBody) { b.AttachmentVersions = []uuid.UUID{ref} },
			"proof": func(b *sealing.SubmissionBody) {
				b.ProofDocumentVersion, b.ProofKind = &ref, proofKindPtr(sealing.ProofEmailWithReceipt)
			},
			"about": func(b *sealing.SubmissionBody) { b.AboutDocumentVersion = &ref },
		} {
			bad := sealing.SubmissionBody{Kind: sealing.SubmissionClientLetter, Channel: "email", SentAt: time.Now().UTC()}
			set(&bad)
			_, _, err = e.record(field+name, bad)
			assert.Equal(t, "SUBMISSION_REFERENCE_INVALID", codeName(t, err), "a %s document %s", field, name)
		}
	}
	assert.Empty(t, e.sealed.objects)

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

// sealingBucket is the artifact bucket of a test with the failures and the stop a test sets on its put and read.
type sealingBucket struct {
	*subSealed
	puts   atomic.Int32
	putErr error
	getErr error
	// beforePut runs inside the put, with the number of the put, before anything is stored.
	beforePut func(n int32)
}

func (b *sealingBucket) PutSealed(ctx context.Context, key string, body []byte, retainUntil time.Time, metadata map[string]string) error {
	n := b.puts.Add(1)
	if b.beforePut != nil {
		b.beforePut(n)
	}
	if b.putErr != nil {
		return b.putErr
	}
	return b.subSealed.PutSealed(ctx, key, body, retainUntil, metadata)
}

func (b *sealingBucket) GetSealed(ctx context.Context, key string) ([]byte, map[string]string, error) {
	if b.getErr != nil {
		return nil, nil, b.getErr
	}
	return b.subSealed.GetSealed(ctx, key)
}

type sealingSigner struct {
	port.SigningKeys
	err error
}

func (s sealingSigner) Sign(context.Context, uuid.UUID, int, []byte) ([]byte, int, error) {
	return nil, 0, s.err
}

type sealingStamper struct{ err error }

func (s sealingStamper) Stamp(context.Context, []byte) ([]byte, time.Time, error) {
	return nil, time.Time{}, s.err
}

// sealingSubmissions is the service of e over the same stores, with the dependencies mutate changes.
func sealingSubmissions(t *testing.T, e *subEnv, mutate func(d *svcseal.SubmissionDeps)) *svcseal.Submissions {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	deps := svcseal.SubmissionDeps{
		Tx: postgres.NewTransactor(pool), Store: pgseal.NewStore(pool), Tenders: e.lock, Moves: e.tenders, Roles: e.roles,
		Authoring: e.svc, Keys: e.keys, Returnables: e.keys, Cited: pgdoc.NewStore(pool), Addenda: pgdoc.NewStore(pool), Sealer: newRecordSealer(e.stamps, decisionStamps{}),
		RecordKeys: e.dataKeys, Sealed: e.sealed, Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(), Writes: e.writes, LockYears: 10,
		Lease: 10 * time.Second,
	}
	mutate(&deps)
	return svcseal.NewSubmissions(deps)
}

func sealingCorrect(e *subEnv, svc *svcseal.Submissions, key string, of uuid.UUID, body sealing.SubmissionBody) (sealing.Submission, bool, error) {
	return svc.Correct(e.ctx, e.id, &write.Key{Value: key, Fingerprint: key}, e.tender, of, svcseal.CorrectionInput{SubmissionBody: body})
}

// sealingCorrectable is a Tender, Active, with one recorded main offer ready to be corrected.
func sealingCorrectable(t *testing.T) (*subEnv, sealing.Submission) {
	t.Helper()
	e := newSubEnv(t)
	e.activate(t)
	first, _, err := e.record("offer", e.offer())
	require.NoError(t, err)
	return e, first
}

func sealingCorrections(t *testing.T, tender, of uuid.UUID) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM submission_record WHERE tender_id = $1 AND corrects_submission_id = $2`,
		tender, of).Scan(&n))
	return n
}

func sealingCited(t *testing.T, version uuid.UUID) bool {
	t.Helper()
	var cited bool
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT cited FROM document_version WHERE id = $1`, version).Scan(&cited))
	return cited
}

func sealingRefused(t *testing.T, err error, code string, status int) {
	t.Helper()
	coded, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, code, coded.Code.Name())
	assert.Equal(t, status, coded.Code.Status())
}

// sealingRestricted makes the Tender of e restricted, with the grant check answering what check returns.
func sealingRestricted(t *testing.T, e *subEnv, check func() (access.Grant, error)) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true, shared_department_ids = '{}' WHERE id = $1`, e.tender)
	require.NoError(t, err)
	ctrl := gomock.NewController(t)
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().Check(gomock.Any(), e.id.TenantID, e.tender, e.id.UserID, gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, bool) (access.Grant, error) { return check() }).AnyTimes()
	depts := mocks.NewMockSystemDepartments(ctrl)
	depts.EXPECT().Resolve(gomock.Any(), e.id.TenantID).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	tenders := svclc.NewTenders(svclc.NewAccess(depts, grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(), e.writes, openCrypto{})
	e.lock.TenderAccess = svclc.NewGate(tenders)
}

func TestCorrectionRefusalsStoreNothing(t *testing.T) {
	type refusal struct {
		name    string
		arrange func(t *testing.T, e *subEnv) (sealing.Submission, svcseal.CorrectionInput)
		code    string
		status  int
	}
	// onOffer corrects a recorded main offer with the body of e.offer() changed by mutate.
	onOffer := func(mutate func(t *testing.T, e *subEnv, in *svcseal.CorrectionInput)) func(t *testing.T, e *subEnv) (sealing.Submission, svcseal.CorrectionInput) {
		return func(t *testing.T, e *subEnv) (sealing.Submission, svcseal.CorrectionInput) {
			e.activate(t)
			first, _, err := e.record("offer", e.offer())
			require.NoError(t, err)
			in := svcseal.CorrectionInput{SubmissionBody: e.offer()}
			mutate(t, e, &in)
			return first, in
		}
	}
	letterBody := func() sealing.SubmissionBody {
		return sealing.SubmissionBody{Kind: sealing.SubmissionClientLetter, Channel: "email", SentAt: time.Now().UTC()}
	}
	// onClarification corrects a clarification that issued one Register item with the body mutate builds from the item.
	onClarification := func(mutate func(t *testing.T, item uuid.UUID) []uuid.UUID) func(t *testing.T, e *subEnv) (sealing.Submission, svcseal.CorrectionInput) {
		return func(t *testing.T, e *subEnv) (sealing.Submission, svcseal.CorrectionInput) {
			item := e.question(t, "q-issued", "Which rate applies?")
			body := letterBody()
			body.Kind, body.RegisterItemIDs = sealing.SubmissionClarification, []uuid.UUID{item.ID}
			first, _, err := e.record("clarification", body)
			require.NoError(t, err)
			body.RegisterItemIDs = mutate(t, item.ID)
			return first, svcseal.CorrectionInput{SubmissionBody: body}
		}
	}
	technical, commercial := sealing.EnvelopeTechnical, sealing.EnvelopeCommercial
	missing := uuid.New()
	tests := []refusal{
		{"an envelope on a record that has none", onOffer(func(_ *testing.T, _ *subEnv, in *svcseal.CorrectionInput) {
			in.SameEnvelope = &technical
		}), "CORRECTION_MISMATCH", 422},
		{"a Package on a record that has none", onOffer(func(_ *testing.T, _ *subEnv, in *svcseal.CorrectionInput) {
			in.SamePackage = &missing
		}), "CORRECTION_MISMATCH", 422},
		{"a group on a record that has none", onOffer(func(_ *testing.T, _ *subEnv, in *svcseal.CorrectionInput) {
			in.SameGroup = &missing
		}), "CORRECTION_MISMATCH", 422},
		{"an envelope other than the record's", func(t *testing.T, e *subEnv) (sealing.Submission, svcseal.CorrectionInput) {
			e.activate(t)
			insertKey(t, e.id.TenantID, e.tender, 1, documents.KeyInformation{Fields: []documents.KeyField{{
				Key: sealing.FieldEnvelopes, Group: "submission", Outcome: documents.OutcomeFound, Provenance: documents.ProvenanceDocument,
				Verification: documents.Unverified, Extracts: []documents.Extract{}, Interpretation: map[string]any{"value": "two"}}}})
			group := uuid.New()
			body := e.offer()
			body.Envelope, body.GroupID = &technical, &group
			first, _, err := e.record("technical", body)
			require.NoError(t, err)
			return first, svcseal.CorrectionInput{SubmissionBody: e.offer(), SameEnvelope: &commercial}
		}, "CORRECTION_MISMATCH", 422},
		{"a group other than the record's", func(t *testing.T, e *subEnv) (sealing.Submission, svcseal.CorrectionInput) {
			e.activate(t)
			insertKey(t, e.id.TenantID, e.tender, 1, documents.KeyInformation{Fields: []documents.KeyField{{
				Key: sealing.FieldEnvelopes, Group: "submission", Outcome: documents.OutcomeFound, Provenance: documents.ProvenanceDocument,
				Verification: documents.Unverified, Extracts: []documents.Extract{}, Interpretation: map[string]any{"value": "two"}}}})
			group := uuid.New()
			body := e.offer()
			body.Envelope, body.GroupID = &technical, &group
			first, _, err := e.record("technical", body)
			require.NoError(t, err)
			return first, svcseal.CorrectionInput{SubmissionBody: e.offer(), SameGroup: &missing}
		}, "CORRECTION_MISMATCH", 422},
		{"a Package on a record that has none", onOffer(func(_ *testing.T, _ *subEnv, in *svcseal.CorrectionInput) {
			in.SamePackage = &missing
		}), "CORRECTION_MISMATCH", 422},
		{"an attachment that does not exist", onOffer(func(_ *testing.T, _ *subEnv, in *svcseal.CorrectionInput) {
			in.AttachmentVersions = []uuid.UUID{missing}
		}), "SUBMISSION_REFERENCE_INVALID", 422},
		{"a proof that does not exist", onOffer(func(_ *testing.T, _ *subEnv, in *svcseal.CorrectionInput) {
			in.ProofDocumentVersion = &missing
		}), "SUBMISSION_REFERENCE_INVALID", 422},
		{"a document that was deleted", onOffer(func(t *testing.T, e *subEnv, in *svcseal.CorrectionInput) {
			deleted := e.document(t, "unknown")
			_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET deleted_at = now(), deleted_reason = 'person', purge_due_at = now() + interval '30 days' WHERE id = $1`, deleted)
			require.NoError(t, err)
			in.AboutDocumentVersion = &deleted
		}), "SUBMISSION_REFERENCE_INVALID", 422},
		{"a document of another Tender", onOffer(func(t *testing.T, _ *subEnv, in *svcseal.CorrectionInput) {
			foreign := newSubEnv(t).document(t, "unknown")
			in.AttachmentVersions = []uuid.UUID{foreign}
		}), "SUBMISSION_REFERENCE_INVALID", 422},
		{"a proof without the proof of delivery role", onOffer(func(t *testing.T, e *subEnv, in *svcseal.CorrectionInput) {
			other := e.document(t, "unknown")
			in.ProofDocumentVersion = &other
		}), "SUBMISSION_REFERENCE_INVALID", 422},
		{"a clarification with no items", onClarification(func(*testing.T, uuid.UUID) []uuid.UUID { return nil }), "SUBMISSION_REFERENCE_INVALID", 422},
		{"a clarification naming an item that does not exist", onClarification(func(*testing.T, uuid.UUID) []uuid.UUID { return []uuid.UUID{missing} }),
			"SUBMISSION_REFERENCE_INVALID", 422},
		{"a clarification naming an item of another Tender", onClarification(func(t *testing.T, item uuid.UUID) []uuid.UUID {
			return []uuid.UUID{item, newSubEnv(t).question(t, "q-foreign", "Which rate applies?").ID}
		}), "SUBMISSION_REFERENCE_INVALID", 422},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newSubEnv(t)
			first, in := tt.arrange(t, e)
			objects := len(e.sealed.objects)

			_, _, err := e.submissions.Correct(e.ctx, e.id, &write.Key{Value: "refused", Fingerprint: "refused"}, e.tender, first.ID, in)
			sealingRefused(t, err, tt.code, tt.status)
			assert.Len(t, e.sealed.objects, objects, "a refused correction stores nothing")
			assert.Zero(t, sealingCorrections(t, e.tender, first.ID), "and writes no record")
		})
	}
}

func TestCorrectionOfAClarificationRestatesItsIssuedItems(t *testing.T) {
	e := newSubEnv(t)
	item := e.question(t, "q-issued", "Which rate applies?")
	body := sealing.SubmissionBody{Kind: sealing.SubmissionClarification, Channel: "email", SentAt: time.Now().UTC(), RegisterItemIDs: []uuid.UUID{item.ID}}
	first, _, err := e.record("clarification", body)
	require.NoError(t, err)

	body.Channel = "portal"
	got, replayed, err := e.correct("fix", first.ID, svcseal.CorrectionInput{SubmissionBody: body})
	require.NoError(t, err, "a correction restates the items its record issued (§7.4.15 step 12)")
	assert.False(t, replayed)
	assert.Equal(t, first.ID, *got.CorrectsID)
	assert.Equal(t, []any{item.ID.String()}, e.open(t, got)["register_items"])
	var state string
	var by uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text, issued_in_submission_id FROM clarification_item WHERE id = $1`, item.ID).Scan(&state, &by))
	assert.Equal(t, "issued", state)
	assert.Equal(t, first.ID, by, "the item stays issued by the record it was issued in")
	assert.Equal(t, 1, countOf(outboxTypes(t, e.tender.String()), "TenderClarificationIssued"), "a correction issues no item again")
}

func TestCorrectionOfAClientLetterMarksItsAddendumSuppliedAgain(t *testing.T) {
	e := newSubEnv(t)
	addendum := e.document(t, documents.RoleAddendum)
	letter := sealing.SubmissionBody{Kind: sealing.SubmissionClientLetter, Channel: "email", SentAt: time.Now().UTC(), AboutDocumentVersion: &addendum}
	first, _, err := e.record("letter", letter)
	require.NoError(t, err)
	marked := func() int { return countOf(entryTypes(t, e.tender), documents.EntryReturnableMark) }
	require.Equal(t, 1, marked())
	_, err = admin(t).Exec(context.Background(), `UPDATE document_version SET addendum_acknowledged_mark = 'not_applicable' WHERE id = $1`, addendum)
	require.NoError(t, err)

	got, _, err := e.correct("fix", first.ID, svcseal.CorrectionInput{SubmissionBody: letter})
	require.NoError(t, err)
	assert.Equal(t, first.ID, *got.CorrectsID)
	mark, by, at := addendumMark(t, addendum)
	require.NotNil(t, mark)
	assert.Equal(t, documents.ReturnableSupplied, *mark, "the correction marks the addendum supplied again (§7.4.15 step 20)")
	require.NotNil(t, by)
	assert.Equal(t, e.id.UserID, *by)
	assert.NotNil(t, at)
	assert.Equal(t, 2, marked(), "and the mark has its evidence entry")
}

func TestCorrectionWithARepeatedKeyAnswersTheFirstCorrection(t *testing.T) {
	e, first := sealingCorrectable(t)
	fixed := e.offer()
	fixed.Channel, fixed.ProofKind = "email", proofKindPtr(sealing.ProofEmailWithReceipt)
	in := svcseal.CorrectionInput{SubmissionBody: fixed}
	got, replayed, err := e.correct("repeat", first.ID, in)
	require.NoError(t, err)
	require.False(t, replayed)
	objects, signs, entries := len(e.sealed.objects), e.stamps.signs, len(entryTypes(t, e.tender))

	again, replayed, err := e.correct("repeat", first.ID, in)
	require.NoError(t, err)
	assert.True(t, replayed, "a repeated key answers the first correction (§10.3 rule 8)")
	assert.Equal(t, got.ID, again.ID)
	assert.Equal(t, first.ID, *again.CorrectsID)
	assert.Equal(t, 1, sealingCorrections(t, e.tender, first.ID), "no second record")
	assert.Len(t, e.sealed.objects, objects)
	assert.Equal(t, signs, e.stamps.signs, "and nothing is signed again")
	assert.Len(t, entryTypes(t, e.tender), entries)
}

func TestCorrectionOnATenderTheGrantRefuses(t *testing.T) {
	tests := []struct {
		name   string
		grant  access.Grant
		err    error
		code   string
		status int
	}{
		{"a grant below edit level", access.Grant{Level: access.LevelView}, nil, "GRANT_LEVEL_INSUFFICIENT", 403},
		{"no grant", access.Grant{}, nil, "TENDER_NOT_FOUND", 404},
		{"a grant list that is unavailable", access.Grant{}, errcode.New(errcode.TenderACLUnavailable, ""), "TENDER_ACL_UNAVAILABLE", 503},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, first := sealingCorrectable(t)
			sealingRestricted(t, e, func() (access.Grant, error) { return tt.grant, tt.err })
			objects := len(e.sealed.objects)

			_, _, err := e.correct("restricted", first.ID, svcseal.CorrectionInput{SubmissionBody: e.offer()})
			sealingRefused(t, err, tt.code, tt.status)
			assert.Len(t, e.sealed.objects, objects, "a refused correction stores nothing")
			assert.Zero(t, sealingCorrections(t, e.tender, first.ID))
		})
	}
}

func TestCorrectionReplayOnATenderNoLongerVisibleIsNotFound(t *testing.T) {
	e, first := sealingCorrectable(t)
	in := svcseal.CorrectionInput{SubmissionBody: e.offer()}
	got, _, err := e.correct("repeat", first.ID, in)
	require.NoError(t, err)
	held := access.Grant{Level: access.LevelView}
	sealingRestricted(t, e, func() (access.Grant, error) { return held, nil })

	again, replayed, err := e.correct("repeat", first.ID, in)
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, got.ID, again.ID, "a caller who still sees the Tender gets the first answer")

	held = access.Grant{}
	_, _, err = e.correct("repeat", first.ID, in)
	sealingRefused(t, err, "TENDER_NOT_FOUND", 404)
}

func TestCorrectionAfterALostLeaseReusesTheStoredObject(t *testing.T) {
	e, first := sealingCorrectable(t)
	id := svcseal.SubmissionRecordID(e.id.TenantID, &write.Key{Value: "lost", Fingerprint: "lost"})
	objectKey := "tenants/" + e.id.TenantID.String() + "/submissions/" + id.String() + "/record.json"
	stored := []byte("sealed by an attempt that lost its lease")
	plainSum := sha256.Sum256([]byte("the record before encryption"))
	plainHash := hex.EncodeToString(plainSum[:])
	require.NoError(t, e.sealed.PutSealed(context.Background(), objectKey, stored, time.Now().AddDate(10, 0, 0),
		map[string]string{"key-version": "5", "sealed-at": "2026-12-04T09:00:00Z", "sealed-hash": plainHash}))
	_, err := admin(t).Exec(context.Background(), `INSERT INTO idempotency_key (tenant_id, idempotency_key, fingerprint, lease_until, expires_at)
		VALUES ($1, 'lost', 'lost', now() - interval '1 hour', now() + interval '1 day')`, e.id.TenantID)
	require.NoError(t, err)
	objects, signs := len(e.sealed.objects), e.stamps.signs

	got, replayed, err := e.correct("lost", first.ID, svcseal.CorrectionInput{SubmissionBody: e.offer()})
	require.NoError(t, err)
	assert.False(t, replayed)
	assert.Equal(t, id, got.ID, "the record id is the key's, so the retry finds the object")
	assert.Equal(t, first.ID, *got.CorrectsID)
	assert.Equal(t, plainHash, got.SealedHash, "the stored object is reused with the hash its metadata carries (§7.4.15 step 14)")
	assert.Equal(t, 5, got.SealKeyVersion)
	assert.Equal(t, signs, e.stamps.signs, "the record is not signed again")
	assert.Len(t, e.sealed.objects, objects)
	assert.Equal(t, stored, e.sealed.objects[objectKey], "and the stored object is not replaced")
}

func TestCorrectionWhileTheSameKeyIsStillStoringIsRefused(t *testing.T) {
	e, first := sealingCorrectable(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var unblock sync.Once
	free := func() { unblock.Do(func() { close(release) }) }
	t.Cleanup(free)
	bucket := &sealingBucket{subSealed: e.sealed, beforePut: func(n int32) {
		if n != 1 {
			return
		}
		close(entered)
		select {
		case <-release:
		case <-time.After(30 * time.Second):
		}
	}}
	// The lease outlasts the test, so the second request meets a live lease whatever the machine's speed.
	svc := sealingSubmissions(t, e, func(d *svcseal.SubmissionDeps) { d.Sealed = bucket; d.Lease = 10 * time.Minute })
	fixed := e.offer()
	fixed.Channel, fixed.ProofKind = "email", proofKindPtr(sealing.ProofEmailWithReceipt)
	type outcome struct {
		got sealing.Submission
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		got, _, err := sealingCorrect(e, svc, "inflight", first.ID, fixed)
		done <- outcome{got, err}
	}()
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		free()
		<-done
		require.Fail(t, "the first correction never reached the object store")
	}

	_, _, err := sealingCorrect(e, svc, "inflight", first.ID, fixed)
	sealingRefused(t, err, "IDEMPOTENCY_KEY_IN_FLIGHT", 409)
	assert.EqualValues(t, 1, bucket.puts.Load(), "the second request stored nothing")
	assert.Zero(t, sealingCorrections(t, e.tender, first.ID), "and the first has not committed yet")

	free()
	select {
	case res := <-done:
		require.NoError(t, res.err)
		assert.Equal(t, first.ID, *res.got.CorrectsID)
	case <-time.After(30 * time.Second):
		require.Fail(t, "the first correction never finished")
	}
	assert.Equal(t, 1, sealingCorrections(t, e.tender, first.ID))
}

func TestCorrectionReturnsTheDependencyFailureOfTheSealedRecordBuild(t *testing.T) {
	storeDown := errors.New("the object store refused the call")
	tests := []struct {
		name   string
		mutate func(d *svcseal.SubmissionDeps, b *sealingBucket)
		code   string
		status int
	}{
		{"the signing service is unavailable", func(d *svcseal.SubmissionDeps, _ *sealingBucket) {
			d.Sealer = newRecordSealer(sealingSigner{err: errcode.New(errcode.SealingUnavailable, "")}, decisionStamps{})
		}, "SEALING_UNAVAILABLE", 503},
		{"the timestamp service is unavailable", func(d *svcseal.SubmissionDeps, _ *sealingBucket) {
			d.Sealer = newRecordSealer(&decisionKeys{}, sealingStamper{err: errcode.New(errcode.TimestampUnavailable, "")})
		}, "TIMESTAMP_UNAVAILABLE", 503},
		{"the object store put fails", func(_ *svcseal.SubmissionDeps, b *sealingBucket) {
			b.putErr = storeDown
		}, "OBJECT_STORE_UNAVAILABLE", 503},
		{"the object store read-back fails", func(_ *svcseal.SubmissionDeps, b *sealingBucket) {
			b.putErr, b.getErr = port.ErrObjectExists, storeDown
		}, "OBJECT_STORE_UNAVAILABLE", 503},
		{"the object store put fails with a code of its own", func(_ *svcseal.SubmissionDeps, b *sealingBucket) {
			b.putErr = errcode.New(errcode.EncryptionUnavailable, "")
		}, "ENCRYPTION_UNAVAILABLE", 503},
		{"the object store read-back fails with a code of its own", func(_ *svcseal.SubmissionDeps, b *sealingBucket) {
			b.putErr, b.getErr = port.ErrObjectExists, errcode.New(errcode.SealingUnavailable, "")
		}, "SEALING_UNAVAILABLE", 503},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, first := sealingCorrectable(t)
			bucket := &sealingBucket{subSealed: e.sealed}
			svc := sealingSubmissions(t, e, func(d *svcseal.SubmissionDeps) {
				d.Sealed = bucket
				tt.mutate(d, bucket)
			})
			objects := len(e.sealed.objects)

			_, _, err := sealingCorrect(e, svc, "down", first.ID, e.offer())
			sealingRefused(t, err, tt.code, tt.status)
			assert.Len(t, e.sealed.objects, objects, "nothing was stored")
			assert.Zero(t, sealingCorrections(t, e.tender, first.ID), "and no record was written")
		})
	}
}

func TestCorrectionMarksEveryNamedDocumentVersionCited(t *testing.T) {
	e, first := sealingCorrectable(t)
	proof, about := e.document(t, sealing.RoleProofOfDelivery), e.document(t, "unknown")
	attached, untouched := e.document(t, "unknown"), e.document(t, "unknown")
	for _, v := range []uuid.UUID{proof, about, attached, untouched} {
		require.False(t, sealingCited(t, v))
	}
	fixed := e.offer()
	fixed.ProofDocumentVersion, fixed.AboutDocumentVersion, fixed.AttachmentVersions = &proof, &about, []uuid.UUID{attached}

	_, _, err := e.correct("cite", first.ID, svcseal.CorrectionInput{SubmissionBody: fixed})
	require.NoError(t, err)
	assert.True(t, sealingCited(t, proof), "the proof is cited (§7.4.15 step 20)")
	assert.True(t, sealingCited(t, about), "the document the record is about is cited")
	assert.True(t, sealingCited(t, attached), "an attachment is cited")
	assert.False(t, sealingCited(t, untouched), "a document no record names is not")
}

// subPlaces are the places of a Submission record that name a document (§7.2.22 step 18).
var subPlaces = map[string]func(t *testing.T, e *subEnv, b *sealing.SubmissionBody) uuid.UUID{
	"proof": func(t *testing.T, e *subEnv, b *sealing.SubmissionBody) uuid.UUID {
		id := e.document(t, sealing.RoleProofOfDelivery)
		b.ProofDocumentVersion = &id
		return id
	},
	"attachment": func(t *testing.T, e *subEnv, b *sealing.SubmissionBody) uuid.UUID {
		id := e.document(t, "unknown")
		b.AttachmentVersions = []uuid.UUID{id}
		return id
	},
	"addendum": func(t *testing.T, e *subEnv, b *sealing.SubmissionBody) uuid.UUID {
		id := e.document(t, documents.RoleAddendum)
		b.AboutDocumentVersion = &id
		return id
	},
}

func TestRecordSubmissionTakesOnlyCleanDocuments(t *testing.T) {
	for state, code := range uncleanStates {
		for place, name := range subPlaces {
			t.Run(state+" "+place, func(t *testing.T) {
				e := newSubEnv(t)
				e.activate(t)
				body := e.offer()
				setScan(t, name(t, e, &body), state)

				_, _, err := e.record("unclean", body)

				assert.Equal(t, code, codeName(t, err))
				assert.Zero(t, sealingRecords(t, e.tender))
				assert.Empty(t, e.sealed.objects, "nothing is sealed")
				assert.Zero(t, e.stamps.signs)
			})
		}
	}
}

func TestRecordSubmissionRefusesADocumentBlockedAfterItsFirstCheck(t *testing.T) {
	e := newSubEnv(t)
	e.activate(t)
	e.lock.before = func() { setScan(t, e.proof, "infected") }

	_, _, err := e.record("raced", e.offer())

	assert.Equal(t, "DOCUMENT_BLOCKED", codeName(t, err))
	assert.Nil(t, e.lock.before, "the verdict landed inside the recording")
	assert.Zero(t, sealingRecords(t, e.tender))
	assert.False(t, sealingCited(t, e.proof))
}

func TestCorrectSubmissionTakesOnlyCleanDocuments(t *testing.T) {
	for state, code := range uncleanStates {
		t.Run(state, func(t *testing.T) {
			e, first := sealingCorrectable(t)
			fixed, stored := e.offer(), len(e.sealed.objects)
			setScan(t, subPlaces["attachment"](t, e, &fixed), state)

			_, _, err := e.correct("unclean", first.ID, svcseal.CorrectionInput{SubmissionBody: fixed})

			assert.Equal(t, code, codeName(t, err))
			assert.Equal(t, 1, sealingRecords(t, e.tender))
			assert.Len(t, e.sealed.objects, stored, "nothing more is sealed")
		})
	}
}

func TestIssuePackageTakesOnlyCleanDocuments(t *testing.T) {
	for state, code := range uncleanStates {
		t.Run(state, func(t *testing.T) {
			e := newSubEnv(t)
			e.activate(t)
			e.packages.vendors = []uuid.UUID{uuid.New()}
			body := subIssueBody(uuid.New())
			setScan(t, subPlaces["attachment"](t, e, &body), state)

			_, _, err := e.issue("issue", sealingPackage(t, e, 31), body)

			assert.Equal(t, code, codeName(t, err))
			assert.Empty(t, e.sealed.objects)
			assert.Empty(t, e.packages.applied)
		})
	}
}

// sealingNoDepartments fails a test that reads the working departments of a Tender, as a restricted Tender must not.
type sealingNoDepartments struct {
	*lockHook
	t *testing.T
}

func (s sealingNoDepartments) WorkingDepartments(context.Context, uuid.UUID, uuid.UUID) ([]uuid.UUID, error) {
	s.t.Error("a restricted Tender's event recipients read no department (§6.2.4.3)")
	return nil, errors.New("departments read")
}

func sealingRecords(t *testing.T, tender uuid.UUID) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM submission_record WHERE tender_id = $1`, tender).Scan(&n))
	return n
}

func sealingLetter() sealing.SubmissionBody {
	return sealing.SubmissionBody{Kind: sealing.SubmissionClientLetter, Channel: "email", SentAt: time.Now().UTC()}
}

func TestRecord_RevisedSubmissionNamedOnAnotherKind_AnswersReferenceInvalidAndStoresNothing(t *testing.T) {
	e := newSubEnv(t)
	e.activate(t)
	for name, body := range map[string]sealing.SubmissionBody{"a main offer": e.offer(), "a client letter": sealingLetter()} {
		revises := uuid.New()
		body.RevisesID = &revises
		_, _, err := e.record("revises-"+name, body)
		assert.Equal(t, "SUBMISSION_REFERENCE_INVALID", codeName(t, err), name+" names no revised record (§7.4.15)")
	}
	assert.Empty(t, e.sealed.objects, "a refused record stores no object")
	assert.Zero(t, sealingRecords(t, e.tender))
}

func TestRecord_ChangedBodyUnderAKeyReleasedByARefusal_StoresItsOwnObject(t *testing.T) {
	e := newSubEnv(t)
	e.activate(t)
	setState := func(state string) {
		_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = $2::tender_state WHERE id = $1`, e.tender, state)
		require.NoError(t, err)
	}
	e.lock.before = func() { setState("on_hold") }
	first := e.offer()
	_, _, err := e.submissions.Record(e.ctx, e.id, &write.Key{Value: "released", Fingerprint: "body-a"}, e.tender, first)
	require.Equal(t, "SUBMISSION_NOT_ALLOWED_IN_STATE", codeName(t, err), "the lock-time check refuses and releases the key")
	require.Len(t, e.sealed.objects, 1, "the first body's object was stored before the refusal")
	setState("active")

	changed := e.offer()
	changed.Channel, changed.ProofKind = "email", proofKindPtr(sealing.ProofEmailWithReceipt)
	got, _, err := e.submissions.Record(e.ctx, e.id, &write.Key{Value: "released", Fingerprint: "body-b"}, e.tender, changed)
	require.NoError(t, err)
	assert.Len(t, e.sealed.objects, 2, "the changed body is sealed under an object of its own")
	assert.Equal(t, "email", e.open(t, got)["channel"], "the stored hash and object describe the record that was recorded")
}

func TestRecordOnARestrictedTenderNamesTheIssuerAndTheBDOwnerOnly(t *testing.T) {
	other := uuid.New()
	user := func(id uuid.UUID) map[string]string { return map[string]string{"kind": "user", "id": id.String()} }
	tests := []struct {
		name    string
		bdOwner func(issuer uuid.UUID) *uuid.UUID
		want    func(issuer uuid.UUID) []map[string]string
	}{
		{"a business-development owner other than the issuer", func(uuid.UUID) *uuid.UUID { return &other },
			func(issuer uuid.UUID) []map[string]string { return []map[string]string{user(issuer), user(other)} }},
		{"the issuer as business-development owner", func(issuer uuid.UUID) *uuid.UUID { return &issuer },
			func(issuer uuid.UUID) []map[string]string { return []map[string]string{user(issuer)} }},
		{"no business-development owner", func(uuid.UUID) *uuid.UUID { return nil },
			func(issuer uuid.UUID) []map[string]string { return []map[string]string{user(issuer)} }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newSubEnv(t)
			sealingRestricted(t, e, func() (access.Grant, error) { return access.Grant{Level: access.LevelEdit}, nil })
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET bd_owner_user_id = $2 WHERE id = $1`, e.tender, tt.bdOwner(e.id.UserID))
			require.NoError(t, err)
			svc := sealingSubmissions(t, e, func(d *svcseal.SubmissionDeps) { d.Tenders = sealingNoDepartments{lockHook: e.lock, t: t} })

			_, _, err = svc.Record(e.ctx, e.id, &write.Key{Value: "restricted", Fingerprint: "restricted"}, e.tender, sealingLetter())
			require.NoError(t, err)
			assert.ElementsMatch(t, tt.want(e.id.UserID), eventRecipients(t, e.tender, "TenderSubmissionIssued"), "§6.2.4.3")
		})
	}
}

func TestRecordOnATenderTheGrantRefuses(t *testing.T) {
	tests := []struct {
		name   string
		grant  access.Grant
		code   string
		status int
	}{
		{"a grant below edit level", access.Grant{Level: access.LevelView}, "GRANT_LEVEL_INSUFFICIENT", 403},
		{"no grant", access.Grant{}, "TENDER_NOT_FOUND", 404},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newSubEnv(t)
			sealingRestricted(t, e, func() (access.Grant, error) { return tt.grant, nil })

			_, _, err := e.record("restricted", sealingLetter())
			sealingRefused(t, err, tt.code, tt.status)
			assert.Empty(t, e.sealed.objects, "a refused record stores nothing")
			assert.Zero(t, sealingRecords(t, e.tender))
		})
	}
}

func TestRecordWithAKeyAnotherBodyUsedIsRefused(t *testing.T) {
	e := newSubEnv(t)
	_, _, err := e.submissions.Record(e.ctx, e.id, &write.Key{Value: "reused", Fingerprint: "first body"}, e.tender, sealingLetter())
	require.NoError(t, err)
	objects, signs := len(e.sealed.objects), e.stamps.signs

	_, _, err = e.submissions.Record(e.ctx, e.id, &write.Key{Value: "reused", Fingerprint: "another body"}, e.tender, sealingLetter())
	sealingRefused(t, err, "IDEMPOTENCY_KEY_REUSED", 422)
	assert.Len(t, e.sealed.objects, objects, "nothing is stored")
	assert.Equal(t, signs, e.stamps.signs, "and nothing is signed")
	assert.Equal(t, 1, sealingRecords(t, e.tender), "the first record stands")
}

func TestRecordReplayIsAuthorisedLikeAReadOfTheTender(t *testing.T) {
	e := newSubEnv(t)
	got, _, err := e.record("replay", sealingLetter())
	require.NoError(t, err)
	held := access.Grant{Level: access.LevelView}
	sealingRestricted(t, e, func() (access.Grant, error) { return held, nil })

	again, replayed, err := e.record("replay", sealingLetter())
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, got.ID, again.ID, "a caller who still sees the Tender gets the first answer (§10.3 rule 8)")

	held = access.Grant{}
	_, _, err = e.record("replay", sealingLetter())
	sealingRefused(t, err, "TENDER_NOT_FOUND", 404)
}

func TestRecordReplayOfARecordOfAnotherTenderIsNotFound(t *testing.T) {
	e := newSubEnv(t)
	got, _, err := e.record("elsewhere", sealingLetter())
	require.NoError(t, err)
	other := uuid.New()
	require.NoError(t, insertTender(e.ctx, tenantPool(t, postgres.RoleApp), other, e.id.TenantID))

	_, _, err = e.submissions.Record(e.ctx, e.id, &write.Key{Value: "elsewhere", Fingerprint: "elsewhere"}, other, sealingLetter())
	sealingRefused(t, err, "SUBMISSION_NOT_FOUND", 404)
	assert.Equal(t, 1, sealingRecords(t, e.tender))
	assert.Zero(t, sealingRecords(t, other))
	read, err := e.submissions.Get(e.ctx, e.id, e.tender, got.ID)
	require.NoError(t, err)
	assert.Equal(t, got.ID, read.ID, "and it is still read through its own Tender")
}

func TestRecordWhileTheSameKeyIsStillStoringIsRefused(t *testing.T) {
	e := newSubEnv(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var unblock sync.Once
	free := func() { unblock.Do(func() { close(release) }) }
	t.Cleanup(free)
	bucket := &sealingBucket{subSealed: e.sealed, beforePut: func(n int32) {
		if n != 1 {
			return
		}
		close(entered)
		select {
		case <-release:
		case <-time.After(30 * time.Second):
		}
	}}
	// The lease outlasts the test, so the second request meets a live lease whatever the machine's speed.
	svc := sealingSubmissions(t, e, func(d *svcseal.SubmissionDeps) { d.Sealed = bucket; d.Lease = 10 * time.Minute })
	record := func() (sealing.Submission, bool, error) {
		return svc.Record(e.ctx, e.id, &write.Key{Value: "inflight", Fingerprint: "inflight"}, e.tender, sealingLetter())
	}
	type outcome struct {
		got sealing.Submission
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		got, _, err := record()
		done <- outcome{got, err}
	}()
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		free()
		<-done
		require.Fail(t, "the first record never reached the object store")
	}

	_, _, err := record()
	sealingRefused(t, err, "IDEMPOTENCY_KEY_IN_FLIGHT", 409)
	assert.EqualValues(t, 1, bucket.puts.Load(), "the second request stored nothing")
	assert.Zero(t, sealingRecords(t, e.tender), "and the first has not committed yet")

	free()
	select {
	case res := <-done:
		require.NoError(t, res.err)
		assert.Equal(t, sealing.SubmissionClientLetter, res.got.Kind)
	case <-time.After(30 * time.Second):
		require.Fail(t, "the first record never finished")
	}
	assert.Equal(t, 1, sealingRecords(t, e.tender))
}

func TestRecordReturnsTheDependencyFailureOfTheSealedRecordBuild(t *testing.T) {
	storeDown := errors.New("the object store refused the call")
	tests := []struct {
		name   string
		mutate func(d *svcseal.SubmissionDeps, b *sealingBucket)
		code   string
	}{
		{"the signing service is unavailable", func(d *svcseal.SubmissionDeps, _ *sealingBucket) {
			d.Sealer = newRecordSealer(sealingSigner{err: errcode.New(errcode.SealingUnavailable, "")}, decisionStamps{})
		}, "SEALING_UNAVAILABLE"},
		{"the timestamp service is unavailable", func(d *svcseal.SubmissionDeps, _ *sealingBucket) {
			d.Sealer = newRecordSealer(&decisionKeys{}, sealingStamper{err: errcode.New(errcode.TimestampUnavailable, "")})
		}, "TIMESTAMP_UNAVAILABLE"},
		{"the data key is one that cannot seal", func(d *svcseal.SubmissionDeps, _ *sealingBucket) {
			d.RecordKeys = closedKeys{newKeyBook(t)}
		}, "ENCRYPTION_UNAVAILABLE"},
		{"the read-back of an existing object fails", func(_ *svcseal.SubmissionDeps, b *sealingBucket) {
			b.putErr, b.getErr = port.ErrObjectExists, storeDown
		}, "OBJECT_STORE_UNAVAILABLE"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newSubEnv(t)
			bucket := &sealingBucket{subSealed: e.sealed}
			svc := sealingSubmissions(t, e, func(d *svcseal.SubmissionDeps) {
				d.Sealed = bucket
				tt.mutate(d, bucket)
			})

			_, _, err := svc.Record(e.ctx, e.id, &write.Key{Value: "down", Fingerprint: "down"}, e.tender, sealingLetter())
			sealingRefused(t, err, tt.code, 503)
			assert.Empty(t, e.sealed.objects, "nothing was stored")
			assert.Zero(t, sealingRecords(t, e.tender), "and no record was written")
		})
	}
}

func TestRecordWithAnExistingObjectLackingItsMetadataAnswersInternalError(t *testing.T) {
	tests := []struct {
		name string
		meta map[string]string
	}{
		{"no metadata", nil},
		{"no key version", map[string]string{"sealed-at": "2026-12-04T09:00:00Z", "sealed-hash": "h"}},
		{"no sealed time", map[string]string{"key-version": "5", "sealed-hash": "h"}},
		{"no hash", map[string]string{"key-version": "5", "sealed-at": "2026-12-04T09:00:00Z"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newSubEnv(t)
			id := svcseal.SubmissionRecordID(e.id.TenantID, &write.Key{Value: "corrupt", Fingerprint: "corrupt"})
			objectKey := "tenants/" + e.id.TenantID.String() + "/submissions/" + id.String() + "/record.json"
			require.NoError(t, e.sealed.PutSealed(context.Background(), objectKey, []byte("an object of a lost attempt"), time.Now().AddDate(10, 0, 0), tt.meta))

			_, _, err := e.record("corrupt", sealingLetter())
			sealingRefused(t, err, "INTERNAL_ERROR", 500)
			assert.Zero(t, sealingRecords(t, e.tender), "no record is written over an object that cannot be read back")
			assert.Len(t, e.sealed.objects, 1, "and the stored object is left as it was")
		})
	}
}

func TestSubmissionReadByACallerWhoSeesTheTender(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, e *subEnv) identity.Identity
	}{
		{"a live view grant on a restricted Tender", func(t *testing.T, e *subEnv) identity.Identity {
			sealingRestricted(t, e, func() (access.Grant, error) { return access.Grant{Level: access.LevelView}, nil })
			return e.id
		}},
		{"a shared department of an unrestricted Tender", func(_ *testing.T, e *subEnv) identity.Identity { return e.outsider }},
		{"a Tender in a closed state", func(t *testing.T, e *subEnv) identity.Identity {
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = 'lost' WHERE id = $1`, e.tender)
			require.NoError(t, err)
			return e.id
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newSubEnv(t)
			rec, _, err := e.record("read", sealingLetter())
			require.NoError(t, err)
			caller := tt.setup(t, e)

			got, err := e.submissions.Get(e.ctx, caller, e.tender, rec.ID)
			require.NoError(t, err)
			assert.Equal(t, rec.ID, got.ID)
			assert.Equal(t, e.tender, got.TenderID)
			assert.Equal(t, rec.SealedHash, got.SealedHash)
		})
	}
}

func TestSubmissionReadRefusedByTheTenderAccessCheck(t *testing.T) {
	tests := []struct {
		name   string
		setup  func(t *testing.T, e *subEnv) identity.Identity
		code   string
		status int
	}{
		{"a restricted Tender and no grant", func(t *testing.T, e *subEnv) identity.Identity {
			sealingRestricted(t, e, func() (access.Grant, error) { return access.Grant{}, nil })
			return e.id
		}, "TENDER_NOT_FOUND", 404},
		{"an unrestricted Tender and a caller with no standing on it", func(_ *testing.T, e *subEnv) identity.Identity {
			return identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{uuid.New(): identity.LevelApprover}}
		}, "TENDER_NOT_FOUND", 404},
		{"a grant list that is unavailable", func(t *testing.T, e *subEnv) identity.Identity {
			sealingRestricted(t, e, func() (access.Grant, error) { return access.Grant{}, errcode.New(errcode.TenderACLUnavailable, "") })
			return e.id
		}, "TENDER_ACL_UNAVAILABLE", 503},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newSubEnv(t)
			rec, _, err := e.record("read", sealingLetter())
			require.NoError(t, err)
			caller := tt.setup(t, e)

			_, err = e.submissions.Get(e.ctx, caller, e.tender, rec.ID)
			sealingRefused(t, err, tt.code, tt.status)
			assert.Len(t, e.sealed.objects, 1, "a refused read changes nothing")
		})
	}
}

func TestSubmissionReadOfARecordOfAnotherTenderOfTheTenantIsNotFound(t *testing.T) {
	e := newSubEnv(t)
	rec, _, err := e.record("read", sealingLetter())
	require.NoError(t, err)
	other := uuid.New()
	require.NoError(t, insertTender(e.ctx, tenantPool(t, postgres.RoleApp), other, e.id.TenantID))

	_, err = e.submissions.Get(e.ctx, e.id, other, rec.ID)
	sealingRefused(t, err, "SUBMISSION_NOT_FOUND", 404)
	read, err := e.submissions.Get(e.ctx, e.id, e.tender, rec.ID)
	require.NoError(t, err)
	assert.Equal(t, rec.ID, read.ID, "and it is still read through its own Tender")
}

func TestSubmissionsList_RecordsSharingOneSentTime_PageByIDDescendingWithoutGaps(t *testing.T) {
	e := newSubEnv(t)
	tie := time.Now().UTC().Truncate(time.Second)
	newer := insertSubmission(t, e.id.TenantID, e.tender, "client_letter", tie.Add(time.Minute))
	older := insertSubmission(t, e.id.TenantID, e.tender, "client_letter", tie.Add(-time.Minute))
	var tied []uuid.UUID
	for range 5 {
		tied = append(tied, insertSubmission(t, e.id.TenantID, e.tender, "client_letter", tie))
	}

	var got []uuid.UUID
	var after *sealing.Submission
	for pages := 0; ; pages++ {
		require.Less(t, pages, 10, "the paging ends")
		page, more, err := e.submissions.List(e.ctx, e.id, e.tender, sealing.SubmissionFilter{Limit: 2, After: after})
		require.NoError(t, err)
		for _, r := range page {
			got = append(got, r.ID)
		}
		if !more {
			break
		}
		after = &page[len(page)-1]
	}

	require.Len(t, got, 7, "no record is skipped or repeated across the pages")
	assert.Equal(t, newer, got[0])
	assert.Equal(t, older, got[6])
	assert.ElementsMatch(t, tied, got[1:6])
	for i := 1; i < 5; i++ {
		assert.Positive(t, bytes.Compare(got[i][:], got[i+1][:]), "the tied records run by id, newest id first")
	}
}

// sealingPackage stores a Package of the Tender at the ordinal.
func sealingPackage(t *testing.T, e *subEnv, ordinal int) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO package (id, tenant_id, tender_id, ordinal, name, owning_department_id)
		VALUES ($1, $2, $3, $4, 'pkg', $5)`, id, e.id.TenantID, e.tender, ordinal, uuid.New())
	require.NoError(t, err)
	return id
}

// sealingVendorPackageRecord stores a vendor package record of the package, the one kind that names a Package in the first release phase.
func sealingVendorPackageRecord(t *testing.T, e *subEnv, pkg uuid.UUID) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO submission_record (id, tenant_id, tender_id, kind, channel, sent_at,
		issued_by_subject_id, package_id, sealed_object_key, sealed_hash, seal_key_version, sealed_at)
		VALUES ($1, $2, $3, 'vendor_package', 'email', now(), $4, $5, 'k', 'h', 1, now())`, id, e.id.TenantID, e.tender, uuid.New(), pkg)
	require.NoError(t, err)
	return id
}

func TestSubmissionsList_PackageFilter_ListsOnlyThatPackage(t *testing.T) {
	e := newSubEnv(t)
	pkg, other := sealingPackage(t, e, 201), sealingPackage(t, e, 202)
	inPkg := []uuid.UUID{sealingVendorPackageRecord(t, e, pkg), sealingVendorPackageRecord(t, e, pkg)}
	sealingVendorPackageRecord(t, e, other)
	insertSubmission(t, e.id.TenantID, e.tender, "client_letter", time.Now().UTC())
	cases := []struct {
		name string
		pkg  uuid.UUID
		want []uuid.UUID
	}{
		{"a package with records", pkg, inPkg},
		{"an unknown package", uuid.New(), nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			page, more, err := e.submissions.List(e.ctx, e.id, e.tender, sealing.SubmissionFilter{Limit: 10, PackageID: &tc.pkg})
			require.NoError(t, err)
			assert.False(t, more)
			var got []uuid.UUID
			for _, r := range page {
				got = append(got, r.ID)
				require.NotNil(t, r.PackageID)
				assert.Equal(t, tc.pkg, *r.PackageID)
			}
			assert.ElementsMatch(t, tc.want, got)
		})
	}
}

func TestSubmissionsList_TenderNotVisible_AnswersNotFoundAndListsNothing(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, e *subEnv) (identity.Identity, uuid.UUID)
	}{
		{"an unknown Tender", func(_ *testing.T, e *subEnv) (identity.Identity, uuid.UUID) { return e.id, uuid.New() }},
		{"a Tender of another tenant", func(t *testing.T, e *subEnv) (identity.Identity, uuid.UUID) {
			return newSubEnv(t).id, e.tender
		}},
		{"a restricted Tender and no grant", func(t *testing.T, e *subEnv) (identity.Identity, uuid.UUID) {
			sealingRestricted(t, e, func() (access.Grant, error) { return access.Grant{}, nil })
			return e.id, e.tender
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newSubEnv(t)
			insertSubmission(t, e.id.TenantID, e.tender, "client_letter", time.Now().UTC())
			caller, tender := tc.setup(t, e)

			page, more, err := e.submissions.List(e.ctx, caller, tender, sealing.SubmissionFilter{Limit: 10})
			sealingRefused(t, err, "TENDER_NOT_FOUND", 404)
			assert.Empty(t, page)
			assert.False(t, more)
		})
	}
}

func TestSubmissionsList_TenderInAClosedState_StillListsItsRecords(t *testing.T) {
	for _, state := range []string{"lost", "withdrawn", "lapsed"} {
		t.Run(state, func(t *testing.T) {
			e := newSubEnv(t)
			want := []uuid.UUID{
				insertSubmission(t, e.id.TenantID, e.tender, "client_letter", time.Now().UTC()),
				insertSubmission(t, e.id.TenantID, e.tender, "expression_of_interest", time.Now().UTC()),
			}
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = $2 WHERE id = $1`, e.tender, state)
			require.NoError(t, err)

			page, _, err := e.submissions.List(e.ctx, e.id, e.tender, sealing.SubmissionFilter{Limit: 10})
			require.NoError(t, err)
			var got []uuid.UUID
			for _, r := range page {
				got = append(got, r.ID)
			}
			assert.ElementsMatch(t, want, got)
		})
	}
}

// sealingKeys is a key service that unwraps by what the test sets, and notes the wrapped key it was handed.
type sealingKeys struct {
	port.RecordKeys
	unwrap func(wrapped string) (*libenv.DataKey, error)
	mu     sync.Mutex
	asked  []string
	rows   []uuid.UUID
	tenant []uuid.UUID
}

func (k *sealingKeys) UnwrapRecordsDataKey(_ context.Context, tenant uuid.UUID, _ string, row uuid.UUID, wrapped string) (*libenv.DataKey, error) {
	k.mu.Lock()
	k.asked = append(k.asked, wrapped)
	k.rows = append(k.rows, row)
	k.tenant = append(k.tenant, tenant)
	k.mu.Unlock()
	return k.unwrap(wrapped)
}

func (k *sealingKeys) tenantsAsked() []uuid.UUID {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]uuid.UUID(nil), k.tenant...)
}

func (k *sealingKeys) rowsAsked() []uuid.UUID {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]uuid.UUID(nil), k.rows...)
}

func (k *sealingKeys) wrappedKeysAsked() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]string(nil), k.asked...)
}

func TestSubmissionContent_ServedByTheRoute_StreamsTheSealedRecord(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, e *subEnv, rec sealing.Submission)
	}{
		{"a record that a later correction supersedes", func(t *testing.T, e *subEnv, rec sealing.Submission) {
			_, _, err := e.correct("fix", rec.ID, svcseal.CorrectionInput{SubmissionBody: e.offer()})
			require.NoError(t, err)
			old, err := e.submissions.Get(e.ctx, e.id, e.tender, rec.ID)
			require.NoError(t, err)
			require.True(t, old.Corrected)
		}},
		{"a Tender in a closed state", func(t *testing.T, e *subEnv, _ sealing.Submission) {
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = 'lost' WHERE id = $1`, e.tender)
			require.NoError(t, err)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newSubEnv(t)
			e.activate(t)
			rec, _, err := e.record("offer", e.offer())
			require.NoError(t, err)
			tt.setup(t, e, rec)
			api := newHTTPAPI(t, sealinghttp.Routes(sealinghttp.Services{Submissions: e.submissions}))

			got := api.do(e.id, http.MethodGet, "/api/v1/tenders/"+e.tender.String()+"/submissions/"+rec.ID.String()+"/content", nil).ok(t, http.StatusOK)
			assert.Equal(t, "application/json", got.Header.Get("Content-Type"))
			assert.Equal(t, "attachment; filename="+rec.ID.String()+".json", got.Header.Get("Content-Disposition"))
			sum := sha256.Sum256(got.Body)
			assert.Equal(t, rec.SealedHash, hex.EncodeToString(sum[:]), "the stream is the original sealed record (§7.4.16 step 10)")
		})
	}
}

func TestSubmissionContent_UnknownRecord_AnswersAProblemWithoutADownloadHeader(t *testing.T) {
	e := newSubEnv(t)
	api := newHTTPAPI(t, sealinghttp.Routes(sealinghttp.Services{Submissions: e.submissions}))

	got := api.do(e.id, http.MethodGet, "/api/v1/tenders/"+e.tender.String()+"/submissions/"+uuid.NewString()+"/content", nil)
	got.refused(t, http.StatusNotFound, "SUBMISSION_NOT_FOUND")
	assert.Contains(t, got.Header.Get("Content-Type"), "application/problem+json")
	assert.Empty(t, got.Header.Get("Content-Disposition"), "a refusal is no attachment")
}

func TestSubmissionContent_PeerFails_Answers503(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, e *subEnv, rec sealing.Submission, d *svcseal.SubmissionDeps) *sealingKeys
		code  string
		// asked is true when the key service is expected to be asked for the key the object wraps.
		asked bool
	}{
		{"the object store read fails", func(_ *testing.T, e *subEnv, _ sealing.Submission, d *svcseal.SubmissionDeps) *sealingKeys {
			d.Sealed = &sealingBucket{subSealed: e.sealed, getErr: errors.New("store down")}
			return nil
		}, "OBJECT_STORE_UNAVAILABLE", false},
		{"the transit engine cannot unwrap the data key", func(_ *testing.T, _ *subEnv, _ sealing.Submission, d *svcseal.SubmissionDeps) *sealingKeys {
			keys := &sealingKeys{unwrap: func(string) (*libenv.DataKey, error) { return nil, errcode.New(errcode.EncryptionUnavailable, "") }}
			d.RecordKeys = keys
			return keys
		}, "ENCRYPTION_UNAVAILABLE", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newSubEnv(t)
			rec, _, err := e.record("content", sealingLetter())
			require.NoError(t, err)
			var keys *sealingKeys
			svc := sealingSubmissions(t, e, func(d *svcseal.SubmissionDeps) { keys = tt.setup(t, e, rec, d) })
			api := newHTTPAPI(t, sealinghttp.Routes(sealinghttp.Services{Submissions: svc}))

			got := api.do(e.id, http.MethodGet, "/api/v1/tenders/"+e.tender.String()+"/submissions/"+rec.ID.String()+"/content", nil)
			got.refused(t, http.StatusServiceUnavailable, tt.code)
			assert.Empty(t, got.Header.Get("Content-Disposition"), "a refusal is no attachment")
			if tt.asked {
				require.NotNil(t, keys)
				assert.Equal(t, []string{e.sealed.meta[rec.SealedObjectKey]["wrapped-data-key"]}, keys.wrappedKeysAsked(), "the key service was asked once, with the wrapped key the object carries")
				assert.Equal(t, []uuid.UUID{rec.ID}, keys.rowsAsked(), "for the record that was read")
				assert.Equal(t, []uuid.UUID{e.id.TenantID}, keys.tenantsAsked(), "under the caller's tenant")
			}
		})
	}
}

func TestSubmissionContent_SealedCopyFails_Answers502CountsAndWritesNoBytes(t *testing.T) {
	tests := []struct {
		name     string
		reason   string
		tampered int
		damage   func(e *subEnv, rec sealing.Submission)
	}{
		{"the sealed object is gone", "missing", 0, func(e *subEnv, rec sealing.Submission) {
			e.sealed.mu.Lock()
			delete(e.sealed.objects, rec.SealedObjectKey)
			e.sealed.mu.Unlock()
		}},
		{"the sealed object has no wrapped-key metadata", "missing", 0, func(e *subEnv, rec sealing.Submission) {
			e.sealed.mu.Lock()
			delete(e.sealed.meta[rec.SealedObjectKey], "wrapped-data-key")
			e.sealed.mu.Unlock()
		}},
		// A part that fails authentication also counts as a tampered decrypt (LLD §16.16 rule 5).
		{"the ciphertext of the sealed object fails authentication", "mismatch", 1, func(e *subEnv, rec sealing.Submission) {
			e.sealed.mu.Lock()
			e.sealed.objects[rec.SealedObjectKey] = append([]byte(nil), e.sealed.objects[rec.SealedObjectKey]...)
			e.sealed.objects[rec.SealedObjectKey][0] ^= 1
			e.sealed.mu.Unlock()
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newSubEnv(t)
			rec, _, err := e.record("content", sealingLetter())
			require.NoError(t, err)
			tt.damage(e, rec)
			metrics := mocks.NewMockMetrics(gomock.NewController(t))
			metrics.EXPECT().EvidenceIntegrityFailure("submission", tt.reason).Times(1)
			metrics.EXPECT().DecryptFailure("tampered").Times(tt.tampered)
			svc := sealingSubmissions(t, e, func(d *svcseal.SubmissionDeps) { d.Metrics = metrics })
			api := newHTTPAPI(t, sealinghttp.Routes(sealinghttp.Services{Submissions: svc}))

			got := api.do(e.id, http.MethodGet, "/api/v1/tenders/"+e.tender.String()+"/submissions/"+rec.ID.String()+"/content", nil)

			got.refused(t, http.StatusBadGateway, "EVIDENCE_INTEGRITY_FAILED")
			assert.Empty(t, got.Header.Get("Content-Disposition"), "a refusal is no attachment")
			assert.NotContains(t, string(got.Body), "record_sha256", "no sealed record leaves with the refusal")
		})
	}
}

func TestSubmissionGetRoute_RestrictedTenderGrantBelowView_Answers404(t *testing.T) {
	for _, tc := range sealingBelowViewCases() {
		t.Run(tc.name, func(t *testing.T) {
			e := newSubEnv(t)
			rec, _, err := e.record("read", sealingLetter())
			require.NoError(t, err)
			sealingRestricted(t, e, func() (access.Grant, error) { return tc.grant, nil })
			api := newHTTPAPI(t, sealinghttp.Routes(sealinghttp.Services{Submissions: e.submissions}))
			writes := tenderWrites(t, e.tender)
			before := writes()

			res := api.do(e.id, http.MethodGet, "/api/v1/tenders/"+e.tender.String()+"/submissions/"+rec.ID.String(), nil)

			res.refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
			assert.NotContains(t, res.JSON(t), "sealed_download_url", "a refused read carries no Submission")
			assert.Equal(t, before, writes(), "the refusal wrote no evidence entry or event")
		})
	}
}

func TestSubmissionContentRoute_RestrictedTenderGrantBelowView_Answers404(t *testing.T) {
	for _, tc := range sealingBelowViewCases() {
		t.Run(tc.name, func(t *testing.T) {
			e := newSubEnv(t)
			rec, _, err := e.record("content", sealingLetter())
			require.NoError(t, err)
			sealingRestricted(t, e, func() (access.Grant, error) { return tc.grant, nil })
			api := newHTTPAPI(t, sealinghttp.Routes(sealinghttp.Services{Submissions: e.submissions}))
			writes := tenderWrites(t, e.tender)
			before := writes()

			res := api.do(e.id, http.MethodGet, "/api/v1/tenders/"+e.tender.String()+"/submissions/"+rec.ID.String()+"/content", nil)

			res.refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
			assert.NotContains(t, string(res.Body), "record_sha256", "no sealed record leaves with the refusal")
			assert.Empty(t, res.Header.Get("Content-Disposition"), "a refusal is no attachment")
			assert.Equal(t, before, writes(), "the refusal wrote no evidence entry or event")
		})
	}
}

func TestCorrection_MainOfferWithoutAnArtifactOfTheCompiledOffer_AnswersOfferNotApprovedAndStoresNothing(t *testing.T) {
	cases := []struct {
		name    string
		arrange func(e *subEnv, in *svcseal.CorrectionInput)
	}{
		{name: "no included artifact", arrange: func(_ *subEnv, in *svcseal.CorrectionInput) { in.ArtifactIDs = nil }},
		{name: "artifacts of other roles only", arrange: func(e *subEnv, _ *svcseal.CorrectionInput) { e.roles[e.deliverable] = sealing.RoleProofOfDelivery }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, first := sealingCorrectable(t)
			stored := len(e.sealed.objects)
			in := svcseal.CorrectionInput{SubmissionBody: e.offer()}
			tc.arrange(e, &in)

			_, _, err := e.correct("no-compiled-offer", first.ID, in)
			sealingRefused(t, err, "OFFER_NOT_APPROVED", 409)
			assert.Zero(t, sealingCorrections(t, e.tender, first.ID))
			assert.Len(t, e.sealed.objects, stored, "a refused correction seals nothing")
		})
	}
}

// sealingHardStop sets the tenant's returnables hard stop, creating the settings row when the tenant has none.
func sealingHardStop(t *testing.T, e *subEnv, on bool) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id, returnables_hard_stop) VALUES ($1, $2)
		ON CONFLICT (tenant_id) DO UPDATE SET returnables_hard_stop = EXCLUDED.returnables_hard_stop`, e.id.TenantID, on)
	require.NoError(t, err)
}

// sealingReturnables is a service of e whose Key Tender Information holds one required returnable, marked when supplied.
func sealingReturnables(t *testing.T, e *subEnv, supplied bool) *svcseal.Submissions {
	t.Helper()
	field := documents.KeyField{Key: "bid_bond", Group: documents.ReturnablesGroup, Outcome: documents.OutcomeFound}
	if supplied {
		mark := documents.ReturnableSupplied
		field.ReturnableMark = &mark
	}
	return sealingSubmissions(t, e, func(d *svcseal.SubmissionDeps) { d.Returnables = returnables{fields: []documents.KeyField{field}} })
}

func sealingSubmissionKeyRows(t *testing.T, e *subEnv, key string) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = $2`,
		e.id.TenantID, key).Scan(&n))
	return n
}

func sealingRecordWith(e *subEnv, svc *svcseal.Submissions, key string, b sealing.SubmissionBody) (sealing.Submission, bool, error) {
	return svc.Record(e.ctx, e.id, &write.Key{Value: key, Fingerprint: key}, e.tender, b)
}

func TestRecordMainOffer_HardStopOnWithOutstandingReturnable_AnswersConflictAndLeavesNoRowAndNoObject(t *testing.T) {
	e := newSubEnv(t)
	e.activate(t)
	sealingHardStop(t, e, true)

	_, _, err := sealingRecordWith(e, sealingReturnables(t, e, false), "stop", e.offer())

	sealingRefused(t, err, "RETURNABLES_OUTSTANDING", 409)
	assert.Empty(t, e.sealed.objects, "a refused record stores nothing")
	assert.Equal(t, "active", tenderState(t, e.tender), "the Tender stays Active")
	assert.Zero(t, sealingSubmissionKeyRows(t, e, "stop"), "a refusal before the record is sealed leaves no idempotency row (§7.4.15 step 2)")

	got, _, err := sealingRecordWith(e, sealingReturnables(t, e, true), "stop", e.offer())
	require.NoError(t, err, "the same key runs from the start once the returnable is marked")
	assert.Equal(t, sealing.SubmissionMainOffer, got.Kind)
	assert.Equal(t, "submitted", tenderState(t, e.tender))
}

func TestRecordMainOffer_HardStopOn_ReturnablesCheckFollowsProofChecksAndPrecedesOfferApproval(t *testing.T) {
	e := newSubEnv(t)
	e.activate(t)
	sealingHardStop(t, e, true)
	svc := sealingReturnables(t, e, false)

	noProof := e.offer()
	noProof.ProofDocumentVersion = nil
	_, _, err := sealingRecordWith(e, svc, "no-proof", noProof)
	sealingRefused(t, err, "PROOF_OF_DELIVERY_REQUIRED", 422)

	wrongRole := e.offer()
	other := e.document(t, "unknown")
	wrongRole.ProofDocumentVersion = &other
	_, _, err = sealingRecordWith(e, svc, "wrong-role", wrongRole)
	sealingRefused(t, err, "SUBMISSION_REFERENCE_INVALID", 422)

	noArtifact := e.offer()
	noArtifact.ArtifactIDs = nil
	_, _, err = sealingRecordWith(e, svc, "no-artifact", noArtifact)
	sealingRefused(t, err, "RETURNABLES_OUTSTANDING", 409)
}

func TestRecordMainOffer_HardStopOff_OutstandingReturnableRefusesNothingAndGapIsSealed(t *testing.T) {
	e := newSubEnv(t)
	e.activate(t)
	gap := e.insertGap(t, authoring.GapKeyInformationField, "bid_bond")
	sealingHardStop(t, e, false)

	got, _, err := sealingRecordWith(e, sealingReturnables(t, e, false), "off", e.offer())

	require.NoError(t, err)
	assert.Equal(t, "submitted", tenderState(t, e.tender))
	gaps := e.open(t, got)["open_gaps"].([]any)
	require.Len(t, gaps, 1, "the outstanding returnable is listed in the sealed record as before")
	assert.Equal(t, gap.ID.String(), gaps[0].(map[string]any)["gap_id"])
}

func TestRecordMainOffer_NoSettingsRow_HardStopIsOff(t *testing.T) {
	e := newSubEnv(t)
	e.activate(t)

	_, _, err := sealingRecordWith(e, sealingReturnables(t, e, false), "no-row", e.offer())

	require.NoError(t, err, "a tenant with no settings row has the hard stop off")
	assert.Equal(t, "submitted", tenderState(t, e.tender))
}

func TestCorrection_HardStopOnWithOutstandingReturnable_DoesNotRepeatTheReturnablesCheck(t *testing.T) {
	e, first := sealingCorrectable(t)
	sealingHardStop(t, e, true)

	got, _, err := sealingCorrect(e, sealingReturnables(t, e, false), "fix", first.ID, e.offer())

	require.NoError(t, err, "the correction restates a submission already made (§7.4.16 step 4)")
	require.NotNil(t, got.CorrectsID)
	assert.Equal(t, first.ID, *got.CorrectsID)
}

func TestSubmissionStoreReturnablesHardStop_ReadsOnlyTheTenantsOwnSetting(t *testing.T) {
	e := newSubEnv(t)
	store := pgseal.NewStore(tenantPool(t, postgres.RoleApp))

	before, err := store.ReturnablesHardStop(e.ctx, e.id.TenantID)
	require.NoError(t, err)
	assert.False(t, before, "no settings row, no hard stop")

	sealingHardStop(t, e, true)
	on, err := store.ReturnablesHardStop(e.ctx, e.id.TenantID)
	require.NoError(t, err)
	assert.True(t, on)

	other := newSubEnv(t)
	otherOn, err := pgseal.NewStore(tenantPool(t, postgres.RoleApp)).ReturnablesHardStop(other.ctx, other.id.TenantID)
	require.NoError(t, err)
	assert.False(t, otherOn, "another tenant's setting is its own")
}

func (e *subEnv) issue(key string, pkg uuid.UUID, b sealing.SubmissionBody) (sealing.Submission, bool, error) {
	return e.submissions.IssuePackage(e.ctx, e.id, &write.Key{Value: key, Fingerprint: key}, e.tender, pkg, 3, b)
}

func subIssueBody(invitations ...uuid.UUID) sealing.SubmissionBody {
	return sealing.SubmissionBody{Channel: "email", SentAt: time.Now().UTC(), InvitationIDs: invitations}
}

func TestIssuePackage_RecordsAVendorPackageRecordWithTheVendorsAndWritesThePackageSideInItsTransaction(t *testing.T) {
	e := newSubEnv(t)
	e.activate(t)
	pkg := sealingPackage(t, e, 31)
	a, b := uuid.New(), uuid.New()
	va, vb := uuid.New(), uuid.New()
	e.packages.vendors = []uuid.UUID{va, vb}

	attached := e.document(t, "unknown")
	body := subIssueBody(a, b)
	body.AttachmentVersions = []uuid.UUID{attached}

	got, replayed, err := e.issue("issue", pkg, body)

	require.NoError(t, err)
	assert.False(t, replayed)
	assert.True(t, documentCited(t, attached), "a named document is cited")
	entries := responseJSONRows(t, `SELECT payload::text FROM evidence_log WHERE chain_key = $1 AND entry_type = 'SubmissionRecorded'`, e.tender)
	require.Len(t, entries, 1)
	assert.Subset(t, entries[0], map[string]any{"submission_id": got.ID.String(), "kind": "vendor_package", "channel": "email"})
	assert.Contains(t, eventRecipients(t, e.tender, "TenderSubmissionIssued"), map[string]string{"kind": "user", "id": e.id.UserID.String()})
	assert.Equal(t, sealing.SubmissionVendorPackage, got.Kind)
	require.NotNil(t, got.PackageID)
	assert.Equal(t, pkg, *got.PackageID)
	assert.Equal(t, []uuid.UUID{got.ID}, e.packages.applied, "the Package side is written once, for this record")
	assert.True(t, e.packages.inTx, "the Package side is written in the record's transaction (§7.5.2 step 8)")
	rec := e.open(t, got)
	assert.Equal(t, "vendor_package", rec["kind"])
	assert.Equal(t, pkg.String(), rec["package_id"])
	assert.Equal(t, []any{
		map[string]any{"invitation_id": a.String(), "vendor_id": va.String()},
		map[string]any{"invitation_id": b.String(), "vendor_id": vb.String()},
	}, rec["invitations"], "the sealed record names each invitation with its vendor")
	var ids string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT (payload::jsonb -> 'data' -> 'invitation_ids')::text FROM outbox_events
		WHERE ordering_key = $1 AND event_type = 'TenderSubmissionIssued'`, e.tender.String()).Scan(&ids))
	assert.JSONEq(t, `["`+a.String()+`","`+b.String()+`"]`, ids)
	assert.Equal(t, "active", tenderState(t, e.tender), "a Package issue moves no Tender")

	again, replayed, err := e.issue("issue", pkg, subIssueBody(a, b))
	require.NoError(t, err)
	assert.True(t, replayed, "a repeated key answers the first record")
	assert.Equal(t, got.ID, again.ID)
	assert.Len(t, e.packages.applied, 1)
}

func TestIssuePackage_TenderStates(t *testing.T) {
	tests := []struct {
		state string
		path  []string
		code  string
	}{
		{"active", []string{"active"}, ""},
		{"submitted", []string{"active", "submitted"}, ""},
		{"won", []string{"active", "submitted", "won"}, ""},
		{"assessing", nil, "SUBMISSION_NOT_ALLOWED_IN_STATE"},
	}
	for _, tt := range tests {
		t.Run(tt.state, func(t *testing.T) {
			e := newSubEnv(t)
			for _, s := range tt.path {
				_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = $2 WHERE id = $1`, e.tender, s)
				require.NoError(t, err)
			}
			e.packages.vendors = []uuid.UUID{uuid.New()}

			_, _, err := e.issue("issue", sealingPackage(t, e, 31), subIssueBody(uuid.New()))

			if tt.code == "" {
				assert.NoError(t, err, "§7.4.15 step 3")
				return
			}
			assert.Equal(t, tt.code, codeName(t, err), "§7.4.15 step 3")
		})
	}
}

func TestIssuePackage_Refusals(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, e *subEnv, b *sealing.SubmissionBody)
		code  string
	}{
		{name: "a Package check refused", code: "PACKAGE_STATE_INVALID",
			setup: func(_ *testing.T, e *subEnv, _ *sealing.SubmissionBody) {
				e.packages.checkErr = errcode.New(errcode.PackageStateInvalid, "")
			}},
		{name: "a document that is not a client addendum", code: "ISSUE_NOT_PROPOSED",
			setup: func(t *testing.T, e *subEnv, b *sealing.SubmissionBody) {
				doc := e.document(t, "unknown")
				b.AboutDocumentVersion = &doc
			}},
		{name: "a submission package", code: "SUBMISSION_REFERENCE_INVALID",
			setup: func(_ *testing.T, _ *subEnv, b *sealing.SubmissionBody) {
				missing := uuid.New()
				b.SubmissionPackageID = &missing
			}},
		{name: "an unknown channel", code: "VALIDATION_FAILED",
			setup: func(_ *testing.T, _ *subEnv, b *sealing.SubmissionBody) { b.Channel = "fax" }},
		{name: "a time of sending in the future", code: "VALIDATION_FAILED",
			setup: func(_ *testing.T, _ *subEnv, b *sealing.SubmissionBody) { b.SentAt = time.Now().Add(time.Hour) }},
		{name: "more than 100 attachments", code: "VALIDATION_FAILED",
			setup: func(_ *testing.T, _ *subEnv, b *sealing.SubmissionBody) {
				for range 101 {
					b.AttachmentVersions = append(b.AttachmentVersions, uuid.New())
				}
			}},
		{name: "more than 100 external inputs", code: "VALIDATION_FAILED",
			setup: func(_ *testing.T, _ *subEnv, b *sealing.SubmissionBody) {
				for range 101 {
					b.ExternalInputs = append(b.ExternalInputs, sealing.ExternalInput{Name: "Price book"})
				}
			}},
		{name: "an external input with no name", code: "VALIDATION_FAILED",
			setup: func(_ *testing.T, _ *subEnv, b *sealing.SubmissionBody) {
				b.ExternalInputs = []sealing.ExternalInput{{}}
			}},
		{name: "an external input name over 200 characters", code: "VALIDATION_FAILED",
			setup: func(_ *testing.T, _ *subEnv, b *sealing.SubmissionBody) {
				b.ExternalInputs = []sealing.ExternalInput{{Name: strings.Repeat("n", 201)}}
			}},
		{name: "an attachment that is not a document of the Tender", code: "SUBMISSION_REFERENCE_INVALID",
			setup: func(_ *testing.T, _ *subEnv, b *sealing.SubmissionBody) {
				b.AttachmentVersions = []uuid.UUID{uuid.New()}
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newSubEnv(t)
			e.activate(t)
			e.packages.vendors = []uuid.UUID{uuid.New()}
			body := subIssueBody(uuid.New())
			tt.setup(t, e, &body)

			_, _, err := e.issue("issue", sealingPackage(t, e, 31), body)

			assert.Equal(t, tt.code, codeName(t, err))
			assert.Empty(t, e.sealed.objects, "a refused issue stores nothing")
			assert.Empty(t, e.packages.applied)
		})
	}
}

func TestIssuePackage_PassesOnAClientAddendum(t *testing.T) {
	e := newSubEnv(t)
	e.activate(t)
	e.packages.vendors = []uuid.UUID{uuid.New()}
	doc := e.document(t, documents.RoleAddendum)
	body := subIssueBody(uuid.New())
	body.AboutDocumentVersion = &doc

	got, _, err := e.issue("issue", sealingPackage(t, e, 31), body)

	require.NoError(t, err)
	assert.Equal(t, doc.String(), e.open(t, got)["about_document"].(map[string]any)["document_version_id"])
}

func TestIssuePackage_AContractedTenderAnswersTenderClosedBeforeThePackageChecks(t *testing.T) {
	e := newSubEnv(t)
	pkg := sealingPackage(t, e, 31)
	for _, s := range []string{"active", "submitted", "won"} {
		_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = $2 WHERE id = $1`, e.tender, s)
		require.NoError(t, err)
	}
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = 'contracted', contract_executed_on = current_date,
		terminal_at = clock_timestamp() WHERE id = $1`, e.tender)
	require.NoError(t, err)
	e.packages.checkErr = errcode.New(errcode.PackageStateInvalid, "")

	_, _, err = e.issue("issue", pkg, subIssueBody(uuid.New()))

	assert.Equal(t, "TENDER_CLOSED", codeName(t, err), "the Tender state is checked before the Package (§7.5.2 step 1)")
}

func TestIssuePackage_PassesOnADocumentOfARoleTheProfileNames(t *testing.T) {
	e := newSubEnv(t)
	e.activate(t)
	e.packages.vendors = []uuid.UUID{uuid.New()}
	e.packages.roles = []string{documents.RoleAddendum, "clarification"}
	doc := e.document(t, "clarification")
	body := subIssueBody(uuid.New())
	body.AboutDocumentVersion = &doc

	_, _, err := e.issue("issue", sealingPackage(t, e, 31), body)

	require.NoError(t, err, "the roles come from taxonomy.vendor_issue_roles (§7.5.6 step 1)")
}

func TestIssuePackage_APackageThatMovedInsideTheTransactionReleasesTheKey(t *testing.T) {
	e := newSubEnv(t)
	e.activate(t)
	pkg := sealingPackage(t, e, 31)
	e.packages.vendors = []uuid.UUID{uuid.New()}
	e.packages.applyErr = errcode.New(errcode.OptimisticLockConflict, "")

	_, _, err := e.issue("issue", pkg, subIssueBody(uuid.New()))
	require.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err))
	assert.Equal(t, 0, mvsCount(t, `SELECT count(*) FROM submission_record WHERE package_id = $1`, pkg), "the record rolls back with the Package side")

	e.packages.applyErr = nil
	got, replayed, err := e.issue("issue", pkg, subIssueBody(uuid.New()))
	require.NoError(t, err, "the refusal released the key, so the retry runs")
	assert.False(t, replayed)
	assert.Equal(t, []uuid.UUID{got.ID}, e.packages.applied)
}

// issuedPackage issues a Package to two vendors through the Procurement and Commercial modules' own services.
type issuedPackage struct {
	*subEnv
	pkg         uuid.UUID
	invitations []uuid.UUID
	vendors     []uuid.UUID
	record      sealing.Submission
}

func newIssuedPackage(t *testing.T, about string) issuedPackage {
	t.Helper()
	e := newSubEnv(t)
	e.activate(t)
	e.id.Roles = append(e.id.Roles, identity.RoleTenderAdmin)
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	prof, err := profile.Parse([]byte(pkgsProfile))
	require.NoError(t, err)
	profiles := mocks.NewMockProfileSource(ctrl)
	profiles.EXPECT().Latest(gomock.Any(), e.id.TenantID).Return(prof, nil).AnyTimes()
	tx, store, log := postgres.NewTransactor(pool), pgproc.NewStore(pool), pgevidence.NewLog()
	invitations := svccomm.NewInvitations(svccomm.InvitationDeps{
		Tx: tx, Store: pgcomm.NewStore(pool), Packages: store, Documents: pgdoc.NewStore(pool), Tenders: e.lock, SysDepts: sysDepts,
		Evidence: log, Writes: e.writes,
	})
	deps := e.subDeps
	deps.Packages = svcproc.NewPackages(svcproc.PackageDeps{
		Tx: tx, Store: store, Issues: pgseal.NewStore(pool), Tenders: e.lock, SysDepts: sysDepts, Profiles: profiles,
		Invitations: invitations, Evidence: log, Writes: e.writes,
	})
	e.submissions = svcseal.NewSubmissions(deps)

	got := issuedPackage{subEnv: e, pkg: sealingPackage(t, e, 31)}
	_, err = admin(t).Exec(context.Background(), `UPDATE package SET offer_due_at = $2 WHERE id = $1`, got.pkg, mvsDue)
	require.NoError(t, err)
	for range 2 {
		invitation, vendor := got.invite(t, got.pkg)
		got.invitations, got.vendors = append(got.invitations, invitation), append(got.vendors, vendor)
	}
	body := subIssueBody(got.invitations...)
	if about != "" {
		_, err = admin(t).Exec(context.Background(), `UPDATE package SET state = 'issued' WHERE id = $1`, got.pkg)
		require.NoError(t, err)
		doc := e.document(t, about)
		body.AboutDocumentVersion = &doc
	}
	var version int64
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT record_version FROM package WHERE id = $1`, got.pkg).Scan(&version))
	got.record, _, err = e.submissions.IssuePackage(e.ctx, e.id, &write.Key{Value: "issue", Fingerprint: "issue"}, e.tender, got.pkg, version, body)
	require.NoError(t, err)
	return got
}

func (e issuedPackage) invite(t *testing.T, pkg uuid.UUID) (invitation, vendor uuid.UUID) {
	t.Helper()
	invitation, vendor = uuid.New(), uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO vendor_copy (id, tenant_id, name, source_version, restore_epoch)
		VALUES ($1, $2, 'Vendor', 1, 0)`, vendor, e.id.TenantID)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `INSERT INTO invitation (id, tenant_id, package_id, vendor_id, round) VALUES ($1, $2, $3, $4, 1)`,
		invitation, e.id.TenantID, pkg, vendor)
	require.NoError(t, err)
	return invitation, vendor
}

// procurementRows is the Package and its invitations as stored.
func (e issuedPackage) procurementRows(t *testing.T) []string {
	t.Helper()
	return []string{
		mvsText(t, `SELECT row_to_json(p)::text FROM package p WHERE id = $1`, e.pkg),
		mvsText(t, `SELECT json_agg(i ORDER BY i.id)::text FROM invitation i WHERE package_id = $1`, e.pkg),
	}
}

func TestCorrectionOfAPackageIssue_NamesTheRecordsPackageAndItsInvitationsAndChangesNeither(t *testing.T) {
	e := newIssuedPackage(t, "")
	_, err := admin(t).Exec(context.Background(), `UPDATE invitation SET status = 'withdrawn', withdrawn_reason = 'vendor_withdrew' WHERE id = $1`,
		e.invitations[0])
	require.NoError(t, err)
	for _, move := range []string{`state = 'offers_received'`, `state = 'drafting', round = round + 1`} {
		_, err = admin(t).Exec(context.Background(), `UPDATE package SET `+move+` WHERE id = $1`, e.pkg)
		require.NoError(t, err)
	}
	before := e.procurementRows(t)
	events := mvsCount(t, `SELECT count(*) FROM outbox_events WHERE ordering_key = $1`, e.tender.String())

	got, replayed, err := e.correct("correction", e.record.ID, svcseal.CorrectionInput{SubmissionBody: subIssueBody(e.invitations...)})

	require.NoError(t, err)
	assert.False(t, replayed)
	require.NotNil(t, got.PackageID)
	assert.Equal(t, e.pkg, *got.PackageID)
	require.NotNil(t, got.CorrectsID)
	assert.Equal(t, e.record.ID, *got.CorrectsID)
	rec := e.open(t, got)
	assert.Equal(t, e.pkg.String(), rec["package_id"])
	assert.Equal(t, []any{
		map[string]any{"invitation_id": e.invitations[0].String(), "vendor_id": e.vendors[0].String()},
		map[string]any{"invitation_id": e.invitations[1].String(), "vendor_id": e.vendors[1].String()},
	}, rec["invitations"], "an invitation of any round and status is named with its vendor (§7.4.16 step 4)")
	assert.Equal(t, before, e.procurementRows(t), "a correction changes no Package and no invitation")
	assert.Equal(t, 1, mvsCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'SubmissionCorrected'`, e.tender))
	assert.Equal(t, events, mvsCount(t, `SELECT count(*) FROM outbox_events WHERE ordering_key = $1`, e.tender.String()), "no event")
}

func TestCorrectionOfAPackageIssue_AnotherOrARepeatedInvitationStoresNothing(t *testing.T) {
	cases := []struct {
		name  string
		named func(t *testing.T, e issuedPackage) []uuid.UUID
	}{
		{name: "none", named: func(*testing.T, issuedPackage) []uuid.UUID { return nil }},
		{name: "one of another Package", named: func(t *testing.T, e issuedPackage) []uuid.UUID {
			foreign, _ := e.invite(t, sealingPackage(t, e.subEnv, 32))
			return []uuid.UUID{e.invitations[0], foreign}
		}},
		{name: "one twice", named: func(_ *testing.T, e issuedPackage) []uuid.UUID {
			return []uuid.UUID{e.invitations[0], e.invitations[0]}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newIssuedPackage(t, "")
			objects := len(e.sealed.objects)

			_, _, err := e.correct("correction", e.record.ID, svcseal.CorrectionInput{SubmissionBody: subIssueBody(tc.named(t, e)...)})

			require.Equal(t, "SUBMISSION_REFERENCE_INVALID", codeName(t, err))
			assert.Equal(t, "invitation_ids", mvsField(t, err))
			assert.Zero(t, sealingCorrections(t, e.tender, e.record.ID))
			assert.Len(t, e.sealed.objects, objects, "nothing is sealed")
		})
	}
}

func TestCorrectionOfAPackageIssue_ADocumentItIsAboutHasAnIssueRole(t *testing.T) {
	e := newIssuedPackage(t, documents.RoleAddendum)
	other := e.document(t, "unknown")
	body := subIssueBody(e.invitations...)
	body.AboutDocumentVersion = &other

	_, _, err := e.correct("refused", e.record.ID, svcseal.CorrectionInput{SubmissionBody: body})

	require.Equal(t, "SUBMISSION_REFERENCE_INVALID", codeName(t, err))
	assert.Equal(t, "about_document_version_id", mvsField(t, err))

	body.AboutDocumentVersion = e.record.AboutDocumentVersionID
	_, _, err = e.correct("restated", e.record.ID, svcseal.CorrectionInput{SubmissionBody: body})
	require.NoError(t, err, "the addendum that already went to the vendors is restated")
}

func TestCorrectionOfAnotherKind_NamesNoInvitation(t *testing.T) {
	e, first := sealingCorrectable(t)
	body := e.offer()
	body.InvitationIDs = []uuid.UUID{uuid.New()}

	_, _, err := sealingCorrect(e, e.submissions, "correction", first.ID, body)

	require.Equal(t, "SUBMISSION_REFERENCE_INVALID", codeName(t, err))
}

// offpkgLocks is the package object store of a test; it records each object the record locks and until when.
type offpkgLocks struct {
	port.PackageObjects
	until map[string]time.Time
}

func (l *offpkgLocks) LockUntil(_ context.Context, key string, until time.Time) error {
	l.until[key] = until
	return nil
}

// offpkgEnv is a Submission service that checks and locks the package a main offer names.
type offpkgEnv struct {
	*subEnv
	svc   *svcseal.Submissions
	locks *offpkgLocks
}

func newOffpkgEnv(t *testing.T) *offpkgEnv {
	t.Helper()
	e := newSubEnv(t)
	e.activate(t)
	pool := tenantPool(t, postgres.RoleApp)
	locks := &offpkgLocks{until: map[string]time.Time{}}
	svc := svcseal.NewSubmissions(svcseal.SubmissionDeps{
		Tx: postgres.NewTransactor(pool), Store: pgseal.NewStore(pool), Tenders: e.lock, Moves: e.tenders, Roles: e.roles, Packages: e.packages,
		Authoring: e.svc, Keys: e.keys, Returnables: e.keys, Cited: pgdoc.NewStore(pool), Addenda: pgdoc.NewStore(pool),
		Sealer: newRecordSealer(e.stamps, decisionStamps{}), RecordKeys: e.dataKeys, Sealed: e.sealed, Evidence: pgevidence.NewLog(),
		Outbox: postgres.NewOutbox(), Writes: write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore()), LockYears: 10, Lease: 10 * time.Second,
		PackageReader: pgcomm.NewPackageStore(pgcomm.NewStore(pool)), PackageObjects: locks,
	})
	return &offpkgEnv{subEnv: e, svc: svc, locks: locks}
}

// pkg inserts a submission package of the Tender, assembled with the given converted keys or left assembling.
func (e *offpkgEnv) pkg(t *testing.T, tender uuid.UUID, assembled bool, artifacts []uuid.UUID, converted ...string) (id uuid.UUID, archive string) {
	t.Helper()
	ctx := context.Background()
	id = uuid.New()
	archive = "tenants/" + e.id.TenantID.String() + "/packages/" + id.String() + "/package.zip"
	_, err := admin(t).Exec(ctx, `INSERT INTO submission_package (id, tenant_id, tender_id, kind, requested_by_subject_id, artifact_ids, rules,
		rules_source, rules_hash) VALUES ($1, $2, $3, 'main_offer', $4, $5, '{}', 'none', 'rules-hash-1')`, id, e.id.TenantID, tender, uuid.New(), artifacts)
	require.NoError(t, err)
	if assembled {
		e.assemble(t, id, archive, converted...)
	}
	return id, archive
}

// assemble moves an assembling package to assembled with a manifest naming the converted keys.
func (e *offpkgEnv) assemble(t *testing.T, id uuid.UUID, archive string, converted ...string) {
	t.Helper()
	manifest := "["
	for i, key := range converted {
		if i > 0 {
			manifest += ","
		}
		manifest += `{"path":"f.pdf","converted_key":"` + key + `"}`
	}
	manifest += "]"
	_, err := admin(t).Exec(context.Background(), `UPDATE submission_package SET state = 'assembled', manifest = $2::jsonb, checks = '[]',
		failed_check_count = 0, object_key = $3, package_hash = 'package-hash-1', size_bytes = 1, assembled_at = now() WHERE id = $1 AND tenant_id = $4`,
		id, manifest, archive, e.id.TenantID)
	require.NoError(t, err)
}

func (e *offpkgEnv) record(key string, pkg uuid.UUID) (sealing.Submission, bool, error) {
	b := e.offer()
	b.SubmissionPackageID = &pkg
	return e.svc.Record(e.ctx, e.id, &write.Key{Value: key, Fingerprint: key}, e.tender, b)
}

func (e *offpkgEnv) records(t *testing.T) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM submission_record WHERE tenant_id = $1 AND tender_id = $2`,
		e.id.TenantID, e.tender).Scan(&n))
	return n
}

// TestRecordMainOfferNamingAReadyPackage checks the package checks of LLD §7.4.15 step 9 and that the record carries the
// package id, the package hash and the rules hash in its row and its sealed object (steps 13 and 15), and that the
// package archive and converted files are locked (step 20).
func TestRecordMainOfferNamingAReadyPackage(t *testing.T) {
	e := newOffpkgEnv(t)
	converted := "tenants/" + e.id.TenantID.String() + "/packages/x/converted/1"
	pkg, archive := e.pkg(t, e.tender, true, []uuid.UUID{e.artifact}, converted)

	got, replay, err := e.record("offer-with-package", pkg)
	require.NoError(t, err)
	assert.False(t, replay)
	require.NotNil(t, got.SubmissionPackageID)
	assert.Equal(t, pkg, *got.SubmissionPackageID)
	require.NotNil(t, got.SubmissionPackageHash)
	assert.Equal(t, "package-hash-1", *got.SubmissionPackageHash)

	var rowPkg uuid.UUID
	var rowHash string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT submission_package_id, submission_package_hash FROM submission_record
		WHERE id = $1 AND tenant_id = $2 AND tender_id = $3`, got.ID, e.id.TenantID, e.tender).Scan(&rowPkg, &rowHash))
	assert.Equal(t, pkg, rowPkg)
	assert.Equal(t, "package-hash-1", rowHash)

	sealed := e.open(t, got)
	assert.Equal(t, pkg.String(), sealed["submission_package_id"])
	assert.Equal(t, "package-hash-1", sealed["submission_package_hash"])
	assert.Equal(t, "rules-hash-1", sealed["rules_hash"])

	until := got.SentAt.AddDate(10, 0, 0)
	assert.Len(t, e.locks.until, 2, "the archive and the converted file are locked")
	assert.True(t, e.locks.until[archive].Equal(until), "the archive is locked until ARTIFACT_LOCK_YEARS after sent_at")
	assert.True(t, e.locks.until[converted].Equal(until), "the converted file is locked as long")
	assert.Equal(t, "submitted", stageStateOf(t, e.tender, "bid_preparation"), "the Tender moved on")
}

// TestRecordMainOfferRefusesAPackageThatIsNotUsable checks the refusals of LLD §7.4.15 step 9: no package, a package that is
// not assembled, one of another Tender, and one whose artifacts differ. Each leaves no record and locks nothing.
func TestRecordMainOfferRefusesAPackageThatIsNotUsable(t *testing.T) {
	e := newOffpkgEnv(t)
	otherTender := seedTender(t, admin(t), e.id.TenantID, "active", nil)
	assembling, archive := e.pkg(t, e.tender, false, []uuid.UUID{uuid.New()})
	foreign, _ := e.pkg(t, otherTender, true, []uuid.UUID{e.artifact})

	_, _, err := e.svc.Record(e.ctx, e.id, &write.Key{Value: "none", Fingerprint: "none"}, e.tender, e.offer())
	assert.Equal(t, "SUBMISSION_PACKAGE_REQUIRED", codeName(t, err), "an offer names its package")
	_, _, err = e.record("assembling", assembling)
	assert.Equal(t, "SUBMISSION_PACKAGE_NOT_READY", codeName(t, err), "a package that is not assembled")
	_, _, err = e.record("foreign", foreign)
	assert.Equal(t, "SUBMISSION_PACKAGE_NOT_READY", codeName(t, err), "a package of another Tender")
	_, _, err = e.record("missing", uuid.New())
	assert.Equal(t, "SUBMISSION_PACKAGE_NOT_READY", codeName(t, err), "a package that does not exist")
	e.assemble(t, assembling, archive)
	_, _, err = e.record("differing", assembling)
	assert.Equal(t, "SUBMISSION_PACKAGE_MISMATCH", codeName(t, err), "an assembled package of other artifacts")

	assert.Zero(t, e.records(t), "a refused request records nothing")
	assert.Empty(t, e.locks.until, "a refused request locks nothing")
	assert.Equal(t, "in_progress", stageStateOf(t, e.tender, "bid_preparation"), "the Tender did not move")
}

// TestRecordMainOfferRefusesAPackageWithFailedChecks checks the last of the step 9 refusals: an assembled package that
// holds a failed check answers SUBMISSION_PACKAGE_CHECKS_FAILED.
func TestRecordMainOfferRefusesAPackageWithFailedChecks(t *testing.T) {
	e := newOffpkgEnv(t)
	pkg, _ := e.pkg(t, e.tender, false, []uuid.UUID{e.artifact})
	_, err := admin(t).Exec(context.Background(), `UPDATE submission_package SET state = 'assembled', manifest = '[]', checks = '[]',
		failed_check_count = 2, object_key = 'k', package_hash = 'h', size_bytes = 1, assembled_at = now() WHERE id = $1 AND tenant_id = $2`, pkg, e.id.TenantID)
	require.NoError(t, err)

	_, _, err = e.record("failed-checks", pkg)
	assert.Equal(t, "SUBMISSION_PACKAGE_CHECKS_FAILED", codeName(t, err))
	assert.Zero(t, e.records(t))
	assert.Empty(t, e.locks.until)
}
