package sealing

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
)

// SubmissionStore holds the Submission records and reads what a record names (§3.6). A missing row answers
// sealing.ErrNotFound.
type SubmissionStore interface {
	// InsertSubmission inserts the record; a second record that corrects the same one answers
	// sealing.ErrAlreadyCorrected.
	InsertSubmission(ctx context.Context, s sealing.Submission) error
	Submission(ctx context.Context, tenantID, id uuid.UUID) (sealing.Submission, error)
	// Submissions reads a page of the Tender's records, newest sent first.
	Submissions(ctx context.Context, tenantID, tenderID uuid.UUID, f sealing.SubmissionFilter) ([]sealing.Submission, error)
	// CurrentEnvelopes lists the current main offer records that carry an envelope.
	CurrentEnvelopes(ctx context.Context, tenantID, tenderID uuid.UUID) ([]sealing.EnvelopeRecord, error)
	// SealedArtifacts reads the named artifacts that are sealed artifacts of a Deliverable of the Tender; others are left out.
	SealedArtifacts(ctx context.Context, tenantID, tenderID uuid.UUID, ids []uuid.UUID) ([]sealing.SealedArtifactRef, error)
	// CurrentOfferRecords lists the main-offer and revised-offer records no record corrects, oldest sent first.
	CurrentOfferRecords(ctx context.Context, tenantID, tenderID uuid.UUID) ([]sealing.OfferRecord, error)
	// LatestRevisedOfferMake reads when the latest sealed revised-offer decision with outcome make was sealed, or nil. Only
	// decisions sealed before the given time count, and all of them when it is nil.
	LatestRevisedOfferMake(ctx context.Context, tenantID, tenderID uuid.UUID, before *time.Time) (*time.Time, error)
	// DocumentVersions reads the named undeleted document versions of the Tender; others are left out.
	DocumentVersions(ctx context.Context, tenantID, tenderID uuid.UUID, ids []uuid.UUID) ([]sealing.DocumentRef, error)
	// ReturnablesHardStop reads the tenant setting that refuses an offer while a required returnable is outstanding
	// (§2.13.5 item 6). A tenant with no settings row has it off.
	ReturnablesHardStop(ctx context.Context, tenantID uuid.UUID) (bool, error)
}
