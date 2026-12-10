package lifecycle

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

// TenderKey is the keyset position of a claim page: the last tenant and Tender it returned.
type TenderKey struct {
	TenantID uuid.UUID
	TenderID uuid.UUID
}

// DateWarning is one due warning a claim returned (§7.1.33).
type DateWarning struct {
	TenderKey
	Kind     string
	DueAt    time.Time
	WarnDays int
}

// WonReview is a Won Tender whose review period passed in the window (§7.1.32 rule 4).
type WonReview struct {
	TenderKey
	WonSince time.Time
	Days     int
}

// DeadlineStore serves the deadline jobs. Every claim is read only and pages by Tender with the keyset; a nil
// after starts the first page.
type DeadlineStore interface {
	ClaimDateWarnings(ctx context.Context, since, until time.Time, after *TenderKey, limit int) ([]DateWarning, error)
	ClaimLapseCandidates(ctx context.Context, since, until time.Time, period time.Duration, after *TenderKey, limit int) ([]TenderKey, error)
	ClaimWonReviews(ctx context.Context, since, until time.Time, after *TenderKey, limit int) ([]WonReview, error)
	GetForUpdate(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Tender, error)
	// MarkLapseProposed sets lapse_proposed_at to now (§7.1.32 rule 7).
	MarkLapseProposed(ctx context.Context, tenantID, tenderID uuid.UUID) error
}

// DeadlineMetrics records the lag of a date warning by its deadline kind, from its due time to its outbox row (§7.1.33 rule 11).
type DeadlineMetrics interface {
	DeadlineWarningLag(kind string, d time.Duration)
}
