// Package sealing is the service layer of the Sealing and Decisions module (LLD §7.4).
package sealing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing/pdftext"
)

const tableArtifact = "artifact"

// Artifacts renders, records and voids a Deliverable's artifact for the authoring module (§7.4.10).
type Artifacts struct {
	store    portseal.ArtifactStore
	objects  port.ObjectStore
	crypto   port.Encrypter
	evidence port.EvidenceLog
	now      func() time.Time
	newID    func() uuid.UUID
	// templates are the company's Word templates; nil renders every Deliverable with the plain one.
	templates   *TemplateDeps
	sealed      port.SealedObjects
	idempotency port.IdempotencyStore
}

var (
	_ portauth.Artifacts     = (*Artifacts)(nil)
	_ portauth.ArtifactSeals = (*Artifacts)(nil)
)

// WithApprovals adds what tells an approval under way.
func (a *Artifacts) WithApprovals(sealed port.SealedObjects, idem port.IdempotencyStore) *Artifacts {
	a.sealed, a.idempotency = sealed, idem
	return a
}

func (a *Artifacts) SealStored(ctx context.Context, tenantID, artifactID uuid.UUID) (bool, error) {
	_, err := a.sealed.HeadSealed(ctx, sealing.SealedKey(tenantID, artifactID))
	if errors.Is(err, port.ErrObjectMissing) {
		return false, nil
	}
	return err == nil, err
}

func (a *Artifacts) ApprovalPending(ctx context.Context, tenantID, artifactID uuid.UUID) (bool, error) {
	if _, err := a.store.ArtifactForUpdate(ctx, tenantID, artifactID); err != nil {
		return false, err
	}
	return a.idempotency.PendingFor(ctx, tenantID, resultApproval, artifactID)
}

func NewArtifacts(store portseal.ArtifactStore, objects port.ObjectStore, crypto port.Encrypter, log port.EvidenceLog) *Artifacts {
	return &Artifacts{store: store, objects: objects, crypto: crypto, evidence: log, now: time.Now,
		newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

// Render renders the Sections in position order with the company's template or the built-in plain one and stores the PDF
// encrypted under the tenant's key. A native-file Deliverable's artifact is its file version, with no new bytes
// (§7.4.10 steps 4 to 6).
func (a *Artifacts) Render(ctx context.Context, tenantID, deliverableID uuid.UUID, src portauth.RenderSource) (portauth.Rendered, error) {
	id := a.newID()
	if src.File != nil {
		return portauth.Rendered{ID: id, ObjectKey: src.File.ObjectKey, Hash: src.File.ContentHash, Template: sealing.TemplateNativeFile,
			Versions: []uuid.UUID{src.File.ID}}, nil
	}
	pdf, template, err := a.layout(ctx, tenantID, deliverableID, src)
	if err != nil {
		return portauth.Rendered{}, err
	}
	ciphertext, err := a.crypto.Encrypt(ctx, tenantID, tableArtifact, id, pdf)
	if err != nil {
		return portauth.Rendered{}, err
	}
	key := sealing.RenderedObjectKey(tenantID, id)
	upload, err := a.objects.StartUpload(ctx, key, nil)
	if err == nil {
		err = a.objects.UploadPart(ctx, key, upload, 1, []byte(ciphertext))
	}
	if err == nil {
		_, err = a.objects.CompleteUpload(ctx, key, upload)
	}
	if err != nil {
		return portauth.Rendered{}, errcode.Wrap(errcode.ObjectStoreUnavailable, "", err)
	}
	sum := sha256.Sum256(pdf)
	return portauth.Rendered{ID: id, ObjectKey: key, Hash: hex.EncodeToString(sum[:]), Template: template, Versions: src.Versions}, nil
}

// Plain renders the built-in plain template: the Deliverable's title, then each Section's title and text. Text with a
// character the template's font cannot show is refused with ARTIFACT_CHARACTER_UNSUPPORTED naming the first one
// (§7.4.10 step 5).
func Plain(src portauth.RenderSource) ([]byte, error) {
	if err := checkCharacters(src, pdftext.Unsupported, "the plain template's font cannot show"); err != nil {
		return nil, err
	}
	doc := pdftext.New()
	doc.Write(src.Title, pdftext.Style{Bold: true, Size: 16, Height: 8})
	for _, s := range src.Sections {
		doc.Space(4)
		doc.Write(s.Title, pdftext.Style{Bold: true, Size: 12, Height: 6})
		doc.Write(s.Text, pdftext.Style{Size: 11, Height: 5})
	}
	return doc.Bytes()
}

func checkCharacters(src portauth.RenderSource, unsupported func(string) (rune, bool), why string) error {
	check := func(where, text string) error {
		if r, found := unsupported(text); found {
			return errcode.New(errcode.ArtifactCharacterUnsupported, fmt.Sprintf("%s holds the character U+%04X, which %s.", where, r, why))
		}
		return nil
	}
	if err := check("The Deliverable title", src.Title); err != nil {
		return err
	}
	for _, s := range src.Sections {
		where := fmt.Sprintf("Section %q", s.Title)
		if err := check(where, s.Title); err != nil {
			return err
		}
		if err := check(where, s.Text); err != nil {
			return err
		}
	}
	return nil
}

func (a *Artifacts) Record(ctx context.Context, tenantID, tenderID, deliverableID uuid.UUID, r portauth.Rendered, actor evidence.Actor, trace string) (uuid.UUID, error) {
	if _, err := a.Void(ctx, tenantID, tenderID, deliverableID, "rendered_again", actor, trace); err != nil {
		return uuid.Nil, err
	}
	row, err := a.store.InsertRendered(ctx, sealing.Artifact{
		ID: r.ID, TenantID: tenantID, DeliverableID: deliverableID, RenderingTemplate: r.Template, SourceVersions: r.Versions,
		RenderedObjectKey: r.ObjectKey, RenderedHash: r.Hash,
	})
	return row.ID, err
}

func (a *Artifacts) Live(ctx context.Context, tenantID uuid.UUID, deliverableIDs []uuid.UUID) (map[uuid.UUID]portauth.ArtifactSummary, error) {
	if len(deliverableIDs) == 0 {
		return nil, nil
	}
	rows, err := a.store.RenderedOf(ctx, tenantID, deliverableIDs)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]portauth.ArtifactSummary, len(rows))
	for _, r := range rows {
		out[r.DeliverableID] = portauth.ArtifactSummary{ID: r.ID, State: string(r.State), RenderedHash: r.RenderedHash, RenderedAt: r.CreatedAt}
	}
	return out, nil
}

func (a *Artifacts) Void(ctx context.Context, tenantID, tenderID, deliverableID uuid.UUID, cause string, actor evidence.Actor, trace string) (uuid.UUID, error) {
	voided, err := a.store.VoidRendered(ctx, tenantID, deliverableID)
	if errors.Is(err, sealing.ErrNotFound) {
		return uuid.Nil, nil
	}
	if err != nil {
		return uuid.Nil, err
	}
	_, err = a.evidence.Append(ctx, evidence.Draft{
		ID: a.newID(), TenantID: tenantID, ChainKey: tenderID, OccurredAt: a.now(), EntryType: sealing.EntryArtifactVoided, Actor: actor,
		TraceID: trace, Payload: map[string]any{
			"artifact_id": voided.ID, "deliverable_id": deliverableID, "rendered_hash": voided.RenderedHash, "cause": cause,
		},
	})
	if err != nil {
		return uuid.Nil, err
	}
	return voided.ID, nil
}
