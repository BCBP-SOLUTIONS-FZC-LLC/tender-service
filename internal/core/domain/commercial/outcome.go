package commercial

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

// Evidence entry and event of the outcome record (LLD §7.6.12 rule 9, §6.2.6.4).
const (
	EntryOutcomeWritten  = "OutcomeWritten"
	EventOutcomeRecorded = "TenderOutcomeRecorded"
)

func init() {
	evidence.RegisterShape(EntryOutcomeWritten, "tender_id", "final_state")
}

// OutcomeWrittenFacts is the OutcomeWritten payload.
func OutcomeWrittenFacts(tenderID uuid.UUID, finalState string) map[string]any {
	return map[string]any{"tender_id": tenderID, "final_state": finalState}
}

// Outcome is the outcome record of a Tender that reached Won or a closed state (LLD §2.18). It holds identifiers,
// dates, values and structured data, and no free text. Money and hours are decimal strings. Competitors is the JSON
// list the award response named.
type Outcome struct {
	ID             uuid.UUID
	TenantID       uuid.UUID
	TenderID       uuid.UUID
	ChainSeq       int64
	ClientID       *uuid.UUID
	Sector         *string
	Region         *string
	FinalState     string
	SubmittedAt    *time.Time
	ClosedOn       string
	ReasonCategory *string
	EstimatedValue *string
	AwardedValue   *string
	Currency       *string
	BidCostHours   *string
	BidCostAmount  *string
	// BidCostCurrency is the currency of BidCostAmount, kept apart from Currency, which is the estimate's or the award's.
	BidCostCurrency *string
	// BidCostByCategory is the amount of each set category by its key. The store reads it when it inserts the record.
	BidCostByCategory json.RawMessage
	// WithdrawnBy is company or counterparty on a withdrawn record, else nil.
	WithdrawnBy   *string
	Competitors   json.RawMessage
	Restricted    bool
	RecordVersion int64
	OccurredAt    time.Time
}

// HasBidCostCategories reports whether the record holds an amount of any category.
func (o Outcome) HasBidCostCategories() bool {
	return len(o.BidCostByCategory) > 0 && string(o.BidCostByCategory) != "{}"
}

// OutcomeAward is what a superseding award response sets on the record (LLD §7.6.12 rule 11). EstimatedValue and
// Currency carry the one-currency rule of rule 7 already applied. ClosedOn is nil to keep the stored date.
type OutcomeAward struct {
	AwardedValue   *string
	EstimatedValue *string
	Currency       *string
	ReasonCategory *string
	Competitors    json.RawMessage
	ClosedOn       *string
}

// Values applies the one-currency rule of LLD §7.6.12 rule 7. The record holds one currency, so an awarded value in a
// currency other than the estimate's keeps its own currency and leaves the estimated value empty. A record with no
// awarded value keeps the estimate's currency.
func Values(estimate, estimateCurrency, awarded, awardedCurrency *string) (est, award, currency *string) {
	switch {
	case awarded == nil:
		return estimate, nil, estimateCurrency
	case awardedCurrency == nil || estimateCurrency != nil && *estimateCurrency == *awardedCurrency:
		return estimate, awarded, estimateCurrency
	}
	return nil, awarded, awardedCurrency
}
