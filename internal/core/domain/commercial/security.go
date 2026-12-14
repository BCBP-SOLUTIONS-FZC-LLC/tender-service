package commercial

import (
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

type SecurityKind string

const (
	SecurityBidBond                 SecurityKind = "bid_bond"
	SecurityPerformanceBond         SecurityKind = "performance_bond"
	SecurityAdvancePaymentGuarantee SecurityKind = "advance_payment_guarantee"
	SecurityRetentionBond           SecurityKind = "retention_bond"
	SecurityInsuranceCertificate    SecurityKind = "insurance_certificate"
)

func (k SecurityKind) Valid() bool {
	switch k {
	case SecurityBidBond, SecurityPerformanceBond, SecurityAdvancePaymentGuarantee, SecurityRetentionBond, SecurityInsuranceCertificate:
		return true
	}
	return false
}

type SecurityStatus string

const (
	SecurityRequested          SecurityStatus = "requested"
	SecurityReceived           SecurityStatus = "received"
	SecuritySubmitted          SecurityStatus = "submitted"
	SecurityExtensionRequested SecurityStatus = "extension_requested"
	SecurityExtended           SecurityStatus = "extended"
	SecurityReleased           SecurityStatus = "released"
	SecurityExpired            SecurityStatus = "expired"
	SecurityCancelled          SecurityStatus = "cancelled"
)

func (s SecurityStatus) Valid() bool {
	switch s {
	case SecurityRequested, SecurityReceived, SecuritySubmitted, SecurityExtensionRequested, SecurityExtended, SecurityReleased,
		SecurityExpired, SecurityCancelled:
		return true
	}
	return false
}

// Terminal reports whether a record in the status takes no further move (§2.18.3 rule 20).
func (s SecurityStatus) Terminal() bool {
	return s == SecurityReleased || s == SecurityExpired || s == SecurityCancelled
}

// Expirable reports whether a record in the status holds a filed instrument whose validity end can pass (§7.6.4 step 6).
func (s SecurityStatus) Expirable() bool {
	return s == SecurityReceived || s == SecuritySubmitted || s == SecurityExtensionRequested || s == SecurityExtended
}

const (
	EntrySecurityRecordMoved = "SecurityRecordMoved"
	EntrySecurityCancelled   = "SecurityCancelled"
)

// Security is one bond, guarantee or insurance a Tender needs. Dates are ISO calendar dates, so they compare as text.
type Security struct {
	ID                uuid.UUID
	TenantID          uuid.UUID
	TenderID          uuid.UUID
	Kind              SecurityKind
	Status            SecurityStatus
	Amount            *string
	Currency          *string
	Beneficiary       *string
	Issuer            *string
	RequiredForm      *string
	ValidUntil        *string
	RequiredUntil     *string
	DueOn             *string
	ReturnableKey     *string
	DocumentVersionID *uuid.UUID
	ReleaseDue        bool
	RecordVersion     int64
	UpdatedAt         time.Time
}

// SecurityFields are the descriptive fields a request names (§5.2.6.2.2, §5.2.6.2.4).
type SecurityFields struct {
	Amount        *string
	Currency      *string
	Beneficiary   *string
	Issuer        *string
	RequiredForm  *string
	RequiredUntil *string
	DueOn         *string
	ReturnableKey *string
}

// Apply returns the security with each field the patch names replaced.
func (f SecurityFields) Apply(s Security) Security {
	replace := func(dst **string, v *string) {
		if v != nil {
			*dst = v
		}
	}
	replace(&s.Amount, f.Amount)
	replace(&s.Currency, f.Currency)
	replace(&s.Beneficiary, f.Beneficiary)
	replace(&s.Issuer, f.Issuer)
	replace(&s.RequiredForm, f.RequiredForm)
	replace(&s.RequiredUntil, f.RequiredUntil)
	replace(&s.DueOn, f.DueOn)
	replace(&s.ReturnableKey, f.ReturnableKey)
	return s
}

// CheckAmount refuses an amount without a currency or a currency without an amount, as the table does.
func (s Security) CheckAmount() []errcode.FieldError {
	switch {
	case s.Amount != nil && s.Currency == nil:
		return []errcode.FieldError{{Field: "currency", Message: "is required with amount"}}
	case s.Amount == nil && s.Currency != nil:
		return []errcode.FieldError{{Field: "amount", Message: "is required with currency"}}
	}
	return nil
}

// securityMoves are the moves the status route makes, by target status (§7.6.3 rule 3).
var securityMoves = map[SecurityStatus][]SecurityStatus{
	SecurityReceived:  {SecurityRequested},
	SecuritySubmitted: {SecurityReceived},
	SecurityExtended:  {SecurityExtensionRequested},
	SecurityReleased:  {SecurityReceived, SecuritySubmitted, SecurityExtensionRequested, SecurityExtended},
	SecurityCancelled: {SecurityRequested},
}

// RouteMove reports whether the status route moves a record from one status to another.
func RouteMove(from, to SecurityStatus) bool {
	for _, f := range securityMoves[to] {
		if f == from {
			return true
		}
	}
	return false
}

// FilesInstrument reports whether a move to the status files an instrument or its amendment, which names a document
// version and a validity end (§7.6.3 rule 4).
func FilesInstrument(to SecurityStatus) bool { return to == SecurityReceived || to == SecurityExtended }

// Releasable reports whether the record may move to released: a bid bond only when its release is due (§7.6.3 rule 5).
func (s Security) Releasable() bool { return s.Kind != SecurityBidBond || s.ReleaseDue }

// CoverageGap reports whether the record ends before the date it must cover: a bid bond covers the Tender's offer
// validity end, any other kind its own required_until, and a kind with neither has no gap (§7.6.3 rule 11).
func (s Security) CoverageGap(offerValidUntil *time.Time) bool {
	if s.ValidUntil == nil {
		return false
	}
	must := s.RequiredUntil
	if s.Kind == SecurityBidBond {
		must = nil
		if offerValidUntil != nil {
			day := offerValidUntil.UTC().Format(time.DateOnly)
			must = &day
		}
	}
	return must != nil && *s.ValidUntil < *must
}

// SecurityMovedFacts is the SecurityRecordMoved payload; from is empty for a new record (§7.6.3 rule 8).
func SecurityMovedFacts(s Security, from, to SecurityStatus) map[string]any {
	var f any
	if from != "" {
		f = string(from)
	}
	return map[string]any{"security_id": s.ID, "kind": string(s.Kind), "from_state": f, "to_state": string(to)}
}

// BondMove is a bid bond a validity extension moved to extension_requested, with the status it left.
type BondMove struct {
	ID   uuid.UUID
	From SecurityStatus
}

// SecurityCancelledFacts is the SecurityCancelled payload.
func SecurityCancelledFacts(s Security) map[string]any {
	return map[string]any{"security_id": s.ID, "kind": string(s.Kind)}
}

// CoverageItem is the coverage of one live security. MustCoverUntil is nil when the Tender names no date to cover.
type CoverageItem struct {
	SecurityID     uuid.UUID
	Kind           SecurityKind
	Status         SecurityStatus
	ValidUntil     *string
	MustCoverUntil *string
	Covers         bool
	DaysRemaining  int
}

// Coverage is the coverage of a Tender's live securities (§7.6.3 rule 11).
type Coverage struct {
	AllCovered bool
	Items      []CoverageItem
}

func init() {
	evidence.RegisterShape(EntrySecurityRecordMoved, "security_id", "kind", "from_state", "to_state")
	evidence.RegisterShape(EntrySecurityCancelled, "security_id", "kind")
}
