package sealing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	libenv "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	portseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/filecontent"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing/pdftext"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	resultApproval = "artifact_approval"
	defaultOutcome = "approved"
	approverLevel  = "approver"
)

// ApproveInput is the request of the Deliverable approval (§5.2.4.2.5).
type ApproveInput struct {
	ArtifactID   uuid.UUID
	RenderedHash string
	Outcome      string
}

// Approved is a sealed artifact with the checks of the moment it was approved.
type Approved struct {
	Artifact sealing.Artifact
	Checks   Checks
}

// ready is an approval whose checks passed and that holds what sealing needs (§7.4.13 steps 5 to 12).
type ready struct {
	t        lifecycle.Tender
	d        authoring.Deliverable
	artifact sealing.Artifact
	step     portlc.Step
	checks   Checks
	authTime time.Time
	image    []byte
	imageHex string
	reuse    *port.SealedInfo
	// packages is the plan of the package workflows a package list approval starts; nil for any other Deliverable.
	packages any
	// completed marks a step an earlier attempt already completed, so this one makes no completion call.
	completed bool
}

// sealState is what the peer calls produced: the seal to record and the citations the artifact freezes.
type sealState struct {
	seal     sealing.ArtifactSeal
	cited    []uuid.UUID
	attached bool
}

// claimApproval holds the artifact for this approval. A refusal rolls the claim's transaction back (§7.4.13 step 12).
func (s *ArtifactService) claimApproval(ctx context.Context, key string, a sealing.Artifact) error {
	if err := s.d.Idempotency.SetPending(ctx, a.TenantID, key, resultApproval, a.ID); err != nil {
		return err
	}
	if err := s.stillRendered(ctx, a.TenantID, a.ID); err != nil {
		return err
	}
	return s.requireCleanNative(ctx, a)
}

// requireCleanNative refuses an artifact whose native file the scan has not cleared (§7.3.7 step 16).
func (s *ArtifactService) requireCleanNative(ctx context.Context, a sealing.Artifact) error {
	if a.RenderingTemplate != sealing.TemplateNativeFile {
		return nil
	}
	_, err := s.nativeVersion(ctx, a)
	return err
}

// Approve seals the Deliverable's live artifact under the approver's name and completes the approval step. The
// artifact is sealed first and the workflow advances second (§7.4.13).
func (s *ArtifactService) Approve(ctx context.Context, id identity.Identity, key *write.Key, tenderID, deliverableID uuid.UUID,
	in ApproveInput,
) (Approved, bool, error) {
	defer s.stage("total")()
	if res, done, err := s.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return Approved{}, false, err
		}
		out, err := s.replayed(ctx, id, tenderID, deliverableID, res)
		return out, true, err
	}
	r, err := s.prepare(ctx, id, tenderID, deliverableID, in)
	if err != nil {
		return Approved{}, false, err
	}
	var st sealState
	res, replayed, err := s.d.Writes.Remote(ctx, id.TenantID, key, write.Remote{
		Lease: s.d.Lease,
		// The artifact's lock orders this claim against a render: a committed one is seen here, and a later one sees the
		// key row and is refused (LLD §7.4.13 step 12, §7.4.10 step 7).
		Claimed: func(ctx context.Context) error {
			return s.claimApproval(ctx, key.Value, r.artifact)
		},
		Call: func(ctx context.Context, _ bool) error {
			var err error
			if st.seal, st.cited, err = s.seal(ctx, id, r); err != nil {
				return err
			}
			if st.attached = r.completed; st.attached {
				return nil
			}
			st.attached, err = s.advance(ctx, id, r, in.Outcome)
			return err
		},
		Effect: func(ctx context.Context) (idempotency.Result, error) { return s.record(ctx, id, r, st) },
	})
	if err != nil {
		return Approved{}, false, err
	}
	return s.answer(ctx, id, res, replayed, r.checks)
}

// WithPricing sets the Commercial module's pricing reads, which feed the stale-pricing checks (§7.4.12 step 6).
func (s *ArtifactService) WithPricing(p portcomm.PricingReads) *ArtifactService {
	s.d.Pricing = p
	return s
}

// WithPackageStages sets the Procurement module's start of the package workflows. It is set after construction
// because the Packages service is built after the artifact service.
func (s *ArtifactService) WithPackageStages(p portseal.PackageStageStarter) *ArtifactService {
	s.d.PackageStages = p
	return s
}

// stage starts timing a step of §14.2. Calling the returned function records it on approval_stage_duration_seconds.
func (s *ArtifactService) stage(name string) func() {
	start := s.now()
	return func() { s.d.Metrics.ApprovalStage(name, s.now().Sub(start)) }
}

// answer turns the stored result into the response, or into the conflict an unattached artifact answers.
func (s *ArtifactService) answer(ctx context.Context, id identity.Identity, res idempotency.Result, replayed bool, checks Checks) (Approved, bool, error) {
	if res.Status == 409 {
		return Approved{}, replayed, errcode.New(errcode.StepAlreadyCompleted, "").With("artifact_id", res.ID)
	}
	a, err := s.d.Store.Artifact(ctx, id.TenantID, res.ID)
	if err == nil {
		a, err = s.withReason(ctx, id.TenantID, a)
	}
	if err != nil {
		return Approved{}, replayed, err
	}
	checks.ArtifactID, checks.RenderedHash = &a.ID, &a.RenderedHash
	return Approved{Artifact: a, Checks: checks}, replayed, nil
}

// replayed answers a completed key with its first answer; the checks are read again.
func (s *ArtifactService) replayed(ctx context.Context, id identity.Identity, tenderID, deliverableID uuid.UUID, res idempotency.Result) (Approved, error) {
	var checks Checks
	t, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false)
	if err != nil {
		return Approved{}, err
	}
	if res.Status != 409 {
		d, err := s.deliverable(ctx, id.TenantID, tenderID, deliverableID)
		if err != nil {
			return Approved{}, err
		}
		if checks, err = s.checks(ctx, id, t, d); err != nil {
			return Approved{}, err
		}
	}
	out, _, err := s.answer(ctx, id, res, true, checks)
	return out, err
}

// prepare runs steps 1 to 12 of §7.4.13 before anything is sealed.
func (s *ArtifactService) prepare(ctx context.Context, id identity.Identity, tenderID, deliverableID uuid.UUID, in ApproveInput) (ready, error) {
	var r ready
	var err error
	if r.authTime, err = time.Parse(time.RFC3339, id.AuthTime); err != nil {
		return r, errcode.New(errcode.FreshAuthenticationRequired, "")
	}
	r.authTime = micro(r.authTime)
	if r.t, err = s.d.Tenders.Load(ctx, id, tenderID, access.LevelApprove, true); err != nil {
		return r, err
	}
	if r.d, err = s.deliverable(ctx, id.TenantID, tenderID, deliverableID); err != nil {
		return r, err
	}
	if r.d.State != authoring.DeliverableAwaitingApproval {
		return r, errcode.New(errcode.DeliverableNotAwaitingApproval, "")
	}
	if id.LevelIn(r.d.OwningDepartmentID) < identity.LevelApprover {
		return r, errcode.New(errcode.RoleInsufficient, "")
	}
	if r.artifact, err = s.d.Store.Rendered(ctx, id.TenantID, deliverableID); errors.Is(err, sealing.ErrNotFound) {
		return r, errcode.New(errcode.NoRenderedArtifact, "")
	} else if err != nil {
		return r, err
	}
	if in.ArtifactID != r.artifact.ID || in.RenderedHash != r.artifact.RenderedHash {
		return r, errcode.New(errcode.ArtifactNotCurrent, "")
	}
	if err := s.requireCleanNative(ctx, r.artifact); err != nil {
		return r, err
	}
	done := s.stage("step_read")
	r.step, err = s.approvalStep(ctx, id, r.d)
	if e, ok := errcode.As(err); ok && e.Code == errcode.StepNotOpen {
		r.step, r.completed, err = s.completedStep(ctx, id, r.artifact.ID, err)
	}
	done()
	if err != nil {
		return r, err
	}
	if r.reuse, err = s.existingSeal(ctx, id, r); err != nil {
		return r, err
	}
	// A stored seal is finished as it was signed; without one, the artifact must still hold the current content
	// (§7.3.10 step 2).
	if r.reuse == nil {
		current, err := s.d.Handoff.SourceVersions(ctx, id.TenantID, r.d)
		if err != nil {
			return r, err
		}
		if !slices.Equal(current, r.artifact.SourceVersions) {
			return r, errcode.New(errcode.ArtifactNotCurrent, "")
		}
	}
	done = s.stage("checks")
	r.checks, err = s.checks(ctx, id, r.t, r.d)
	done()
	if err != nil {
		return r, err
	}
	if !r.checks.Satisfied() {
		return r, errcode.New(errcode.PriceDecisionRequired, "")
	}
	violated, err := s.d.Handoff.TwoPersonViolation(ctx, id.TenantID, r.d, id.UserID)
	if err != nil {
		return r, err
	}
	if violated {
		return r, errcode.New(errcode.TwoPersonRuleViolation, "")
	}
	if r.packages, err = s.planPackageList(ctx, id, r.t.ID, r.d); err != nil {
		return r, err
	}
	if r.reuse == nil {
		r.image, r.imageHex, err = s.d.Signatures.Signature(ctx, id.TenantID, id.UserID)
	}
	return r, err
}

// planPackageList runs the reads of the package workflows when the Deliverable is the package list: the Deliverable
// of a subcontractor_procurement Stage without a Package that its profile names package_list (§7.4.13 steps 9 and
// 32). With no starter, as in phase 1, and for any other Deliverable the plan is nil.
func (s *ArtifactService) planPackageList(ctx context.Context, id identity.Identity, tenderID uuid.UUID, d authoring.Deliverable) (any, error) {
	if s.d.PackageStages == nil || d.PackageID != nil {
		return nil, nil
	}
	role, err := s.d.Roles.DeliverableRole(ctx, id.TenantID, tenderID, d.ID)
	if err != nil {
		return nil, err
	}
	if role.Role != rolePackageList || role.StageType != lifecycle.StageSubcontractorProcurement {
		return nil, nil
	}
	return s.d.PackageStages.PlanPackageStages(ctx, id, tenderID)
}

// approvalStep finds the open task at the Deliverable's approval node, held by the caller (§7.4.13 step 7).
func (s *ArtifactService) approvalStep(ctx context.Context, id identity.Identity, d authoring.Deliverable) (portlc.Step, error) {
	if d.Nodes.Approve == nil {
		return portlc.Step{}, errcode.New(errcode.StepNotOpen, "")
	}
	stage, err := s.d.Tenders.Stage(ctx, id.TenantID, d.TenderID, d.StageID)
	if err != nil {
		return portlc.Step{}, err
	}
	if stage.InstanceID == nil {
		return portlc.Step{}, errcode.New(errcode.StepNotOpen, "")
	}
	steps, err := s.d.Engine.OpenSteps(ctx, id, stage.InstanceID, nil)
	if err != nil {
		return portlc.Step{}, approvalEngineError(err)
	}
	i := slices.IndexFunc(steps, func(st portlc.Step) bool { return st.NodeKey == *d.Nodes.Approve })
	switch {
	case i < 0:
		return portlc.Step{}, errcode.New(errcode.StepNotOpen, "")
	case !slices.Contains(steps[i].Holders, id.UserID):
		return portlc.Step{}, errcode.New(errcode.NotStepHolder, "")
	}
	return steps[i], nil
}

// completedStep is the approval step the caller completed in an attempt whose write failed: the artifact's sealed
// object names the task and the caller, and the engine holds the caller's completion (§7.4.13 step 34). Otherwise it
// answers the refusal it was given.
func (s *ArtifactService) completedStep(ctx context.Context, id identity.Identity, artifactID uuid.UUID, refusal error) (portlc.Step, bool, error) {
	info, err := s.d.Sealed.HeadSealed(ctx, sealing.SealedKey(id.TenantID, artifactID))
	if errors.Is(err, port.ErrObjectMissing) {
		return portlc.Step{}, false, refusal
	}
	if err != nil {
		return portlc.Step{}, false, err
	}
	taskID, err := uuid.Parse(info.Metadata[metaTask])
	if err != nil || info.Metadata[metaApprover] != id.UserID.String() {
		return portlc.Step{}, false, refusal
	}
	task, err := s.d.Steps.Task(ctx, id, taskID)
	if err != nil {
		return portlc.Step{}, false, approvalEngineError(err)
	}
	if !task.CompletedBy(id.UserID) {
		return portlc.Step{}, false, refusal
	}
	return portlc.Step{ID: taskID}, true, nil
}

// existingSeal finds a sealed object a failed attempt left under the artifact's key. The same approver on the same
// task reuses it; any other caller finds the seal pending (§7.4.13 step 6).
func (s *ArtifactService) existingSeal(ctx context.Context, id identity.Identity, r ready) (*port.SealedInfo, error) {
	info, err := s.d.Sealed.HeadSealed(ctx, sealing.SealedKey(id.TenantID, r.artifact.ID))
	if errors.Is(err, port.ErrObjectMissing) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if info.Metadata[metaApprover] != id.UserID.String() || info.Metadata[metaTask] != r.step.ID.String() {
		return nil, errcode.New(errcode.ArtifactSealPending, "")
	}
	return &info, nil
}

// seal builds the PAdES document and stores it under object lock, or rebuilds the seal from the object a failed attempt
// stored (§7.4.13 steps 13 to 15).
func (s *ArtifactService) seal(ctx context.Context, id identity.Identity, r ready) (sealing.ArtifactSeal, []uuid.UUID, error) {
	versions, err := s.d.Handoff.ContentVersions(ctx, id.TenantID, r.artifact.SourceVersions)
	if err != nil {
		return sealing.ArtifactSeal{}, nil, err
	}
	return s.sealWith(ctx, id, r, versions)
}

// sealWith is seal with the content versions already read.
func (s *ArtifactService) sealWith(ctx context.Context, id identity.Identity, r ready, versions map[uuid.UUID]authoring.ContentVersion,
) (sealing.ArtifactSeal, []uuid.UUID, error) {
	var err error
	seal := sealing.ArtifactSeal{
		ObjectKey: sealing.SealedKey(id.TenantID, r.artifact.ID), ApproverID: id.UserID, DepartmentID: r.d.OwningDepartmentID, AuthTime: r.authTime,
	}
	if r.reuse != nil {
		seal, err = reused(seal, r.reuse.Metadata)
	} else {
		seal, err = s.build(ctx, id, r, seal, versions)
	}
	if err != nil {
		return seal, nil, err
	}
	cited := citedBy(versions)
	frozen, err := json.Marshal(map[string]any{"source_versions": r.artifact.SourceVersions, "cited_document_versions": cited})
	if err != nil {
		return seal, nil, err
	}
	seal.Protected, err = s.d.Crypto.Encrypt(ctx, id.TenantID, tableArtifact, r.artifact.ID, frozen)
	return seal, cited, err
}

// reused reads the facts of the earlier attempt's sealed object back from its metadata. An object without a readable
// key version, seal time or hash answers INTERNAL_ERROR.
func reused(seal sealing.ArtifactSeal, meta map[string]string) (sealing.ArtifactSeal, error) {
	version, verr := strconv.Atoi(meta[metaKeyVersion])
	sealedAt, terr := time.Parse(time.RFC3339Nano, meta[metaSealedAt])
	if verr != nil || terr != nil || meta[metaSealedHash] == "" {
		return seal, errcode.Wrap(errcode.InternalError, "", errors.New("the sealed object has no readable key version, seal time or hash"))
	}
	seal.Hash, seal.SignatureImageHash, seal.KeyVersion, seal.SealedAt = meta[metaSealedHash], meta[metaSignature], version, sealedAt
	_, seal.TSAProfile = sealFacts(meta)
	if h := meta[metaEmbeddedHash]; h != "" {
		seal.EmbeddedFileHash = &h
	}
	if at, err := time.Parse(time.RFC3339Nano, meta[metaAuthTime]); err == nil {
		seal.AuthTime = at
	}
	return seal, nil
}

// build seals the rendered bytes, or a wrapper that carries the native file, and stores the encrypted object.
func (s *ArtifactService) build(ctx context.Context, id identity.Identity, r ready, seal sealing.ArtifactSeal,
	versions map[uuid.UUID]authoring.ContentVersion,
) (sealing.ArtifactSeal, error) {
	pdf, native, err := s.sourcePDF(ctx, r.artifact, versions)
	if err != nil {
		return seal, err
	}
	sealed, err := s.d.PDF.SealPDF(ctx, id.TenantID, port.PDFSeal{
		PDF: pdf, SignatureImage: r.image, ApproverID: id.UserID, DepartmentID: r.d.OwningDepartmentID, RoleLevel: approverLevel,
		AuthTime: r.authTime, SignatureImageHash: r.imageHex,
	})
	if err != nil {
		return seal, err
	}
	sum := sha256.Sum256(sealed.PDF)
	seal.Hash, seal.SignatureImageHash, seal.KeyVersion, seal.SealedAt = hex.EncodeToString(sum[:]), r.imageHex, sealed.KeyVersion, sealed.SealedAt
	seal.TSAProfile = sealed.TSAProfile
	done := s.stage("data_key")
	dataKey, err := s.d.RecordKeys.RecordsDataKey(ctx, id.TenantID, tableArtifact, r.artifact.ID)
	done()
	if err != nil {
		return seal, err
	}
	defer dataKey.Close()
	meta := map[string]string{
		metaTender: r.t.ID.String(), metaApprover: id.UserID.String(), metaRoles: strings.Join(id.Roles, ","), metaDepartments: departmentList(id),
		metaTask: r.step.ID.String(), metaAuthTime: r.authTime.UTC().Format(time.RFC3339Nano), metaSignature: r.imageHex,
		metaDepartment: r.d.OwningDepartmentID.String(), metaKeyVersion: strconv.Itoa(sealed.KeyVersion), metaWrappedKey: string(dataKey.Wrapped()),
		metaSealedHash: seal.Hash, metaSealedAt: sealed.SealedAt.UTC().Format(time.RFC3339Nano), metaTSAProfile: sealed.TSAProfile,
	}
	retain := sealed.SealedAt.AddDate(s.d.LockYears, 0, 0)
	if native != nil {
		seal.EmbeddedFileHash = &r.artifact.RenderedHash
		meta[metaEmbeddedHash] = r.artifact.RenderedHash
		if err := s.putEmbedded(ctx, sealing.EmbeddedKey(id.TenantID, r.artifact.ID), r.artifact, native, retain, meta); err != nil {
			return seal, err
		}
	}
	err = s.put(ctx, seal.ObjectKey, dataKey, sealed.PDF, retain, meta)
	if errors.Is(err, port.ErrObjectExists) {
		err = errcode.New(errcode.ArtifactSealPending, "")
	}
	return seal, err
}

// put encrypts the bytes under the data key and stores them under object lock, and returns port.ErrObjectExists when
// the key holds an object. The object's metadata carries the hash of its stored bytes for the durability reconciler.
func (s *ArtifactService) put(ctx context.Context, key string, dataKey *libenv.DataKey, plain []byte, retain time.Time, meta map[string]string) error {
	object, err := envelope.SealAll(dataKey, plain)
	if err != nil {
		return errcode.Wrap(errcode.EncryptionUnavailable, "", err)
	}
	stored := sha256.Sum256(object)
	meta = maps.Clone(meta)
	meta[metaStoredHash] = hex.EncodeToString(stored[:])
	done := s.stage("object_put")
	err = s.d.Sealed.PutSealed(ctx, key, object, retain, meta)
	done()
	return err
}

// putEmbedded stores the native file under a data key of its own, which its metadata names: a data key seals one object,
// as two objects under one key would repeat its nonces (LLD §7.2.19). An object an earlier attempt stored is kept.
func (s *ArtifactService) putEmbedded(ctx context.Context, key string, a sealing.Artifact, plain []byte, retain time.Time, meta map[string]string) error {
	dataKey, err := s.d.RecordKeys.RecordsDataKey(ctx, a.TenantID, tableArtifact, a.ID)
	if err != nil {
		return err
	}
	defer dataKey.Close()
	meta = maps.Clone(meta)
	meta[metaWrappedKey] = string(dataKey.Wrapped())
	if err := s.put(ctx, key, dataKey, plain, retain, meta); err != nil && !errors.Is(err, port.ErrObjectExists) {
		return err
	}
	return nil
}

// sourcePDF is the PDF to seal: the rendered PDF, or for a native file a wrapper that carries the file, with the file's
// own bytes as the second answer (§7.4.13 step 13).
func (s *ArtifactService) sourcePDF(ctx context.Context, a sealing.Artifact, versions map[uuid.UUID]authoring.ContentVersion) ([]byte, []byte, error) {
	if a.RenderingTemplate != sealing.TemplateNativeFile {
		pdf, err := s.renderedBytes(ctx, a)
		if err != nil {
			return nil, nil, err
		}
		return pdf, nil, hashCheck(pdf, a.RenderedHash)
	}
	v, err := fileAmong(versions)
	if err != nil {
		return nil, nil, err
	}
	file, err := filecontent.Read(ctx, s.d.Objects, s.d.Keys, v.Stored())
	if errors.Is(err, port.ErrObjectMissing) {
		return nil, nil, errcode.New(errcode.ArtifactNotFound, "")
	}
	if err != nil {
		return nil, nil, err
	}
	if err := hashCheck(file, a.RenderedHash); err != nil {
		return nil, nil, err
	}
	name := a.ID.String()
	if v.FileName != nil {
		name = *v.FileName
	}
	wrapper, err := NativeWrapper(name, a.RenderedHash, file)
	return wrapper, file, err
}

func hashCheck(b []byte, want string) error {
	sum := sha256.Sum256(b)
	if hex.EncodeToString(sum[:]) != want {
		return errcode.New(errcode.ArtifactNotCurrent, "")
	}
	return nil
}

// NativeWrapper is the PDF that carries a native file as an embedded attachment, with the file's name and hash on its
// page (§7.4.13 step 13).
func NativeWrapper(name, hash string, file []byte) ([]byte, error) {
	doc := pdftext.New()
	doc.Write("Native file: "+name, pdftext.Style{Bold: true, Size: 14, Height: 8})
	doc.Write("SHA-256 "+hash, pdftext.Style{Size: 10, Height: 6})
	doc.Attach(name, "Native file approved with this document", file)
	return doc.Bytes()
}

func departmentList(id identity.Identity) string {
	return identity.FormatDepartments(id.Departments)
}

// citedBy lists the document versions the content versions cite, once each.
func citedBy(versions map[uuid.UUID]authoring.ContentVersion) []uuid.UUID {
	set := map[uuid.UUID]bool{}
	for _, v := range versions {
		for _, c := range v.CitedDocumentVersions {
			set[c] = true
		}
	}
	out := make([]uuid.UUID, 0, len(set))
	for c := range set {
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	return out
}

// advance completes the approval step with the approver's own identity and reads the task back. It answers true when
// the approver's completion is on the task, false when the step had moved. A task still open and assigned to the
// approver is a completion the engine has accepted and not yet applied, and answers WORKFLOW_ENGINE_UNAVAILABLE so that
// a retry or the approval reconciler attaches it (§7.4.13 steps 16 to 20).
func (s *ArtifactService) advance(ctx context.Context, id identity.Identity, r ready, outcome string) (bool, error) {
	if outcome == "" {
		outcome = defaultOutcome
	}
	defer s.stage("completion")()
	task := portlc.Task{ID: r.step.ID, RecordVersion: r.step.RecordVersion}
	err := s.d.Steps.CompleteTask(ctx, id, task, map[string]any{"outcome": outcome}, "artifact-approval-"+r.artifact.ID.String())
	if err != nil {
		var e *portlc.EngineError
		if !errors.As(err, &e) || !slices.Contains(approvalConflicts, e.Code) {
			return false, approvalEngineError(err)
		}
	}
	// The engine applies the 202 some hundred milliseconds later (§16.2.1), so the read waits for the task to end; a task
	// still open at the bound is the case below.
	var back portlc.Task
	_, err = s.d.Writes.ReadBack(ctx, func(ctx context.Context) (bool, error) {
		var err error
		back, err = s.d.Steps.Task(ctx, id, r.step.ID)
		return err == nil && !back.Open(), err
	})
	if err != nil {
		return false, approvalEngineError(err)
	}
	if back.CompletedBy(id.UserID) {
		return true, nil
	}
	if heldBy(back, id.UserID) {
		return false, errcode.New(errcode.WorkflowEngineUnavailable, "")
	}
	return false, nil
}

// approvalConflicts are the engine answers to the completion that leave the artifact unattached when the read-back shows
// another completer (§16.2.1).
var approvalConflicts = []string{"RECORD_VERSION_CONFLICT", "INVALID_TASK_STATE", "TASK_ALREADY_CLAIMED", "NODE_ALREADY_RESOLVED",
	"INSTANCE_ALREADY_TERMINAL", "NOT_ASSIGNEE"}

// approvalEngineError maps the engine's answer to a call of the approval (§16.2.1). Only an unreachable engine answers 503.
func approvalEngineError(err error) error {
	var e *portlc.EngineError
	if !errors.As(err, &e) {
		return errcode.Wrap(errcode.WorkflowEngineUnavailable, "", err)
	}
	switch {
	case e.Code == "INVALID_INSTANCE_STATE":
		return errcode.New(errcode.StepNotOpen, "")
	case e.Code == "IDEMPOTENCY_KEY_REPLAY":
		return errcode.New(errcode.IdempotencyKeyInFlight, "")
	case e.Code == "TASK_NOT_FOUND" || e.Code == "INSTANCE_NOT_FOUND":
		return errcode.New(errcode.StepNotFound, "")
	case e.Kind == portlc.EngineForbidden:
		return errcode.Wrap(errcode.InternalError, "the service's rights at the Workflow Engine are wrong", err)
	case e.Kind == portlc.EngineUnmapped:
		return errcode.Wrap(errcode.InternalError, "", err)
	}
	return errcode.Wrap(errcode.WorkflowEngineUnavailable, "", err)
}

// record writes the approval after an attached completion, or the unattached attempt after a conflict
// (§7.4.13 steps 21 to 31).
func (s *ArtifactService) record(ctx context.Context, id identity.Identity, r ready, st sealState) (idempotency.Result, error) {
	if _, err := s.d.Tenders.Lock(ctx, id.TenantID, r.t.ID); err != nil {
		return idempotency.Result{}, err
	}
	actor := evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}
	if !st.attached {
		return s.unattached(ctx, id, r, st, actor)
	}
	sections, err := s.d.Handoff.Approved(ctx, id, r.d)
	if err != nil {
		return idempotency.Result{}, err
	}
	if r.packages != nil {
		if err := s.d.PackageStages.StartPackageStages(ctx, id, r.t.ID, r.packages); err != nil {
			return idempotency.Result{}, err
		}
	}
	if err := s.sealRow(ctx, id, r, st); err != nil {
		return idempotency.Result{}, err
	}
	if err := s.d.Cited.MarkCited(ctx, id.TenantID, r.t.ID, st.cited); err != nil {
		return idempotency.Result{}, err
	}
	e, err := s.d.Evidence.Append(ctx, evidence.Draft{
		ID: s.newID(), TenantID: id.TenantID, ChainKey: r.t.ID, OccurredAt: s.now(), EntryType: sealing.EntryArtifactSealed, Actor: actor,
		TraceID: id.RequestID, Payload: sealedFacts(r, st.seal),
	})
	if err != nil {
		return idempotency.Result{}, err
	}
	payload := map[string]any{
		"tender_id": r.t.ID, "deliverable_id": r.d.ID, "artifact_id": r.artifact.ID, "approver_id": id.UserID,
		"signature_hash": st.seal.SignatureImageHash, "artifact_hash": st.seal.Hash, "section_ids": sections,
		"mfa_verified_at": st.seal.AuthTime.UTC(), "occurred_at": s.now().UTC(), "chain_seq": e.Seq,
	}
	if r.d.PackageID != nil {
		payload["package_id"] = *r.d.PackageID
	}
	err = s.d.Outbox.Enqueue(ctx, port.Event{Type: sealing.EventDeliverableApproved, TenantID: id.TenantID, OrderingKey: r.t.ID,
		Subject: r.t.ID.String(), Payload: payload})
	return idempotency.Result{Status: 200, Type: resultApproval, ID: r.artifact.ID}, err
}

// sealRow locks the artifact, confirms it is still the rendered one and sets it sealed.
func (s *ArtifactService) sealRow(ctx context.Context, id identity.Identity, r ready, st sealState) error {
	if err := s.stillRendered(ctx, id.TenantID, r.artifact.ID); err != nil {
		return err
	}
	return s.d.Store.SealArtifact(ctx, id.TenantID, r.artifact.ID, st.seal)
}

func (s *ArtifactService) stillRendered(ctx context.Context, tenantID, artifactID uuid.UUID) error {
	locked, err := s.d.Store.ArtifactForUpdate(ctx, tenantID, artifactID)
	if err != nil {
		return err
	}
	if locked.State != sealing.ArtifactRendered {
		return errcode.New(errcode.ArtifactNotCurrent, "")
	}
	return nil
}

func (s *ArtifactService) unattached(ctx context.Context, id identity.Identity, r ready, st sealState, actor evidence.Actor) (idempotency.Result, error) {
	if err := s.stillRendered(ctx, id.TenantID, r.artifact.ID); err != nil {
		return idempotency.Result{}, err
	}
	if err := s.d.Store.MarkUnattached(ctx, id.TenantID, r.artifact.ID, st.seal); err != nil {
		return idempotency.Result{}, err
	}
	facts := sealedFacts(r, st.seal)
	delete(facts, "embedded_file_hash")
	_, err := s.d.Evidence.Append(ctx, evidence.Draft{
		ID: s.newID(), TenantID: id.TenantID, ChainKey: r.t.ID, OccurredAt: s.now(), EntryType: sealing.EntryApprovalAttemptUnattached, Actor: actor,
		TraceID: id.RequestID, Payload: facts,
	})
	return idempotency.Result{Status: 409, Type: resultApproval, ID: r.artifact.ID}, err
}

func sealedFacts(r ready, seal sealing.ArtifactSeal) map[string]any {
	facts := map[string]any{
		"artifact_id": r.artifact.ID, "deliverable_id": r.d.ID, "approver_id": seal.ApproverID, "rendered_hash": r.artifact.RenderedHash,
		"sealed_hash": seal.Hash, "signature_image_hash": seal.SignatureImageHash, "auth_time": seal.AuthTime.UTC().Format(time.RFC3339Nano),
		"key_version": seal.KeyVersion,
	}
	if seal.EmbeddedFileHash != nil {
		facts["embedded_file_hash"] = *seal.EmbeddedFileHash
	}
	return facts
}
