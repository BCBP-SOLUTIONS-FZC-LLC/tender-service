package authoring

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

// RenderSection is one Section of an artifact, in position order, with its current text.
type RenderSection struct {
	Title string
	Text  string
}

// RenderSource is what an artifact is rendered from: the Sections' current texts, or the file version of a
// native-file Deliverable, and the content versions it names as its sources.
type RenderSource struct {
	TenderID uuid.UUID
	// DeliverableKey and ProfileVersion choose the company's template (§2.9.5).
	DeliverableKey string
	ProfileVersion string

	Title    string
	Sections []RenderSection
	File     *authoring.ContentVersion
	Versions []uuid.UUID
}

// Rendered is an artifact stored before the transaction that records it.
type Rendered struct {
	ID        uuid.UUID
	ObjectKey string
	Hash      string
	Template  string
	Versions  []uuid.UUID
}

// ArtifactSummary is a rendered artifact as the work list shows it.
type ArtifactSummary struct {
	ID           uuid.UUID
	State        string
	RenderedHash string
	RenderedAt   time.Time
}

// Artifacts is the sealing module's render and void of a Deliverable's artifact (§7.4.10).
// ArtifactSeals tells whether an approval of an artifact is under way, when a late verdict must leave the artifact to it
// (§7.3.7 step 13).
type ArtifactSeals interface {
	// SealStored reports whether the sealed object of the artifact exists. It reads object storage, so it runs outside a
	// transaction.
	SealStored(ctx context.Context, tenantID, artifactID uuid.UUID) (bool, error)
	// ApprovalPending locks the artifact and reports whether an approval of it has no response yet.
	ApprovalPending(ctx context.Context, tenantID, artifactID uuid.UUID) (bool, error)
}

type Artifacts interface {
	// Render renders and stores the artifact before any transaction. A failure answers RENDER_UNAVAILABLE or
	// OBJECT_STORE_UNAVAILABLE.
	Render(ctx context.Context, tenantID, deliverableID uuid.UUID, src RenderSource) (Rendered, error)
	// Record voids the Deliverable's rendered artifact and inserts the new one in state rendered, in the caller's
	// transaction after its Deliverable lock.
	Record(ctx context.Context, tenantID, tenderID, deliverableID uuid.UUID, r Rendered, actor evidence.Actor, trace string) (uuid.UUID, error)
	// Live reads the rendered artifact of each listed Deliverable that has one, by Deliverable id.
	Live(ctx context.Context, tenantID uuid.UUID, deliverableIDs []uuid.UUID) (map[uuid.UUID]ArtifactSummary, error)
	// Void voids the Deliverable's rendered artifact with ArtifactVoided, in the caller's transaction. It returns the
	// voided artifact's id, or uuid.Nil when there was none.
	Void(ctx context.Context, tenantID, tenderID, deliverableID uuid.UUID, cause string, actor evidence.Actor, trace string) (uuid.UUID, error)
}
