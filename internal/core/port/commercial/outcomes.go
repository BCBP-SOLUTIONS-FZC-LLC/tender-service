package commercial

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

// OutcomeStore holds the outcome records (§3.8, §7.6.12). A missing record answers commercial.ErrNotFound.
type OutcomeStore interface {
	Outcome(ctx context.Context, tenantID, tenderID uuid.UUID) (commercial.Outcome, error)
	// InsertOutcome adds the record. Its chain sequence, version and times are set by the store.
	InsertOutcome(ctx context.Context, o commercial.Outcome) error
	// FirstMainOfferSentAt is the earliest sent time among the Tender's current main_offer records; nil when none.
	FirstMainOfferSentAt(ctx context.Context, tenantID, tenderID uuid.UUID) (*time.Time, error)
	// TenderEstimate is the Tender's estimated value and its currency.
	TenderEstimate(ctx context.Context, tenantID, tenderID uuid.UUID) (value, currency *string, err error)
	// UpdateOutcomeState moves the record from won to the state, with the party of a withdrawal, and sets the close date
	// when given.
	UpdateOutcomeState(ctx context.Context, tenantID, tenderID uuid.UUID, finalState string, withdrawnBy, closedOn *string, chainSeq int64) error
	UpdateOutcomeAward(ctx context.Context, tenantID, tenderID uuid.UUID, a commercial.OutcomeAward, chainSeq int64) error
	SetOutcomeRestricted(ctx context.Context, tenantID, tenderID uuid.UUID, chainSeq int64) error
}

// OutcomeEffects is the Commercial module's side of an award response that changes a record already written. It runs in
// the caller's transaction, after the Tender row lock, and makes no peer call (LLD §7.4.18 step 8, §7.4.19 step 5, §10.2).
type OutcomeEffects interface {
	// LaterAward updates the Tender's outcome record, when it has one, from a letter of award recorded on a Tender that is
	// already Won. A value, reason category or competitors list the letter does not state keeps what the record holds
	// (§7.6.12 rule 11).
	LaterAward(ctx context.Context, actor evidence.Actor, traceID string, tenantID, tenderID uuid.UUID, a lifecycle.AwardFacts,
		reasonCategory *string) error
	// CorrectAward updates the Tender's outcome record, when it has one, with the superseding award's value, currency,
	// reason category, competitors and close date, and writes the entry and the event of §7.6.12.
	CorrectAward(ctx context.Context, actor evidence.Actor, traceID string, tenantID, tenderID uuid.UUID, a lifecycle.AwardFacts,
		reasonCategory *string) error
}
