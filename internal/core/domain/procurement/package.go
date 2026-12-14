// Package procurement holds the Packages, vendor invitations and post-bid register of the Procurement module (LLD §7.5).
package procurement

import (
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

type PackageState string

const (
	PackageDrafting        PackageState = "drafting"
	PackageIssued          PackageState = "issued"
	PackageOffersReceived  PackageState = "offers_received"
	PackageUnderEvaluation PackageState = "under_evaluation"
	PackageSelected        PackageState = "selected"
	PackageAbandoned       PackageState = "abandoned"
)

func (s PackageState) Valid() bool {
	switch s {
	case PackageDrafting, PackageIssued, PackageOffersReceived, PackageUnderEvaluation, PackageSelected, PackageAbandoned:
		return true
	}
	return false
}

// Editable reports whether a Package in the state takes an update (§7.5.1 step 8).
func (s PackageState) Editable() bool { return s != PackageSelected && s != PackageAbandoned }

// Open reports whether a Package in the state is still pursued: it can be issued or abandoned (§7.5.2 step 3, §7.5.5 step 2).
func (s PackageState) Open() bool { return s != PackageSelected && s != PackageAbandoned }

// Retenderable reports whether a Package in the state can go back to drafting for a new round (§7.5.4 step 1).
func (s PackageState) Retenderable() bool {
	return s == PackageOffersReceived || s == PackageUnderEvaluation || s == PackageSelected
}

const (
	// NameMax is the longest Package name.
	NameMax = 200
	// EntryPackageMoved is the evidence entry of a Package's move.
	EntryPackageMoved      = "PackageMoved"
	EntryPackageAbandoned  = "PackageAbandoned"
	EntryPackageRetendered = "PackageRetendered"
	// CausePackageCreated is the cause of the Stage a Package created after the package list approval starts.
	CausePackageCreated = "package_created"
	// CausePackageListApproved is the cause of the package workflows the package list approval starts.
	CausePackageListApproved = "package_list_approved"
	CausePackageAbandoned    = "package_abandoned"
	CausePackageRetendered   = "package_retendered"
	// AbandonByUser and AbandonTenderClosed are the reasons a Package is abandoned (§7.5.5 step 3, §7.5.10 step 1).
	AbandonByUser       = "by_user"
	AbandonTenderClosed = "tender_closed"
)

// AbandonedFacts are the facts of PackageAbandoned.
func AbandonedFacts(p Package, from PackageState, reason string) map[string]any {
	return map[string]any{
		"package_id": p.ID, "tender_id": p.TenderID, "ordinal": p.Ordinal, "round": p.Round, "from_state": string(from), "reason": reason,
	}
}

// RetenderedFacts are the facts of PackageRetendered; p is the Package before the move.
func RetenderedFacts(p Package, round int, fallAway *string) map[string]any {
	var reason any
	if fallAway != nil {
		reason = *fallAway
	}
	return map[string]any{
		"package_id": p.ID, "tender_id": p.TenderID, "ordinal": p.Ordinal, "from_state": string(p.State), "from_round": p.Round,
		"round": round, "fall_away_reason": reason,
	}
}

var (
	ErrNotFound = errors.New("procurement: not found")
	// ErrOrdinalTaken is a concurrent creation that took the same ordinal; the caller retries.
	ErrOrdinalTaken = errors.New("procurement: ordinal taken")
	// ErrPackageLimit is a creation past the per-Tender limit of 250 Packages.
	ErrPackageLimit = errors.New("procurement: package limit reached")
)

// Package is a unit of scope the company intends to subcontract (§2.6), with the counts of its current round.
type Package struct {
	ID                 uuid.UUID
	TenantID           uuid.UUID
	TenderID           uuid.UUID
	Ordinal            int
	Name               string
	OwningDepartmentID uuid.UUID
	State              PackageState
	Round              int
	OfferDueAt         *time.Time
	SectionID          *uuid.UUID
	AbandonReason      *string
	Invited            int
	Responded          int
	Outstanding        int
	// Issues are read on the single-record read only.
	Issues        []Issue
	RecordVersion int64
	UpdatedAt     time.Time
}

// Issue is one issue sent to a Package's vendors, from its vendor_package Submission record.
type Issue struct {
	SubmissionID           uuid.UUID
	SentAt                 time.Time
	Channel                string
	AboutDocumentVersionID *uuid.UUID
}

// NewPackage is a creation request (§5.2.5.1.2).
type NewPackage struct {
	Name               string
	OwningDepartmentID uuid.UUID
	OfferDueAt         *time.Time
	SectionID          *uuid.UUID
}

// Patch names the fields an update replaces (§5.2.5.1.4).
type Patch struct {
	Name               *string
	OwningDepartmentID *uuid.UUID
	OfferDueAt         *time.Time
	SectionID          *uuid.UUID
}

// ValidFallAwayReason reports whether s is a reason a person gives for a selection that falls away (§7.5.4 step 6).
func ValidFallAwayReason(s string) bool { return s == "company_withdrew" || s == "vendor_withdrew" }

// Retender is a re-tender request (§7.5.4).
type Retender struct {
	RecordVersion  int64
	OfferDueAt     *time.Time
	FallAwayReason *string
}

// MovedFacts are the facts of PackageMoved. from is empty for a creation.
func MovedFacts(p Package, from PackageState, to PackageState) map[string]any {
	var f any
	if from != "" {
		f = string(from)
	}
	return map[string]any{
		"package_id": p.ID, "tender_id": p.TenderID, "ordinal": p.Ordinal, "round": p.Round, "from_state": f, "to_state": string(to),
	}
}

func init() {
	evidence.RegisterShape(EntryPackageMoved, "package_id", "tender_id", "ordinal", "round", "from_state", "to_state")
	evidence.RegisterShape(EntryPackageAbandoned, "package_id", "tender_id", "ordinal", "round", "from_state", "reason")
	evidence.RegisterShape(EntryPackageRetendered, "package_id", "tender_id", "ordinal", "from_state", "from_round", "round", "fall_away_reason")
}
