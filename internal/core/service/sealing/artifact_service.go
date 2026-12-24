package sealing

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	portseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/filecontent"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/ratelimit"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	resultArtifact = "artifact"
	renderLimiter  = "render"
	pdfMediaType   = "application/pdf"
)

// ArtifactDeps are what the artifact routes and the Deliverable approval need (§7.4.10 to §7.4.13).
type ArtifactDeps struct {
	Tx          port.Transactor
	Store       portseal.ArtifactStore
	Decisions   portseal.DecisionStore
	Tenders     portlc.TenderAccess
	Handoff     portauth.ApprovalHandoff
	Roles       portauth.RoledDeliverables
	Artifacts   portauth.Artifacts
	Returnables portdoc.ReturnableReader
	// Pricing is set in release phase 2; without it no pricing check is raised.
	Pricing portcomm.PricingReads
	Cited   portdoc.CitedMarker
	Engine  portlc.WorkflowEngine
	Steps   portlc.StepActions
	Objects port.ObjectStore
	Sealed  port.SealedObjects
	Crypto  port.Encrypter
	Keys    port.KeyService
	// RecordKeys issues the data keys of sealed artifacts; Keys reads the Deliverable files they are made from (§3.10).
	RecordKeys  port.RecordKeys
	Signatures  port.Signatures
	PDF         port.PDFSealer
	Evidence    port.EvidenceLog
	Outbox      port.Outbox
	Writes      *write.Runner
	Idempotency port.IdempotencyStore
	Limiter     *ratelimit.Limiter
	RenderLimit ratelimit.Limit
	LockYears   int
	Lease       time.Duration
	// Metrics records the approval's stage durations; nil records nothing.
	Metrics port.Metrics
	// Log records a sealed copy that a download finds missing or failing its integrity check; nil logs nothing.
	Log port.Logger
	// PackageStages starts the package workflows when the package list is approved; nil starts none, as in phase 1
	// (§7.4.13 step 9).
	PackageStages portseal.PackageStageStarter
}

// ArtifactService reads, renders and approves the artifacts of a Deliverable (§7.4.10 to §7.4.13).
type ArtifactService struct {
	d     ArtifactDeps
	now   func() time.Time
	newID func() uuid.UUID
}

func NewArtifactService(d ArtifactDeps) *ArtifactService {
	if d.Metrics == nil {
		d.Metrics = port.NopMetrics{}
	}
	return &ArtifactService{d: d, now: time.Now, newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

// deliverable reads a Deliverable of the Tender, or answers DELIVERABLE_NOT_FOUND.
func (s *ArtifactService) deliverable(ctx context.Context, tenantID, tenderID, deliverableID uuid.UUID) (authoring.Deliverable, error) {
	d, err := s.d.Handoff.Deliverable(ctx, tenantID, tenderID, deliverableID)
	if errors.Is(err, authoring.ErrNotFound) {
		return d, errcode.New(errcode.DeliverableNotFound, "")
	}
	return d, err
}

// artifact reads an artifact whose Deliverable belongs to the Tender, or answers ARTIFACT_NOT_FOUND (§7.4.11 step 1).
func (s *ArtifactService) artifact(ctx context.Context, tenantID, tenderID, artifactID uuid.UUID) (sealing.Artifact, error) {
	a, err := s.d.Store.Artifact(ctx, tenantID, artifactID)
	if err == nil {
		_, err = s.d.Handoff.Deliverable(ctx, tenantID, tenderID, a.DeliverableID)
	}
	if errors.Is(err, sealing.ErrNotFound) || errors.Is(err, authoring.ErrNotFound) {
		return a, errcode.New(errcode.ArtifactNotFound, "")
	}
	return a, err
}

// refuseStoredSeal refuses a render over a live artifact whose approval has stored its sealed object, so that the
// approval can still finish (LLD §7.4.10 step 7). It reads the object store, so it runs outside the transaction.
func (s *ArtifactService) refuseStoredSeal(ctx context.Context, tenantID, deliverableID uuid.UUID) error {
	live, err := s.d.Store.Rendered(ctx, tenantID, deliverableID)
	if errors.Is(err, sealing.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = s.d.Sealed.HeadSealed(ctx, sealing.SealedKey(tenantID, live.ID))
	switch {
	case errors.Is(err, port.ErrObjectMissing):
		return nil
	case err != nil:
		return err
	}
	return errcode.New(errcode.ArtifactSealPending, "")
}

// refuseApprovalInFlight locks the live artifact and refuses a render while an approval of it has no response yet. The
// approval's claim takes the same lock, so whichever commits first is seen by the other (LLD §7.4.10 step 7).
func (s *ArtifactService) refuseApprovalInFlight(ctx context.Context, tenantID, deliverableID uuid.UUID) error {
	live, err := s.d.Store.Rendered(ctx, tenantID, deliverableID)
	if errors.Is(err, sealing.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := s.d.Store.ArtifactForUpdate(ctx, tenantID, live.ID); err != nil {
		return err
	}
	pending, err := s.d.Idempotency.PendingFor(ctx, tenantID, resultApproval, live.ID)
	if err == nil && pending {
		err = errcode.New(errcode.ArtifactSealPending, "")
	}
	return err
}

// List reads a page of the Deliverable's artifacts, newest first (§5.2.4.2.1).
func (s *ArtifactService) List(ctx context.Context, id identity.Identity, tenderID, deliverableID uuid.UUID, state *sealing.ArtifactState,
	after *uuid.UUID, limit int,
) ([]sealing.Artifact, bool, error) {
	if _, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return nil, false, err
	}
	if _, err := s.deliverable(ctx, id.TenantID, tenderID, deliverableID); err != nil {
		return nil, false, err
	}
	rows, err := s.d.Store.Artifacts(ctx, id.TenantID, deliverableID, state, after, limit+1)
	if err != nil {
		return nil, false, err
	}
	more := len(rows) > limit
	if more {
		rows = rows[:limit]
	}
	return rows, more, s.withReasons(ctx, id.TenantID, rows)
}

// withReasons sets the two-person rule reason of each artifact approved while the rule was off, read in one batch
// (§2.10.1).
func (s *ArtifactService) withReasons(ctx context.Context, tenantID uuid.UUID, rows []sealing.Artifact) error {
	var waivers []uuid.UUID
	for _, a := range rows {
		if w := a.TwoPersonRuleWaiverID; w != nil && !slices.Contains(waivers, *w) {
			waivers = append(waivers, *w)
		}
	}
	if len(waivers) == 0 {
		return nil
	}
	reasons, err := s.d.Handoff.WaiverReasons(ctx, tenantID, waivers)
	if err != nil {
		return err
	}
	for i, a := range rows {
		if a.TwoPersonRuleWaiverID != nil {
			rows[i].TwoPersonRuleOffReason = reasons[*a.TwoPersonRuleWaiverID]
		}
	}
	return nil
}

func (s *ArtifactService) withReason(ctx context.Context, tenantID uuid.UUID, a sealing.Artifact) (sealing.Artifact, error) {
	rows := []sealing.Artifact{a}
	err := s.withReasons(ctx, tenantID, rows)
	return rows[0], err
}

// Get reads one artifact (§5.2.4.2.2).
func (s *ArtifactService) Get(ctx context.Context, id identity.Identity, tenderID, artifactID uuid.UUID) (sealing.Artifact, error) {
	if _, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return sealing.Artifact{}, err
	}
	return s.read(ctx, id.TenantID, tenderID, artifactID)
}

// read reads an artifact as the routes answer it, with its two-person rule reason.
func (s *ArtifactService) read(ctx context.Context, tenantID, tenderID, artifactID uuid.UUID) (sealing.Artifact, error) {
	a, err := s.artifact(ctx, tenantID, tenderID, artifactID)
	if err != nil {
		return a, err
	}
	return s.withReason(ctx, tenantID, a)
}

// Content is the bytes of an artifact for the content route.
type Content struct {
	MediaType string
	Name      string
	Body      io.ReadCloser
}

// Content opens the decrypted bytes the artifact's state serves: the rendered PDF, or the sealed PDF once sealed or
// unattached, or the file version's own bytes for a rendered native file (§7.4.11 step 4).
func (s *ArtifactService) Content(ctx context.Context, id identity.Identity, tenderID, artifactID uuid.UUID) (Content, error) {
	if _, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return Content{}, err
	}
	a, err := s.artifact(ctx, id.TenantID, tenderID, artifactID)
	if err != nil {
		return Content{}, err
	}
	if !a.Live() {
		return Content{}, errcode.New(errcode.ArtifactNotFound, "")
	}
	name := a.ID.String() + ".pdf"
	// A blocked file closes the artifact that holds it, sealed or not (§7.4.11 step 4).
	var file authoring.ContentVersion
	if a.RenderingTemplate == sealing.TemplateNativeFile {
		if file, err = s.nativeVersion(ctx, a); err != nil {
			return Content{}, err
		}
	}
	switch {
	case a.SealedObjectKey != nil:
		body, err := s.sealedBytes(ctx, a)
		if err != nil {
			return Content{}, err
		}
		return Content{MediaType: pdfMediaType, Name: name, Body: io.NopCloser(bytes.NewReader(body))}, nil
	case a.RenderingTemplate == sealing.TemplateNativeFile:
		return s.nativeContent(ctx, a, file)
	}
	plain, err := s.renderedBytes(ctx, a)
	if err != nil {
		return Content{}, err
	}
	return Content{MediaType: pdfMediaType, Name: name, Body: io.NopCloser(bytes.NewReader(plain))}, nil
}

// renderedBytes reads and decrypts a rendered PDF, which is stored as one transit ciphertext (§7.4.10 step 5).
func (s *ArtifactService) renderedBytes(ctx context.Context, a sealing.Artifact) ([]byte, error) {
	ciphertext, err := s.readObject(ctx, a.RenderedObjectKey)
	if err != nil {
		return nil, err
	}
	plain, err := s.d.Crypto.Decrypt(ctx, a.TenantID, []port.Protected{{Table: tableArtifact, RowID: a.ID, Ciphertext: string(ciphertext)}})
	if err != nil {
		return nil, err
	}
	return plain[0], nil
}

func (s *ArtifactService) readObject(ctx context.Context, key string) ([]byte, error) {
	body, err := s.d.Objects.Get(ctx, key, "")
	if errors.Is(err, port.ErrObjectMissing) {
		return nil, errcode.New(errcode.ArtifactNotFound, "")
	}
	if err != nil {
		return nil, errcode.Wrap(errcode.ObjectStoreUnavailable, "", err)
	}
	defer func() { _ = body.Close() }()
	raw, err := io.ReadAll(body)
	if err != nil {
		return nil, errcode.Wrap(errcode.ObjectStoreUnavailable, "", err)
	}
	return raw, nil
}

// sealedBytes reads a sealed object and opens it with the data key its metadata wraps (§7.4.13 step 14).
func (s *ArtifactService) sealedBytes(ctx context.Context, a sealing.Artifact) ([]byte, error) {
	body, meta, err := s.d.Sealed.GetSealed(ctx, *a.SealedObjectKey)
	if errors.Is(err, port.ErrObjectMissing) {
		return nil, integrityFailure(s.d.Metrics, s.d.Log, integrityKindArtifact, integrityMissing, a.ID, err)
	}
	if err != nil {
		return nil, objectStoreError(err)
	}
	c := sealedCopy{kind: integrityKindArtifact, table: tableArtifact, tenantID: a.TenantID, rowID: a.ID, wrapped: meta[metaWrappedKey]}
	if a.SealedHash != nil {
		c.hash = *a.SealedHash
	}
	return openSealedCopy(ctx, s.d.RecordKeys, s.d.Metrics, s.d.Log, c, body)
}

// nativeVersion is the file version a native-file artifact names, refused unless it is clean.
func (s *ArtifactService) nativeVersion(ctx context.Context, a sealing.Artifact) (authoring.ContentVersion, error) {
	versions, err := s.d.Handoff.ContentVersions(ctx, a.TenantID, a.SourceVersions)
	if err != nil {
		return authoring.ContentVersion{}, err
	}
	return fileAmong(versions)
}

func fileAmong(versions map[uuid.UUID]authoring.ContentVersion) (authoring.ContentVersion, error) {
	for _, v := range versions {
		if v.IsFile() {
			return v, v.FileRefusal()
		}
	}
	return authoring.ContentVersion{}, errcode.New(errcode.ArtifactNotFound, "")
}

// nativeContent streams the file, decrypted, with the file's own media type.
func (s *ArtifactService) nativeContent(ctx context.Context, a sealing.Artifact, file authoring.ContentVersion) (Content, error) {
	body, err := filecontent.Open(ctx, s.d.Objects, s.d.Keys, file.Stored())
	if errors.Is(err, port.ErrObjectMissing) {
		return Content{}, errcode.New(errcode.ArtifactNotFound, "")
	}
	if err != nil {
		return Content{}, err
	}
	if body, err = envelope.Primed(body); err != nil {
		return Content{}, errcode.Wrap(errcode.InternalError, "", err)
	}
	out := Content{MediaType: "application/octet-stream", Name: a.ID.String(), Body: body}
	if file.MediaType != nil {
		out.MediaType = *file.MediaType
	}
	if file.FileName != nil {
		out.Name = *file.FileName
	}
	return out, nil
}

// Render renders the Deliverable's artifact again and replaces the live one (§7.4.10). The key is claimed before the
// render stores its object, and the object is stored outside any transaction.
func (s *ArtifactService) Render(ctx context.Context, id identity.Identity, key *write.Key, tenderID, deliverableID uuid.UUID) (sealing.Artifact, bool, error) {
	if res, done, err := s.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if _, loadErr := s.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); loadErr != nil {
			return sealing.Artifact{}, false, loadErr
		}
		if err != nil {
			return sealing.Artifact{}, false, err
		}
		got, err := s.read(ctx, id.TenantID, tenderID, res.ID)
		return got, true, err
	}
	t, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelEdit, false)
	if err != nil {
		return sealing.Artifact{}, false, err
	}
	if t.TerminalAt != nil || t.State.Closed() {
		return sealing.Artifact{}, false, errcode.New(errcode.TenderClosed, "")
	}
	d, err := s.deliverable(ctx, id.TenantID, tenderID, deliverableID)
	if err != nil {
		return sealing.Artifact{}, false, err
	}
	if !id.HasRole(roleTenderAdmin) && id.LevelIn(d.OwningDepartmentID) < identity.LevelReviewer {
		return sealing.Artifact{}, false, errcode.New(errcode.RoleInsufficient, "")
	}
	if d.State != authoring.DeliverableAwaitingApproval {
		return sealing.Artifact{}, false, errcode.New(errcode.DeliverableNotAwaitingApproval, "")
	}
	if err := s.d.Limiter.Allow(ctx, id.TenantID, id.UserID, renderLimiter, s.d.RenderLimit); err != nil {
		return sealing.Artifact{}, false, err
	}
	if err := s.refuseStoredSeal(ctx, id.TenantID, deliverableID); err != nil {
		return sealing.Artifact{}, false, err
	}
	src, err := s.d.Handoff.RenderSource(ctx, id.TenantID, d)
	if err != nil {
		return sealing.Artifact{}, false, err
	}
	var rendered portauth.Rendered
	res, replayed, err := s.d.Writes.Remote(ctx, id.TenantID, key, write.Remote{
		Lease:   s.d.Lease,
		Release: write.Refused,
		Call: func(ctx context.Context, _ bool) error {
			var err error
			rendered, err = s.d.Artifacts.Render(ctx, id.TenantID, d.ID, src)
			return err
		},
		Effect: func(ctx context.Context) (idempotency.Result, error) {
			cur, err := s.d.Tenders.Lock(ctx, id.TenantID, tenderID)
			if err != nil {
				return idempotency.Result{}, err
			}
			if cur.TerminalAt != nil || cur.State.Closed() {
				return idempotency.Result{}, errcode.New(errcode.TenderClosed, "")
			}
			locked, err := s.d.Handoff.LockDeliverable(ctx, id.TenantID, tenderID, deliverableID)
			if errors.Is(err, authoring.ErrNotFound) {
				return idempotency.Result{}, errcode.New(errcode.DeliverableNotFound, "")
			}
			if err != nil {
				return idempotency.Result{}, err
			}
			if locked.State != authoring.DeliverableAwaitingApproval {
				return idempotency.Result{}, errcode.New(errcode.DeliverableNotAwaitingApproval, "")
			}
			if err := s.refuseApprovalInFlight(ctx, id.TenantID, deliverableID); err != nil {
				return idempotency.Result{}, err
			}
			artifactID, err := s.d.Artifacts.Record(ctx, id.TenantID, tenderID, deliverableID, rendered,
				evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, id.RequestID)
			return idempotency.Result{Status: 201, Type: resultArtifact, ID: artifactID}, err
		},
	})
	if err != nil {
		return sealing.Artifact{}, false, err
	}
	got, err := s.artifact(ctx, id.TenantID, tenderID, res.ID)
	return got, replayed, err
}
