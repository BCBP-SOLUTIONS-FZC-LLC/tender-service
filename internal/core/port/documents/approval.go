package documents

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
)

// ReturnableReader reads the returnables of a Tender's latest Key Tender Information version, with the status each
// has on read (§7.2.17 step 5), for the approval checks (§7.4.12 step 6).
type ReturnableReader interface {
	Returnables(ctx context.Context, id identity.Identity, tenderID uuid.UUID) (documents.KeyVersion, []documents.KeyField, error)
}

// AddendumAcknowledger marks the `addendum_acknowledged` returnable of an addendum version supplied, in the caller's
// transaction, when a client letter names the version (§2.8.1, §7.4.15 step 20). It reports whether the mark changed:
// a version that is not a live client addendum of the Tender, or is supplied already, changes nothing.
type AddendumAcknowledger interface {
	AcknowledgeAddendum(ctx context.Context, tenantID, tenderID, versionID, by uuid.UUID, at time.Time) (bool, error)
}

// CitedMarker sets `cited` on document versions of the Tender, and on tenant-level versions, in the caller's
// transaction, so a retention purge never removes a version a sealed record cites (§7.4.2 step 20, §7.4.13 step 24).
type CitedMarker interface {
	// CheckCitable refuses a named version that is not clean, before anything is sealed (§7.2.22 step 18).
	CheckCitable(ctx context.Context, tenantID uuid.UUID, versionIDs []uuid.UUID) error
	// LockCitable is CheckCitable in the caller's transaction with the versions locked, for a record that does not yet
	// mark them cited.
	LockCitable(ctx context.Context, tenantID uuid.UUID, versionIDs []uuid.UUID) error
	// MarkCited refuses as LockCitable does before it marks.
	MarkCited(ctx context.Context, tenantID, tenderID uuid.UUID, versionIDs []uuid.UUID) error
}
