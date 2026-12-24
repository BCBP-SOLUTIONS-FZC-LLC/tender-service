package authoring

import (
	"slices"
	"time"

	"github.com/google/uuid"
)

type SectionState string

const (
	SectionNotStarted SectionState = "not_started"
	SectionDrafting   SectionState = "drafting"
	SectionInReview   SectionState = "in_review"
	SectionApproved   SectionState = "approved"
	SectionAbandoned  SectionState = "abandoned"
)

type SectionType string

const (
	SectionDescriptive SectionType = "descriptive"
	SectionProcedural  SectionType = "procedural"
	SectionCompliance  SectionType = "compliance"
	SectionReference   SectionType = "reference"
)

func (t SectionType) Valid() bool {
	return t == SectionDescriptive || t == SectionProcedural || t == SectionCompliance || t == SectionReference
}

type Section struct {
	ID                      uuid.UUID
	TenantID                uuid.UUID
	DeliverableID           uuid.UUID
	TenderID                uuid.UUID
	Position                int
	Title                   string
	EntryKey                *string
	Type                    *SectionType
	Mandatory               bool
	Tiers                   []Tier
	State                   SectionState
	TierReached             Tier
	CurrentContentVersionID *uuid.UUID
	DependsOn               []uuid.UUID
	RecordVersion           int64
	CreatedAt               time.Time
	UpdatedAt               time.Time
}

func (s Section) Declares(t Tier) bool { return slices.Contains(s.Tiers, t) }

// Highest is the highest declared tier, or 0 for a Section that declares none.
func (s Section) Highest() Tier {
	if len(s.Tiers) == 0 {
		return 0
	}
	return slices.Max(s.Tiers)
}

// Waived is an optional Section nobody has submitted: it never holds the Deliverable back (§2.9.3, §7.3.8).
func (s Section) Waived() bool {
	return !s.Mandatory && (s.State == SectionNotStarted || s.State == SectionDrafting)
}

// Unsubmitted is a mandatory Section that holds the Deliverable back from review (§7.3.8 step 3).
func (s Section) Unsubmitted() bool {
	return s.Mandatory && (s.State == SectionNotStarted || s.State == SectionDrafting)
}
