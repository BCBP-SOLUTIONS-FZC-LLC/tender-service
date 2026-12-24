package authoring

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
)

// ApprovalHandoff is the Deliverable and Section side of the artifact routes and the Deliverable approval of the
// sealing module (§7.3.10, §7.4.10 to §7.4.13).
type ApprovalHandoff interface {
	// Deliverable reads a Deliverable of the Tender; another Tender's Deliverable answers authoring.ErrNotFound.
	Deliverable(ctx context.Context, tenantID, tenderID, deliverableID uuid.UUID) (authoring.Deliverable, error)
	// LockDeliverable takes the Deliverable's row lock in the caller's transaction, after its Tender lock (§10.2).
	LockDeliverable(ctx context.Context, tenantID, tenderID, deliverableID uuid.UUID) (authoring.Deliverable, error)
	// RenderSource reads the current content version of each Section in position order, or the file version of a
	// native-file Deliverable.
	RenderSource(ctx context.Context, tenantID uuid.UUID, d authoring.Deliverable) (RenderSource, error)
	// SourceVersions are the ids RenderSource would use now, read without the text behind them (§7.3.10 step 2).
	SourceVersions(ctx context.Context, tenantID uuid.UUID, d authoring.Deliverable) ([]uuid.UUID, error)
	// ContentVersions reads content versions by id; a version of no Section of the tenant is left out.
	ContentVersions(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]authoring.ContentVersion, error)
	// TwoPersonViolation reports whether the approver authored a content version or acted at a lower tier on a
	// Section that declares tier 3, while the two-person rule is on (§7.3.24).
	TwoPersonViolation(ctx context.Context, tenantID uuid.UUID, d authoring.Deliverable, approver uuid.UUID) (bool, error)
	// Approved records a tier 3 approve outcome for each Section that declares tier 3, moves those Sections and the
	// Deliverable to Approved, and appends the entries, in the caller's transaction after its Tender lock (§7.3.10
	// step 3). It answers the ids of the Sections it moved.
	Approved(ctx context.Context, id identity.Identity, d authoring.Deliverable) ([]uuid.UUID, error)
	// WaiverReasons decrypts the reason of each listed two-person rule waiver in one batch call. A waiver whose reason an
	// erasure removed answers nil.
	WaiverReasons(ctx context.Context, tenantID uuid.UUID, waiverIDs []uuid.UUID) (map[uuid.UUID]*string, error)
}
