// Package sealing is the service layer of the Sealing and Decisions module (LLD §7.4).
package sealing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"github.com/go-pdf/fpdf"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/sealing"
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
}

var _ portauth.Artifacts = (*Artifacts)(nil)

func NewArtifacts(store portseal.ArtifactStore, objects port.ObjectStore, crypto port.Encrypter, log port.EvidenceLog) *Artifacts {
	return &Artifacts{store: store, objects: objects, crypto: crypto, evidence: log, now: time.Now,
		newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

// Render renders the Sections in position order with the built-in plain template and stores the PDF encrypted under
// the tenant's key. A native-file Deliverable's artifact is its file version, with no new bytes (§7.4.10 steps 4 to 6).
func (a *Artifacts) Render(ctx context.Context, tenantID, _ uuid.UUID, src portauth.RenderSource) (portauth.Rendered, error) {
	id := a.newID()
	if src.File != nil {
		return portauth.Rendered{ID: id, ObjectKey: src.File.ObjectKey, Hash: src.File.ContentHash, Template: sealing.TemplateNativeFile,
			Versions: []uuid.UUID{src.File.ID}}, nil
	}
	pdf, err := Plain(src)
	if err != nil {
		return portauth.Rendered{}, errcode.Wrap(errcode.RenderUnavailable, "", err)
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
	return portauth.Rendered{ID: id, ObjectKey: key, Hash: hex.EncodeToString(sum[:]), Template: sealing.TemplatePlain, Versions: src.Versions}, nil
}

// Plain renders the built-in plain template: the Deliverable's title, then each Section's title and text.
func Plain(src portauth.RenderSource) ([]byte, error) {
	doc := fpdf.New("P", "mm", "A4", "")
	tr := doc.UnicodeTranslatorFromDescriptor("")
	doc.SetMargins(20, 20, 20)
	doc.AddPage()
	doc.SetFont("Helvetica", "B", 16)
	doc.MultiCell(0, 8, tr(src.Title), "", "L", false)
	for _, s := range src.Sections {
		doc.Ln(4)
		doc.SetFont("Helvetica", "B", 12)
		doc.MultiCell(0, 6, tr(s.Title), "", "L", false)
		doc.SetFont("Helvetica", "", 11)
		doc.MultiCell(0, 5, tr(s.Text), "", "L", false)
	}
	var buf bytes.Buffer
	if err := doc.Output(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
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
