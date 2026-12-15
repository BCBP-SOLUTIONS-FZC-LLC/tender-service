package procurement

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
)

// PostBidFilter selects a page of a Tender's register items in the order recorded.
type PostBidFilter struct {
	Kind         *procurement.PostBidKind
	SubmissionID *uuid.UUID
	// AfterAt and AfterID are the recorded time and id of the last item of the previous page.
	AfterAt *time.Time
	AfterID *uuid.UUID
	Limit   int
}

// PostBidChange is what an edit writes; nil leaves the column as it is.
type PostBidChange struct {
	ParentItemID *uuid.UUID
	SubmissionID *uuid.UUID
	OccurredOn   *string
	Protected    *string
}

// PostBidStore holds the post-bid register (§3.6) and reads the Submission records an item names. A missing item answers
// procurement.ErrNotFound.
type PostBidStore interface {
	// List reads a page of the Tender's items with their ciphertext.
	List(ctx context.Context, tenantID, tenderID uuid.UUID, f PostBidFilter) ([]procurement.PostBidItem, error)
	// Get reads an item of the Tender; another Tender's item answers ErrNotFound.
	Get(ctx context.Context, tenantID, tenderID, itemID uuid.UUID) (procurement.PostBidItem, error)
	Insert(ctx context.Context, it procurement.PostBidItem) error
	// Update writes the change at the version; no match answers ErrNotFound.
	Update(ctx context.Context, tenantID, itemID uuid.UUID, version int64, ch PostBidChange) error
	// HasCurrentMainOffer reports whether the Tender has a main_offer record that no later record corrects.
	HasCurrentMainOffer(ctx context.Context, tenantID, tenderID uuid.UUID) (bool, error)
	// CurrentOffer reports whether the id is a current main_offer or revised_offer record of the Tender.
	CurrentOffer(ctx context.Context, tenantID, tenderID, submissionID uuid.UUID) (bool, error)
	// SubmissionOfTender reports whether the id is a Submission record of the Tender, corrected or not.
	SubmissionOfTender(ctx context.Context, tenantID, tenderID, submissionID uuid.UUID) (bool, error)
}
