package sealing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	portseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	resultSubmission = "submission"
)

type SubmissionDeps struct {
	Tx        port.Transactor
	Store     portseal.SubmissionStore
	Tenders   portlc.TenderAccess
	Moves     portlc.SubmissionMoves
	Roles     portauth.RoledDeliverables
	Authoring portauth.SubmissionHooks
	Keys      portdoc.KeyReader
	// Returnables reads the returnables the hard stop of a main or revised offer looks at (§7.4.15 step 5).
	Returnables portdoc.ReturnableReader
	Cited       portdoc.CitedMarker
	Addenda     portdoc.AddendumAcknowledger
	// Packages checks and writes the Package side of a vendor_package record (§7.5.2).
	Packages portseal.PackageIssuer
	// Partners names the Tender's partners and their roles for the sealed record (§7.4.15 step 13); nil in a build with
	// no partners, which seals no partner list.
	Partners portcomm.PartnerRoles
	// PackageReader and PackageObjects check the submission package of a main or revised offer and lock its objects
	// (§7.4.15 steps 9 and 20); nil in phase 1, where no offer names a package.
	PackageReader  portcomm.PackageReader
	PackageObjects port.PackageObjects
	Sealer         portseal.RecordSealer
	RecordKeys     port.RecordKeys
	Sealed         port.SealedObjects
	Evidence       port.EvidenceLog
	Outbox         port.Outbox
	Writes         *write.Runner
	// LockYears is the compliance retention of a sealed record after its sent time (ARTIFACT_LOCK_YEARS).
	LockYears int
	Lease     time.Duration
	// Metrics counts the sealed copies a download finds missing or failing their integrity check; nil counts nothing.
	Metrics port.Metrics
	// Log records those failures at error; nil logs nothing.
	Log port.Logger
}

// Submissions records, corrects and reads the Submission records of a Tender (§7.4.15, §7.4.16, §7.4.23).
type Submissions struct {
	d     SubmissionDeps
	now   func() time.Time
	newID func() uuid.UUID
}

func NewSubmissions(d SubmissionDeps) *Submissions {
	if d.Metrics == nil {
		d.Metrics = port.NopMetrics{}
	}
	return &Submissions{d: d, now: time.Now, newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

// CorrectionInput is a correction request. The Same fields, when sent, must equal those of the record corrected; every
// other field is stated in full (§7.4.16 steps 3 and 4).
type CorrectionInput struct {
	sealing.SubmissionBody
	SameKind     *sealing.SubmissionKind
	SameEnvelope *string
	SameGroup    *uuid.UUID
	SamePackage  *uuid.UUID
}

// prepared is a record checked and read before its sealed object is made.
type preparedRecord struct {
	id         uuid.UUID
	tenderID   uuid.UUID
	body       sealing.SubmissionBody
	corrects   *sealing.Submission
	artifacts  []sealing.SealedArtifactRef
	documents  map[uuid.UUID]sealing.DocumentRef
	two        bool
	objectKey  string
	record     map[string]any
	recordedBy identity.Identity
	// holders are the grant holders of a restricted Tender that the clarification issue events name, read before the
	// transaction (§6.2.3.1).
	holders []uuid.UUID
	// issue is the Package side of a vendor_package record; nil for every other kind.
	issue *packageIssue
	// pkg is the submission package of a main or revised offer; nil in phase 1 and for the other kinds.
	pkg *portcomm.OfferPackage
	// lockPackage is set when the record locks the package objects: not for a correction that keeps the package.
	lockPackage bool
}

// packageIssue is a Package issue as checked before its record is sealed (§7.5.2).
type packageIssue struct {
	packageID uuid.UUID
	version   int64
	// vendors are the vendors of the named invitations, in their order.
	vendors []uuid.UUID
	// roles are the document roles the issue may pass on, read when it names a document.
	roles []string
}

// stored is what the sealed object put leaves for the transaction.
type stored struct {
	hash        string
	keyVersion  int
	sealVersion int
	tsaProfile  string
	sealedAt    time.Time
}

// Record checks a record, seals and stores it, and writes the record, its moves and its event in one transaction. A
// repeated key answers the first record before any check (§7.4.15).
func (s *Submissions) Record(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID, body sealing.SubmissionBody) (sealing.Submission, bool, error) {
	if res, done, err := s.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return sealing.Submission{}, false, err
		}
		got, err := s.Get(ctx, id, tenderID, res.ID)
		return got, true, err
	}
	if err := s.d.Tenders.RequireTenderBDOrAdmin(ctx, id); err != nil {
		return sealing.Submission{}, false, err
	}
	if body.Kind == sealing.SubmissionVendorPackage {
		return sealing.Submission{}, false, errcode.New(errcode.SubmissionReferenceInvalid, "a vendor_package record is recorded through the Package issue route")
	}
	t, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return sealing.Submission{}, false, err
	}
	p, err := s.prepare(ctx, id, key, t, body, nil, nil)
	if err != nil {
		return sealing.Submission{}, false, err
	}
	return s.commit(ctx, id, key, t, p)
}

// IssuePackage records the vendor_package record of a Package issue and writes the Package side in the record's
// transaction (§7.5.2). A repeated key answers the first record before any check.
func (s *Submissions) IssuePackage(ctx context.Context, id identity.Identity, key *write.Key, tenderID, packageID uuid.UUID, version int64,
	body sealing.SubmissionBody,
) (sealing.Submission, bool, error) {
	if res, done, err := s.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return sealing.Submission{}, false, err
		}
		got, err := s.Get(ctx, id, tenderID, res.ID)
		return got, true, err
	}
	t, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return sealing.Submission{}, false, err
	}
	body.Kind, body.PackageID = sealing.SubmissionVendorPackage, &packageID
	// The Tender state answers before any Package check (§7.5.2 step 1).
	if err := sealing.SubmissionState(body.Kind, t.State); err != nil {
		return sealing.Submission{}, false, err
	}
	vendors, err := s.d.Packages.CheckIssue(ctx, id, tenderID, packageID, version, body.InvitationIDs, body.AboutDocumentVersion)
	if err != nil {
		return sealing.Submission{}, false, err
	}
	issue := &packageIssue{packageID: packageID, version: version, vendors: vendors}
	if body.AboutDocumentVersion != nil {
		if issue.roles, err = s.d.Packages.IssueRoles(ctx, id.TenantID); err != nil {
			return sealing.Submission{}, false, err
		}
	}
	p, err := s.prepare(ctx, id, key, t, body, nil, issue)
	if err != nil {
		return sealing.Submission{}, false, err
	}
	return s.commit(ctx, id, key, t, p)
}

// Correct records a Submission record that corrects the current record of its submission (§7.4.16).
func (s *Submissions) Correct(ctx context.Context, id identity.Identity, key *write.Key, tenderID, submissionID uuid.UUID, in CorrectionInput) (sealing.Submission, bool, error) {
	if res, done, err := s.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return sealing.Submission{}, false, err
		}
		got, err := s.Get(ctx, id, tenderID, res.ID)
		return got, true, err
	}
	if err := s.d.Tenders.RequireTenderBDOrAdmin(ctx, id); err != nil {
		return sealing.Submission{}, false, err
	}
	t, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return sealing.Submission{}, false, err
	}
	old, err := s.find(ctx, id.TenantID, tenderID, submissionID)
	if err != nil {
		return sealing.Submission{}, false, err
	}
	if old.Corrected {
		return sealing.Submission{}, false, errcode.New(errcode.SubmissionAlreadyCorrected, "")
	}
	if mismatch(in, old) {
		return sealing.Submission{}, false, errcode.New(errcode.CorrectionMismatch, "")
	}
	body := in.SubmissionBody
	body.Kind, body.Envelope, body.GroupID, body.PackageID, body.RevisesID = old.Kind, old.Envelope, old.GroupID, old.PackageID, old.RevisesID
	issue, err := s.correctedIssue(ctx, t, old, body)
	if err != nil {
		return sealing.Submission{}, false, err
	}
	p, err := s.prepare(ctx, id, key, t, body, &old, issue)
	if err != nil {
		return sealing.Submission{}, false, err
	}
	return s.commit(ctx, id, key, t, p)
}

// correctedIssue is the Package side a correction of a vendor_package record restates, nil for another kind. It is sealed
// with the record and writes nothing to the Package (§7.4.16 step 4).
func (s *Submissions) correctedIssue(ctx context.Context, t lifecycle.Tender, old sealing.Submission, body sealing.SubmissionBody) (*packageIssue, error) {
	if old.Kind != sealing.SubmissionVendorPackage || old.PackageID == nil {
		return nil, nil
	}
	if n := len(body.InvitationIDs); n == 0 || n != distinctCount(body.InvitationIDs) {
		return nil, errcode.New(errcode.SubmissionReferenceInvalid, "").WithFields(errcode.FieldError{
			Field: "invitation_ids", Message: "names at least one invitation, each once",
		})
	}
	vendors, err := s.d.Packages.CorrectionVendors(ctx, t.TenantID, t.ID, *old.PackageID, body.InvitationIDs)
	if err != nil {
		return nil, err
	}
	issue := &packageIssue{packageID: *old.PackageID, vendors: vendors}
	if body.AboutDocumentVersion != nil {
		issue.roles, err = s.d.Packages.IssueRoles(ctx, t.TenantID)
	}
	return issue, err
}

// mismatch is a body that tries to change what a correction takes from the record it corrects (§7.4.16 step 3).
func mismatch(in CorrectionInput, old sealing.Submission) bool {
	sameID := func(a, b *uuid.UUID) bool { return a == nil || (b != nil && *a == *b) }
	return (in.SameKind != nil && *in.SameKind != old.Kind) ||
		(in.SameEnvelope != nil && (old.Envelope == nil || *in.SameEnvelope != *old.Envelope)) ||
		!sameID(in.SameGroup, old.GroupID) || !sameID(in.SamePackage, old.PackageID) || !sameID(in.RevisesID, old.RevisesID)
}

// find reads a record of the Tender.
func (s *Submissions) find(ctx context.Context, tenantID, tenderID, submissionID uuid.UUID) (sealing.Submission, error) {
	r, err := s.d.Store.Submission(ctx, tenantID, submissionID)
	if errors.Is(err, sealing.ErrNotFound) || (err == nil && r.TenderID != tenderID) {
		return sealing.Submission{}, errcode.New(errcode.SubmissionNotFound, "")
	}
	return r, err
}

// prepare makes the checks of §7.4.15 steps 3 to 12 (§7.4.16 steps 4 and 5 for a correction) and builds the record the
// seal covers, before anything is stored. issue is the checked Package side of a Package issue, nil otherwise.
func (s *Submissions) prepare(ctx context.Context, id identity.Identity, key *write.Key, t lifecycle.Tender, body sealing.SubmissionBody,
	corrects *sealing.Submission, issue *packageIssue,
) (preparedRecord, error) {
	body.SentAt = micro(body.SentAt)
	p := preparedRecord{body: body, corrects: corrects, recordedBy: id, documents: map[uuid.UUID]sealing.DocumentRef{}, issue: issue}
	if corrects == nil {
		if !slices.Contains(sealing.SubmissionKinds, body.Kind) {
			return p, errcode.New(errcode.ValidationFailed, "").WithFields(errcode.FieldError{Field: "kind", Message: "is not a Submission kind"})
		}
		if err := sealing.SubmissionState(body.Kind, t.State); err != nil {
			return p, err
		}
	}
	if err := body.CheckShape(); err != nil {
		return p, err
	}
	if err := sealing.CheckSentAt(body.SentAt, s.now(), t.ReceivedAt); err != nil {
		return p, err
	}
	if corrects == nil {
		if err := body.CheckProof(); err != nil {
			return p, err
		}
	}
	if err := s.checkDocuments(ctx, t, &p); err != nil {
		return p, err
	}
	if corrects == nil {
		if err := s.CheckReturnables(ctx, id, t, body.Kind); err != nil {
			return p, err
		}
	}
	if err := s.checkArtifacts(ctx, t, &p); err != nil {
		return p, err
	}
	if err := s.checkPackage(ctx, t, &p); err != nil {
		return p, err
	}
	if issue == nil && (body.PackageID != nil || len(body.InvitationIDs) > 0) {
		return p, errcode.New(errcode.SubmissionReferenceInvalid, "only the Package issue route names a Package or invitations")
	}
	if about := body.AboutDocumentVersion; issue != nil && about != nil && !slices.Contains(issue.roles, p.documents[*about].Role) {
		if corrects != nil {
			return p, errcode.New(errcode.SubmissionReferenceInvalid, "").WithFields(errcode.FieldError{
				Field: "about_document_version_id", Message: "is not a client addendum or clarification",
			})
		}
		return p, errcode.New(errcode.IssueNotProposed, "the document is not a client addendum or clarification")
	}
	if err := s.checkRevises(ctx, t, body, corrects); err != nil {
		return p, err
	}
	if err := s.checkEnvelope(ctx, t, &p); err != nil {
		return p, err
	}
	if err := s.checkItems(ctx, t, &p); err != nil {
		return p, err
	}
	if corrects != nil {
		if err := body.CheckProof(); err != nil {
			return p, err
		}
	}
	if body.Kind == sealing.SubmissionClarification && corrects == nil {
		p.holders = s.d.Tenders.Holders(ctx, t, id.UserID)
	}
	p.id, p.tenderID = SubmissionRecordID(id.TenantID, key), t.ID
	p.objectKey = "tenants/" + id.TenantID.String() + "/submissions/" + p.id.String() + "/record.json"
	var err error
	p.record, err = s.sealedRecord(ctx, id, t, &p)
	return p, err
}

// SubmissionRecordID is the record id a key and its request stand for, so a repeat of the same request after a lost
// lease finds the object it stored while a changed request under a released key gets an object of its own.
func SubmissionRecordID(tenantID uuid.UUID, key *write.Key) uuid.UUID {
	return uuid.NewSHA1(tenantID, []byte("submission:"+key.Value+":"+key.Fingerprint))
}

// checkDocuments checks the proof of delivery, the attachments and the document a record is about (§7.4.15 steps 5 and 8).
func (s *Submissions) checkDocuments(ctx context.Context, t lifecycle.Tender, p *preparedRecord) error {
	b := p.body
	ids := slices.Clone(b.AttachmentVersions)
	for _, id := range []*uuid.UUID{b.ProofDocumentVersion, b.AboutDocumentVersion} {
		if id != nil {
			ids = append(ids, *id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	refs, err := s.d.Store.DocumentVersions(ctx, t.TenantID, t.ID, ids)
	if err != nil {
		return err
	}
	for _, r := range refs {
		p.documents[r.ID] = r
	}
	for _, id := range ids {
		if _, ok := p.documents[id]; !ok {
			return errcode.New(errcode.SubmissionReferenceInvalid, "a named document is not an undeleted document of the Tender")
		}
	}
	if b.ProofDocumentVersion != nil && p.documents[*b.ProofDocumentVersion].Role != sealing.RoleProofOfDelivery {
		return errcode.New(errcode.SubmissionReferenceInvalid, "the proof of delivery is not a document with that role")
	}
	return s.d.Cited.CheckCitable(ctx, t.TenantID, ids)
}

// CheckReturnables applies the tenant's returnables hard stop to a main or revised offer (§7.4.15 step 5).
func (s *Submissions) CheckReturnables(ctx context.Context, id identity.Identity, t lifecycle.Tender, kind sealing.SubmissionKind) error {
	if !kind.IsOffer() {
		return nil
	}
	hardStop, err := s.d.Store.ReturnablesHardStop(ctx, t.TenantID)
	if err != nil || !hardStop {
		return err
	}
	_, fields, err := s.d.Returnables.Returnables(ctx, id, t.ID)
	if e, ok := errcode.As(err); ok && e.Code == errcode.KeyInformationNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	outstanding := 0
	for i := range fields {
		if fields[i].Returnable() && fields[i].ReturnableStatus() == documents.ReturnableOutstanding {
			outstanding++
		}
	}
	return sealing.CheckReturnables(kind, hardStop, outstanding)
}

// checkArtifacts checks that every included artifact is a sealed artifact of a Deliverable of the Tender, and that a main
// offer includes one of the compiled-offer Deliverable (§7.4.15 steps 6 and 8).
func (s *Submissions) checkArtifacts(ctx context.Context, t lifecycle.Tender, p *preparedRecord) error {
	ids := p.body.ArtifactIDs
	if len(ids) > 0 {
		refs, err := s.d.Store.SealedArtifacts(ctx, t.TenantID, t.ID, ids)
		if err != nil {
			return err
		}
		byID := map[uuid.UUID]sealing.SealedArtifactRef{}
		for _, r := range refs {
			byID[r.ID] = r
		}
		for _, id := range ids {
			r, ok := byID[id]
			if !ok {
				return errcode.New(errcode.SubmissionReferenceInvalid, "an included artifact is not a sealed artifact of the Tender")
			}
			if !slices.ContainsFunc(p.artifacts, func(a sealing.SealedArtifactRef) bool { return a.ID == id }) {
				p.artifacts = append(p.artifacts, r)
			}
		}
	}
	if p.body.Kind != sealing.SubmissionMainOffer && p.body.Kind != sealing.SubmissionRevisedOffer {
		return nil
	}
	var after *time.Time
	if p.body.Kind == sealing.SubmissionRevisedOffer {
		before, err := s.firstSealedAt(ctx, t, p.corrects)
		if err != nil {
			return err
		}
		made, err := s.d.Store.LatestRevisedOfferMake(ctx, t.TenantID, t.ID, before)
		if err != nil {
			return err
		}
		after = made
	}
	for _, a := range p.artifacts {
		if after != nil && !a.SealedAt.After(*after) {
			continue
		}
		role, err := s.d.Roles.DeliverableRole(ctx, t.TenantID, t.ID, a.DeliverableID)
		if errors.Is(err, authoring.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if role.Role == sealing.RoleCompiledOffer {
			return nil
		}
	}
	return errcode.New(errcode.OfferNotApproved, "")
}

// firstSealedAt is when the record a correction goes back to was sealed, or nil for a new record. A correction answers the
// decision that record answered, however many later ones are sealed (§7.4.16 step 4).
func (s *Submissions) firstSealedAt(ctx context.Context, t lifecycle.Tender, corrects *sealing.Submission) (*time.Time, error) {
	if corrects == nil {
		return nil, nil
	}
	first := *corrects
	for first.CorrectsID != nil {
		prior, err := s.find(ctx, t.TenantID, t.ID, *first.CorrectsID)
		if err != nil {
			return nil, err
		}
		first = prior
	}
	return &first.SealedAt, nil
}

// checkPackage checks the submission package a main or revised offer names (§7.4.15 step 9). Phase 1 has no package: the
// reader is nil and any package named is refused. A correction that names none takes the package of the record it corrects,
// whatever the package's state has become since.
func (s *Submissions) checkPackage(ctx context.Context, t lifecycle.Tender, p *preparedRecord) error {
	b := p.body
	offer := b.Kind == sealing.SubmissionMainOffer || b.Kind == sealing.SubmissionRevisedOffer
	if !offer || s.d.PackageReader == nil {
		if b.SubmissionPackageID != nil {
			return errcode.New(errcode.SubmissionReferenceInvalid, "a submission package is named only by a main or revised offer once Client Packaging is deployed")
		}
		return nil
	}
	id, kept := b.SubmissionPackageID, false
	if c := p.corrects; c != nil && c.SubmissionPackageID != nil && (id == nil || *id == *c.SubmissionPackageID) {
		id, kept = c.SubmissionPackageID, true
	}
	if id == nil {
		return errcode.New(errcode.SubmissionPackageRequired, "")
	}
	pkg, err := s.d.PackageReader.OfferPackage(ctx, t.TenantID, *id)
	if errors.Is(err, portcomm.ErrPackageNotFound) || err == nil && pkg.TenderID != t.ID {
		return errcode.New(errcode.SubmissionPackageNotReady, "the submission package is not a package of this Tender")
	}
	if err != nil {
		return err
	}
	p.pkg, p.lockPackage = &pkg, !kept
	if kept {
		return nil
	}
	if !pkg.Assembled {
		return errcode.New(errcode.SubmissionPackageNotReady, "")
	}
	if pkg.Kind != string(b.Kind) || !sameEnvelope(pkg.Envelope, b.Envelope) || !sameIDs(pkg.ArtifactIDs, b.ArtifactIDs) {
		return errcode.New(errcode.SubmissionPackageMismatch, "")
	}
	if pkg.Failed > 0 {
		return errcode.New(errcode.SubmissionPackageChecksFailed, "")
	}
	return nil
}

func sameEnvelope(a, b *string) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }

func sameIDs(a, b []uuid.UUID) bool {
	sorted := func(ids []uuid.UUID) []uuid.UUID {
		return slices.SortedFunc(slices.Values(ids), func(x, y uuid.UUID) int { return bytes.Compare(x[:], y[:]) })
	}
	return slices.Equal(sorted(a), sorted(b))
}

// CheckPackageRequest is what a package request names, checked as a main or revised offer would be: sealed artifacts of the
// Tender, an approved offer among them and an envelope that fits the Tender's mode (§7.4.25 step 4).
func (s *Submissions) CheckPackageRequest(ctx context.Context, t lifecycle.Tender, kind string, envelope *string, artifactIDs []uuid.UUID) error {
	p := preparedRecord{body: sealing.SubmissionBody{Kind: sealing.SubmissionKind(kind), Envelope: envelope, ArtifactIDs: artifactIDs}}
	if err := s.checkArtifacts(ctx, t, &p); err != nil {
		return err
	}
	two, err := s.twoEnvelope(ctx, t)
	if err != nil {
		return err
	}
	var group *uuid.UUID
	if envelope != nil {
		g := uuid.Nil
		group = &g
	}
	return sealing.CheckEnvelope(two, p.body.Kind, envelope, group, nil)
}

// checkRevises checks that a revised offer names the current offer record and that no other kind names one (§7.4.15
// step 7). A correction carries the reference of the record it corrects.
func (s *Submissions) checkRevises(ctx context.Context, t lifecycle.Tender, body sealing.SubmissionBody, corrects *sealing.Submission) error {
	if body.Kind != sealing.SubmissionRevisedOffer {
		if body.RevisesID != nil {
			return errcode.New(errcode.SubmissionReferenceInvalid, "only a revised offer names a revised record")
		}
		return nil
	}
	if corrects != nil {
		return nil
	}
	if body.RevisesID == nil {
		return errcode.New(errcode.SubmissionReferenceInvalid, "a revised offer names the record it revises")
	}
	records, err := s.d.Store.CurrentOfferRecords(ctx, t.TenantID, t.ID)
	if err != nil {
		return err
	}
	if !slices.Contains(sealing.CurrentOffer(records), *body.RevisesID) {
		return errcode.New(errcode.SubmissionReferenceInvalid, "the revised record is not the current offer")
	}
	return nil
}

// checkEnvelope reads the Tender's submission mode and applies the envelope rules (§7.4.15 step 11). A correction takes
// its envelope and group from the record it corrects.
func (s *Submissions) checkEnvelope(ctx context.Context, t lifecycle.Tender, p *preparedRecord) error {
	two, err := s.twoEnvelope(ctx, t)
	if err != nil {
		return err
	}
	p.two = two
	if p.corrects != nil {
		return nil
	}
	current, err := s.d.Store.CurrentEnvelopes(ctx, t.TenantID, t.ID)
	if err != nil {
		return err
	}
	return sealing.CheckEnvelope(two, p.body.Kind, p.body.Envelope, p.body.GroupID, current)
}

// twoEnvelope reads the latest Key Tender Information version: a Tender is in two-envelope mode when it holds the field
// submission_envelopes with value two and outcome found. No version, a missing field or another value is single-envelope.
func (s *Submissions) twoEnvelope(ctx context.Context, t lifecycle.Tender) (bool, error) {
	_, info, err := s.d.Keys.LatestKeyInformation(ctx, t.TenantID, t.ID)
	if errors.Is(err, documents.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	f, ok := info.Field(sealing.FieldEnvelopes)
	if !ok || f.Outcome != documents.OutcomeFound {
		return false, nil
	}
	v, _ := f.Interpretation["value"].(string)
	return v == sealing.EnvelopesTwo, nil
}

// checkItems checks the Register items a clarification record names: Drafted items of the Tender (§7.4.15 step 12). A
// correction restates the items its record issued.
func (s *Submissions) checkItems(ctx context.Context, t lifecycle.Tender, p *preparedRecord) error {
	ids := p.body.RegisterItemIDs
	if p.body.Kind != sealing.SubmissionClarification {
		if len(ids) > 0 {
			return errcode.New(errcode.SubmissionReferenceInvalid, "only a clarification names Register items")
		}
		return nil
	}
	if len(ids) == 0 {
		return errcode.New(errcode.SubmissionReferenceInvalid, "a clarification names at least one Register item")
	}
	items, err := s.d.Authoring.RegisterItems(ctx, p.recordedBy, t.ID, ids)
	if err != nil {
		return err
	}
	found := make([]uuid.UUID, len(items))
	for i, it := range items {
		found[i] = it.ID
	}
	if distinctCount(found) != distinctCount(ids) {
		return errcode.New(errcode.SubmissionReferenceInvalid, "a named Register item is not an item of the Tender")
	}
	for _, it := range items {
		if p.corrects == nil && it.State != authoring.ClarificationDrafted {
			return errcode.New(errcode.SubmissionReferenceInvalid, "a named Register item is not drafted")
		}
	}
	return nil
}

// sealedRecord builds the record the seal covers (§7.4.15 step 13): the record, the hashes of what it includes, the open
// gaps and the unresolved Register items, the issuer and, for a Package issue, the Package and its invitations.
func (s *Submissions) sealedRecord(ctx context.Context, id identity.Identity, t lifecycle.Tender, p *preparedRecord) (map[string]any, error) {
	b := p.body
	artifacts := make([]map[string]any, 0, len(p.artifacts))
	for _, a := range p.artifacts {
		artifacts = append(artifacts, map[string]any{"artifact_id": a.ID, "sealed_hash": a.SealedHash})
	}
	doc := func(v uuid.UUID) map[string]any {
		return map[string]any{"document_version_id": v, "content_hash": p.documents[v].ContentHash}
	}
	attachments := make([]map[string]any, 0, len(b.AttachmentVersions))
	for _, v := range b.AttachmentVersions {
		attachments = append(attachments, doc(v))
	}
	external := make([]sealing.ExternalInput, 0, len(b.ExternalInputs))
	external = append(external, b.ExternalInputs...)
	rec := map[string]any{
		"tenant_id": t.TenantID, "tender_id": t.ID, "submission_id": p.id, "kind": string(b.Kind), "channel": b.Channel,
		"sent_at": b.SentAt.UTC(), "issuer_id": id.UserID, "artifacts": artifacts, "external_inputs": external,
		"attachments": attachments, "invitations": []uuid.UUID{},
		"register_items": nonNil(b.RegisterItemIDs),
	}
	if b.Envelope != nil {
		rec["envelope"], rec["submission_group_id"] = *b.Envelope, *b.GroupID
	}
	if b.ProofDocumentVersion != nil {
		proof := doc(*b.ProofDocumentVersion)
		proof["kind"] = b.ProofKind
		rec["proof_of_delivery"] = proof
	}
	if b.AboutDocumentVersion != nil {
		rec["about_document"] = doc(*b.AboutDocumentVersion)
	}
	if err := s.sealStanding(ctx, t.TenantID, t.ID, rec); err != nil {
		return nil, err
	}
	if p.corrects != nil {
		rec["corrects_submission_id"] = p.corrects.ID
	}
	if p.pkg != nil {
		rec["submission_package_id"], rec["submission_package_hash"], rec["rules_hash"] = p.pkg.ID, p.pkg.Hash, p.pkg.RulesHash
	}
	if p.issue != nil {
		invitations := make([]map[string]any, len(b.InvitationIDs))
		for i, inv := range b.InvitationIDs {
			invitations[i] = map[string]any{"invitation_id": inv, "vendor_id": p.issue.vendors[i]}
		}
		rec["invitations"], rec["package_id"] = invitations, p.issue.packageID
	}
	return rec, nil
}

// sealStanding adds what stands on the Tender at the time of sealing: the open gaps, the unresolved Register items and
// the partners (§7.4.15 step 13).
func (s *Submissions) sealStanding(ctx context.Context, tenantID, tenderID uuid.UUID, rec map[string]any) error {
	inputs, err := s.d.Authoring.SealedInputs(ctx, tenantID, tenderID)
	if err != nil {
		return err
	}
	gaps := make([]map[string]any, 0, len(inputs.Gaps))
	for _, g := range inputs.Gaps {
		gap := map[string]any{"gap_id": g.ID, "source": string(g.Source)}
		if g.SubjectKey != nil {
			gap["subject_key"] = *g.SubjectKey
		}
		gaps = append(gaps, gap)
	}
	unresolved := make([]map[string]any, 0, len(inputs.Items))
	for _, it := range inputs.Items {
		unresolved = append(unresolved, map[string]any{"item_id": it.ID, "state": string(it.State), "round": it.Round})
	}
	rec["open_gaps"], rec["unresolved_register_items"] = gaps, unresolved
	if s.d.Partners == nil {
		return nil
	}
	// The partners as they stand, by id with no name; a later removal leaves the sealed record alone.
	roles, err := s.d.Partners.PartnerRoles(ctx, tenantID, tenderID)
	if err != nil {
		return err
	}
	partners := make([]map[string]any, len(roles))
	for i, r := range roles {
		partners[i] = map[string]any{"partner_id": r.ID, "role": r.Role}
	}
	rec["partners"] = partners
	return nil
}

func distinctCount(ids []uuid.UUID) int {
	seen := map[uuid.UUID]bool{}
	for _, id := range ids {
		seen[id] = true
	}
	return len(seen)
}

func nonNil[T any](v []T) []T {
	if v == nil {
		return []T{}
	}
	return v
}

// commit seals and stores the record outside any transaction, then writes it (§7.4.15 steps 14 to 22).
func (s *Submissions) commit(ctx context.Context, id identity.Identity, key *write.Key, t lifecycle.Tender, p preparedRecord) (sealing.Submission, bool, error) {
	var out stored
	res, replayed, err := s.d.Writes.Remote(ctx, id.TenantID, key, write.Remote{
		Lease:   s.d.Lease,
		Release: write.Refused,
		Call: func(ctx context.Context, repeat bool) error {
			var err error
			out, err = s.store(ctx, id, p, repeat)
			return err
		},
		Effect: func(ctx context.Context) (idempotency.Result, error) {
			return s.effect(ctx, id, p, out)
		},
	})
	if err != nil {
		return sealing.Submission{}, false, err
	}
	got, err := s.Get(ctx, id, t.ID, res.ID)
	return got, replayed, err
}

// sealedObject is the stored body: the canonical record with its signature and timestamp token.
type sealedObject struct {
	Record         json.RawMessage `json:"record"`
	RecordSHA256   string          `json:"record_sha256"`
	Signature      []byte          `json:"signature"`
	KeyVersion     int             `json:"key_version"`
	TimestampToken []byte          `json:"timestamp_token"`
	SealVersion    int             `json:"seal_version"`
	TSAProfile     string          `json:"tsa_profile"`
	SealedAt       time.Time       `json:"sealed_at"`
}

// store signs and timestamps the record, encrypts it under a data key of the tenant's erasure key and puts it with a
// conditional put, locked until ARTIFACT_LOCK_YEARS after its sent time (§7.4.15 step 14). An object already stored under
// the key is the one a lost attempt left, and is reused.
func (s *Submissions) store(ctx context.Context, id identity.Identity, p preparedRecord, repeat bool) (stored, error) {
	retain := p.body.SentAt.AddDate(s.d.LockYears, 0, 0)
	if repeat {
		out, ok, err := s.reuse(ctx, p.objectKey)
		if err != nil {
			return stored{}, err
		}
		// The lost attempt may have stored the record and stopped before the package was locked (§7.4.15 step 20).
		if ok {
			return out, s.lockPackage(ctx, p, retain)
		}
	}
	out, exists, err := s.putSealed(ctx, id.TenantID, p.id, p.tenderID, p.objectKey, p.record, retain)
	if err != nil {
		return stored{}, err
	}
	if err := s.lockPackage(ctx, p, retain); err != nil {
		return stored{}, err
	}
	if exists {
		out, _, rerr := s.reuse(ctx, p.objectKey)
		return out, rerr
	}
	return out, nil
}

// putSealed signs, timestamps and encrypts the record and puts it under the key with a conditional put. exists is true
// when an object is already stored there, which the caller reads back.
func (s *Submissions) putSealed(ctx context.Context, tenantID, recordID, tenderID uuid.UUID, objectKey string, record map[string]any, retain time.Time,
) (out stored, exists bool, err error) {
	seal, err := s.d.Sealer.Record(ctx, tenantID, record)
	if err != nil {
		return stored{}, false, err
	}
	body, err := json.Marshal(sealedObject{Record: seal.Canonical, RecordSHA256: seal.Hash, Signature: seal.Signature, KeyVersion: seal.KeyVersion,
		TimestampToken: seal.Token, SealVersion: seal.Version, TSAProfile: seal.TSAProfile, SealedAt: seal.SealedAt.UTC()})
	if err != nil {
		return stored{}, false, err
	}
	dataKey, err := s.d.RecordKeys.RecordsDataKey(ctx, tenantID, sealing.TableSubmission, recordID)
	if err != nil {
		return stored{}, false, err
	}
	defer dataKey.Close()
	wrapped := string(dataKey.Wrapped())
	ciphertext, err := envelope.SealAll(dataKey, body)
	if err != nil {
		return stored{}, false, errcode.Wrap(errcode.EncryptionUnavailable, "", err)
	}
	plainSum, storedSum := sha256.Sum256(body), sha256.Sum256(ciphertext)
	plainHash := hex.EncodeToString(plainSum[:])
	meta := map[string]string{metaWrappedKey: wrapped, metaTender: tenderID.String(), metaKeyVersion: strconv.Itoa(seal.KeyVersion),
		metaSealedAt: seal.SealedAt.UTC().Format(time.RFC3339Nano), metaSealedHash: plainHash, metaStoredHash: hex.EncodeToString(storedSum[:]),
		metaSealVersion: strconv.Itoa(seal.Version), metaTSAProfile: seal.TSAProfile}
	err = s.d.Sealed.PutSealed(ctx, objectKey, ciphertext, retain, meta)
	if errors.Is(err, port.ErrObjectExists) {
		return stored{}, true, nil
	}
	if err != nil {
		return stored{}, false, objectStoreError(err)
	}
	return stored{hash: plainHash, keyVersion: seal.KeyVersion, sealVersion: seal.Version, tsaProfile: seal.TSAProfile, sealedAt: seal.SealedAt}, false, nil
}

// lockPackage holds the package archive and its converted files in compliance mode as long as the record (§7.4.15 step 20).
// The call runs before the transaction, because no object-store call is made inside one.
func (s *Submissions) lockPackage(ctx context.Context, p preparedRecord, until time.Time) error {
	if p.pkg == nil || !p.lockPackage {
		return nil
	}
	for _, key := range p.pkg.ObjectKeys {
		if err := s.d.PackageObjects.LockUntil(ctx, key, until); err != nil {
			return objectStoreError(err)
		}
	}
	return nil
}

func objectStoreError(err error) error {
	if _, ok := errcode.As(err); ok {
		return err
	}
	return errcode.Wrap(errcode.ObjectStoreUnavailable, "", err)
}

// reuse reads the facts of the object an earlier attempt stored back from its metadata.
func (s *Submissions) reuse(ctx context.Context, objectKey string) (stored, bool, error) {
	_, meta, err := s.d.Sealed.GetSealed(ctx, objectKey)
	if errors.Is(err, port.ErrObjectMissing) {
		return stored{}, false, nil
	}
	if err != nil {
		return stored{}, false, objectStoreError(err)
	}
	version, verr := strconv.Atoi(meta[metaKeyVersion])
	at, terr := time.Parse(time.RFC3339Nano, meta[metaSealedAt])
	hash := meta[metaSealedHash]
	if verr != nil || terr != nil || hash == "" {
		return stored{}, false, errcode.Wrap(errcode.InternalError, "", fmt.Errorf("sealed record %s has no key version, time or hash", objectKey))
	}
	sealVersion, tsaProfile := sealFacts(meta)
	return stored{hash: hash, keyVersion: version, sealVersion: sealVersion, tsaProfile: tsaProfile, sealedAt: at}, true, nil
}

// effect writes the record in the transaction: the record, its evidence entry and event, the moves of its kind, the issue
// of the Register items it names, and the cited marks (§7.4.15 steps 15 to 21, §7.4.16 steps 7 to 9).
func (s *Submissions) effect(ctx context.Context, id identity.Identity, p preparedRecord, out stored) (idempotency.Result, error) {
	cur, err := s.d.Tenders.Lock(ctx, id.TenantID, p.tenderID)
	if err != nil {
		return idempotency.Result{}, err
	}
	b := p.body
	var current []sealing.EnvelopeRecord
	if p.corrects == nil {
		if err := sealing.SubmissionState(b.Kind, cur.State); err != nil {
			return idempotency.Result{}, err
		}
		if current, err = s.d.Store.CurrentEnvelopes(ctx, cur.TenantID, cur.ID); err != nil {
			return idempotency.Result{}, err
		}
		if err := sealing.CheckEnvelope(p.two, b.Kind, b.Envelope, b.GroupID, current); err != nil {
			return idempotency.Result{}, err
		}
	}
	rec := sealing.Submission{
		ID: p.id, TenantID: cur.TenantID, TenderID: cur.ID, Kind: b.Kind, Channel: b.Channel, SentAt: b.SentAt, IssuedBy: id.UserID,
		Envelope: b.Envelope, GroupID: b.GroupID, RevisesID: b.RevisesID, PackageID: b.PackageID, AboutDocumentVersionID: b.AboutDocumentVersion,
		ProofDocumentVersionID: b.ProofDocumentVersion, ProofKind: b.ProofKind, IncludedArtifactIDs: nonNil(b.ArtifactIDs), SealedObjectKey: p.objectKey,
		SealedHash: out.hash, SealKeyVersion: out.keyVersion, SealVersion: out.sealVersion, TSAProfile: out.tsaProfile, SealedAt: out.sealedAt,
		Source: sealing.SourceManual,
	}
	if p.pkg != nil {
		rec.SubmissionPackageID, rec.SubmissionPackageHash = &p.pkg.ID, &p.pkg.Hash
		if p.lockPackage {
			if err := s.stillAssembled(ctx, cur, p); err != nil {
				return idempotency.Result{}, err
			}
		}
	}
	if p.corrects != nil {
		rec.CorrectsID = &p.corrects.ID
	}
	if err := s.d.Store.InsertSubmission(ctx, rec); errors.Is(err, sealing.ErrAlreadyCorrected) {
		return idempotency.Result{}, errcode.New(errcode.SubmissionAlreadyCorrected, "")
	} else if err != nil {
		return idempotency.Result{}, err
	}
	if p.issue != nil && p.corrects == nil {
		if err := s.d.Packages.ApplyIssue(ctx, id, rec.TenderID, p.issue.packageID, p.issue.version, b.InvitationIDs, b.AboutDocumentVersion,
			rec.ID); err != nil {
			return idempotency.Result{}, err
		}
	}
	if err := s.d.Cited.MarkCited(ctx, rec.TenantID, rec.TenderID, citedVersions(b)); err != nil {
		return idempotency.Result{}, err
	}
	if err := s.acknowledgeAddendum(ctx, id, p, rec); err != nil {
		return idempotency.Result{}, err
	}
	if p.corrects != nil {
		return s.corrected(ctx, id, rec)
	}
	return s.recorded(ctx, id, cur, rec, current, b.RegisterItemIDs, p.holders, b.InvitationIDs)
}

// stillAssembled refuses a package that moved to superseded since step 9, with the Tender row locked (§7.4.15 step 15).
func (s *Submissions) stillAssembled(ctx context.Context, cur lifecycle.Tender, p preparedRecord) error {
	pkg, err := s.d.PackageReader.OfferPackage(ctx, cur.TenantID, p.pkg.ID)
	if errors.Is(err, portcomm.ErrPackageNotFound) || err == nil && !pkg.Assembled {
		return errcode.New(errcode.SubmissionPackageNotReady, "")
	}
	return err
}

// acknowledgeAddendum marks the `addendum_acknowledged` returnable of the addendum a client letter names supplied, and
// appends the mark's entry when it changed (§7.4.15 step 20, §2.8.1).
func (s *Submissions) acknowledgeAddendum(ctx context.Context, id identity.Identity, p preparedRecord, rec sealing.Submission) error {
	about := rec.AboutDocumentVersionID
	if rec.Kind != sealing.SubmissionClientLetter || about == nil || p.documents[*about].Role != documents.RoleAddendum {
		return nil
	}
	at := s.now()
	changed, err := s.d.Addenda.AcknowledgeAddendum(ctx, rec.TenantID, rec.TenderID, *about, id.UserID, at)
	if err != nil || !changed {
		return err
	}
	_, err = s.d.Evidence.Append(ctx, evidence.Draft{
		ID: s.newID(), TenantID: rec.TenantID, ChainKey: rec.TenderID, OccurredAt: at, EntryType: documents.EntryReturnableMark,
		Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, TraceID: id.RequestID,
		Payload: documents.AddendumMarkedFacts(*about, documents.ReturnableSupplied),
	})
	return err
}

// citedVersions are the document versions a record cites: the proof, the attachments and the document it is about
// (§7.4.15 step 20).
func citedVersions(b sealing.SubmissionBody) []uuid.UUID {
	out := slices.Clone(b.AttachmentVersions)
	for _, v := range []*uuid.UUID{b.ProofDocumentVersion, b.AboutDocumentVersion} {
		if v != nil {
			out = append(out, *v)
		}
	}
	return out
}

func (s *Submissions) corrected(ctx context.Context, id identity.Identity, rec sealing.Submission) (idempotency.Result, error) {
	if _, err := s.d.Evidence.Append(ctx, evidence.Draft{
		ID: s.newID(), TenantID: rec.TenantID, ChainKey: rec.TenderID, OccurredAt: s.now(), EntryType: sealing.EntrySubmissionCorrected,
		Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, TraceID: id.RequestID,
		Payload: map[string]any{"corrected_submission_id": *rec.CorrectsID, "submission_id": rec.ID, "sealed_hash": rec.SealedHash},
	}); err != nil {
		return idempotency.Result{}, err
	}
	return idempotency.Result{Status: 201, Type: resultSubmission, ID: rec.ID}, nil
}

func (s *Submissions) recorded(ctx context.Context, id identity.Identity, cur lifecycle.Tender, rec sealing.Submission, current []sealing.EnvelopeRecord,
	items, holders, invitations []uuid.UUID,
) (idempotency.Result, error) {
	e, err := s.appendRecorded(ctx, id, rec)
	if err != nil {
		return idempotency.Result{}, err
	}
	move := portlc.SubmissionMove{SubmissionID: rec.ID, Kind: string(rec.Kind)}
	if rec.Kind == sealing.SubmissionMainOffer {
		move.MoveTender = rec.Envelope == nil || sealing.PairComplete(*rec.GroupID, *rec.Envelope, current)
	}
	if rec.Kind == sealing.SubmissionRevisedOffer {
		move.MoveTender = true
	}
	if err := s.d.Moves.ApplySubmission(ctx, id, cur, move); err != nil {
		return idempotency.Result{}, err
	}
	if rec.Kind == sealing.SubmissionClarification {
		if err := s.d.Authoring.IssueItems(ctx, id, cur.ID, cur.ClarificationDeadline, cur.Restricted, holders, items, authoring.SubmissionRecord{ID: rec.ID, TenderID: rec.TenderID,
			Kind: authoring.SubmissionClarification, SentAt: rec.SentAt}); err != nil {
			return idempotency.Result{}, err
		}
	}
	return idempotency.Result{Status: 201, Type: resultSubmission, ID: rec.ID}, s.announce(ctx, id, cur, rec, e.Seq, invitations)
}

// appendRecorded appends SubmissionRecorded for a record just inserted (§7.4.15 step 21).
func (s *Submissions) appendRecorded(ctx context.Context, id identity.Identity, rec sealing.Submission) (evidence.Entry, error) {
	facts := map[string]any{"submission_id": rec.ID, "kind": string(rec.Kind), "channel": rec.Channel, "sent_at": rec.SentAt.UTC().Format(time.RFC3339Nano),
		"sealed_hash": rec.SealedHash, "seal_key_version": rec.SealKeyVersion}
	if rec.Envelope != nil {
		facts["envelope"], facts["submission_group_id"] = *rec.Envelope, *rec.GroupID
	}
	return s.d.Evidence.Append(ctx, evidence.Draft{
		ID: s.newID(), TenantID: rec.TenantID, ChainKey: rec.TenderID, OccurredAt: s.now(), EntryType: sealing.EntrySubmissionRecorded,
		Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, TraceID: id.RequestID, Payload: facts,
	})
}

// announce enqueues TenderSubmissionIssued (§6.2.4.3).
func (s *Submissions) announce(ctx context.Context, id identity.Identity, cur lifecycle.Tender, rec sealing.Submission, chainSeq int64,
	invitations []uuid.UUID,
) error {
	to, err := recipients(ctx, s.d.Tenders, cur, id.UserID)
	if err != nil {
		return err
	}
	source := "person"
	if rec.Source == sealing.SourceConnector {
		source = sealing.SourceConnector
	}
	p := map[string]any{
		"tender_id": rec.TenderID, "submission_id": rec.ID, "kind": string(rec.Kind), "channel": rec.Channel, "source": source,
		"sent_at": rec.SentAt.UTC(), "issuer_id": rec.IssuedBy, "sealed_hash": rec.SealedHash, "included_artifact_ids": nonNil(rec.IncludedArtifactIDs),
		"invitation_ids": nonNil(invitations), "recipients": to, "occurred_at": s.now().UTC(), "chain_seq": chainSeq,
	}
	if rec.Envelope != nil {
		p["envelope"], p["submission_group_id"] = *rec.Envelope, *rec.GroupID
	}
	if rec.PackageID != nil {
		p["package_id"] = *rec.PackageID
	}
	if rec.RevisesID != nil {
		p["revises_submission_id"] = *rec.RevisesID
	}
	return s.d.Outbox.Enqueue(ctx, port.Event{Type: sealing.EventSubmissionIssued, TenantID: rec.TenantID, OrderingKey: rec.TenderID,
		Subject: rec.TenderID.String(), Payload: p})
}

// Get reads a record of the Tender (§7.4.23).
func (s *Submissions) Get(ctx context.Context, id identity.Identity, tenderID, submissionID uuid.UUID) (sealing.Submission, error) {
	if _, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return sealing.Submission{}, err
	}
	return s.find(ctx, id.TenantID, tenderID, submissionID)
}

// Content opens the decrypted sealed record of a record of the Tender (§7.4.23 step 5).
func (s *Submissions) Content(ctx context.Context, id identity.Identity, tenderID, submissionID uuid.UUID) (Content, error) {
	rec, err := s.Get(ctx, id, tenderID, submissionID)
	if err != nil {
		return Content{}, err
	}
	body, meta, err := s.d.Sealed.GetSealed(ctx, rec.SealedObjectKey)
	if errors.Is(err, port.ErrObjectMissing) {
		return Content{}, integrityFailure(s.d.Metrics, s.d.Log, integrityKindSubmission, integrityMissing, rec.ID, err)
	}
	if err != nil {
		return Content{}, objectStoreError(err)
	}
	plain, err := openSealedCopy(ctx, s.d.RecordKeys, s.d.Metrics, s.d.Log, sealedCopy{kind: integrityKindSubmission, table: sealing.TableSubmission,
		tenantID: rec.TenantID, rowID: rec.ID, wrapped: meta[metaWrappedKey], hash: rec.SealedHash}, body)
	if err != nil {
		return Content{}, err
	}
	return Content{MediaType: "application/json", Name: rec.ID.String() + ".json", Body: io.NopCloser(bytes.NewReader(plain))}, nil
}

// List reads a page of the Tender's records, newest sent first (§7.4.23).
func (s *Submissions) List(ctx context.Context, id identity.Identity, tenderID uuid.UUID, f sealing.SubmissionFilter) ([]sealing.Submission, bool, error) {
	if _, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return nil, false, err
	}
	limit := f.Limit
	f.Limit = limit + 1
	rows, err := s.d.Store.Submissions(ctx, id.TenantID, tenderID, f)
	if err != nil {
		return nil, false, err
	}
	more := len(rows) > limit
	if more {
		rows = rows[:limit]
	}
	return rows, more, nil
}
