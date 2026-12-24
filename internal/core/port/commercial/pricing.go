package commercial

import (
	"context"
	"io"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
)

// HandoffCursor is the position after the last hand-off of the previous page.
type HandoffCursor struct {
	SentAt time.Time
	ID     uuid.UUID
}

// PricingStore holds the pricing hand-offs and the reads their staleness rests on (§3.8). A missing row answers
// commercial.ErrNotFound.
type PricingStore interface {
	// ListHandoffs reads hand-offs of the Tender, latest first, after the cursor.
	ListHandoffs(ctx context.Context, tenantID, tenderID uuid.UUID, after *HandoffCursor, limit int) ([]commercial.Handoff, error)
	GetHandoff(ctx context.Context, tenantID, id uuid.UUID) (commercial.Handoff, error)
	// LockHandoff reads the hand-off and takes its row lock.
	LockHandoff(ctx context.Context, tenantID, id uuid.UUID) (commercial.Handoff, error)
	// LatestReturnedHandoff is the Tender's latest hand-off that has returned, or nil.
	LatestReturnedHandoff(ctx context.Context, tenantID, tenderID uuid.UUID) (*commercial.Handoff, error)
	InsertHandoff(ctx context.Context, h commercial.Handoff) error
	// ReturnHandoff writes the result columns of the hand-off whose version matches and which has not returned; no match
	// answers commercial.ErrNotFound.
	ReturnHandoff(ctx context.Context, tenantID, id uuid.UUID, version int64, at time.Time, r commercial.PricedResult) error
	// IsNativeFileDeliverable reports whether the Tender has a native-file Deliverable with the id.
	IsNativeFileDeliverable(ctx context.Context, tenantID, tenderID, deliverableID uuid.UUID) (bool, error)
	// SelectedVendorPrices reads the selected offer of each Package of its current round, in Package id order.
	SelectedVendorPrices(ctx context.Context, tenantID, tenderID uuid.UUID) ([]commercial.VendorPrice, error)
	// ReadPricingFlags compares the latest hand-off's prices with the selected offers and reads the latest price change.
	ReadPricingFlags(ctx context.Context, tenantID, tenderID uuid.UUID) (commercial.PricingFlags, error)
	// CurrentPriceDecision reads the id and seal time of the Tender's latest sealed price decision of the current offer
	// round, or nil.
	CurrentPriceDecision(ctx context.Context, tenantID, tenderID uuid.UUID) (*uuid.UUID, *time.Time, error)
}

// PricingDocuments reads a document version and its decrypted bytes for the pricing package. The bytes are read before the
// transaction, never inside it.
type PricingDocuments interface {
	Get(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error)
	Open(ctx context.Context, tenantID uuid.UUID, v documents.Version) (io.ReadCloser, error)
}

// VersionLocks refuses a version that is not clean, locked for the caller's transaction (§7.2.22 step 18).
type VersionLocks interface {
	LockCitable(ctx context.Context, tenantID uuid.UUID, versionIDs []uuid.UUID) error
}

// KeyVersions reads the Tender's latest Key Tender Information version without opening it. A Tender with no version
// answers documents.ErrNotFound.
type KeyVersions interface {
	LatestKeyVersion(ctx context.Context, tenantID, tenderID uuid.UUID) (documents.KeyVersion, error)
}

// StalePrice is a Package whose selected price differs from the one the latest hand-off recorded.
type StalePrice = commercial.StalePrice

// PricingReads is what the Sealing module reads of the pricing hand-off: the differing prices of the Tender with the
// latest price change, and the cost build-up of the latest returned hand-off (§7.4.2 step 15, §7.4.12 step 6).
type PricingReads interface {
	Flags(ctx context.Context, tenantID, tenderID uuid.UUID) (commercial.PricingFlags, error)
	LatestReturned(ctx context.Context, tenantID, tenderID uuid.UUID) (*commercial.Handoff, error)
}
