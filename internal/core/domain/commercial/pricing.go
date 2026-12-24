package commercial

import (
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

type HandoffState string

const (
	HandoffSent     HandoffState = "sent"
	HandoffReturned HandoffState = "returned"
)

const EntryPricingHandoffMoved = "PricingHandoffMoved"

// VendorPrice is the selected vendor price of one Package, recorded when a hand-off is sent (§7.6.7 step 5). Amounts stay
// in the currency of the offer.
type VendorPrice struct {
	PackageID uuid.UUID `json:"package_id"`
	Amount    *string   `json:"amount,omitempty"`
	Currency  *string   `json:"currency,omitempty"`
}

// Handoff is one pricing package sent to the estimator and the priced result that returned (§2.18.4).
type Handoff struct {
	ID              uuid.UUID
	TenantID        uuid.UUID
	TenderID        uuid.UUID
	SentAt          time.Time
	SentByID        uuid.UUID
	KTIVersionID    uuid.UUID
	VendorPrices    []VendorPrice
	BundleObjectKey string
	BundleHash      string
	// BundleSizeBytes and BundleHash are of the package before encryption; BundleVersionIDs are the versions packed.
	BundleSizeBytes     int64
	BundleVersionIDs    []uuid.UUID
	ReturnedAt          *time.Time
	PricedDeliverableID *uuid.UUID
	DirectCost          *string
	IndirectCost        *string
	RiskCost            *string
	Currency            *string
	RecordVersion       int64
}

// PricedResult is the cost build-up a return writes once (§7.6.7 steps 9 to 11).
type PricedResult struct {
	DeliverableID uuid.UUID
	DirectCost    string
	IndirectCost  string
	RiskCost      string
	Currency      string
}

func (h Handoff) State() HandoffState {
	if h.ReturnedAt != nil {
		return HandoffReturned
	}
	return HandoffSent
}

// BundleObjectKey is where the pricing package of a hand-off is stored (§7.6.7 step 4).
func BundleObjectKey(tenantID, handoffID uuid.UUID) string {
	return "tenants/" + tenantID.String() + "/pricing/" + handoffID.String() + "/bundle.zip"
}

// NonNegativeMoney reports whether s is a money amount that is not below zero.
func NonNegativeMoney(s string) bool { return nonNegativeMoney(s) }

// HandoffMovedFacts is the PricingHandoffMoved payload; from is empty for a new hand-off.
func HandoffMovedFacts(id uuid.UUID, from, to HandoffState) map[string]any {
	var f any
	if from != "" {
		f = string(from)
	}
	return map[string]any{"handoff_id": id, "from_state": f, "to_state": string(to)}
}

// StalePrice is a Package whose selected offer differs from the price the latest hand-off recorded for it (§7.6.8 step 3).
type StalePrice struct {
	PackageID        uuid.UUID
	PriceSent        *string
	CurrencySent     *string
	PriceSelected    *string
	CurrencySelected *string
}

// PricingFlags is what a read finds of the latest hand-off against the selected vendor prices (§7.6.8).
type PricingFlags struct {
	HasHandoff      bool
	LatestHandoffID *uuid.UUID
	Differing       []StalePrice
	LatestChange    *time.Time
}

// Stale is the differing prices, or none when a price decision sealed at or after the latest price change clears the
// flag (§7.6.8 step 4).
func (f PricingFlags) Stale(decisionSealedAt *time.Time) []StalePrice {
	if !f.HasHandoff || (decisionSealedAt != nil && f.LatestChange != nil && !decisionSealedAt.Before(*f.LatestChange)) {
		return nil
	}
	return f.Differing
}

// Superseded reports whether a price decision was sealed before the latest price change (§7.6.8 step 6).
func (f PricingFlags) Superseded(decisionSealedAt *time.Time) bool {
	return decisionSealedAt != nil && f.LatestChange != nil && decisionSealedAt.Before(*f.LatestChange)
}

func init() {
	evidence.RegisterShape(EntryPricingHandoffMoved, "handoff_id", "from_state", "to_state")
}
