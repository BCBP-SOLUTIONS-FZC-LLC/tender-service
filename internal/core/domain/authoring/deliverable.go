// Package authoring holds the domain of the Authoring and Review module (LLD §2.9 to §2.11, §2.15).
package authoring

import (
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
)

var ErrNotFound = errors.New("authoring: not found")

// ErrItemLinked answers a gap that names a Register item another gap already names (§7.3.20 step 8).
var ErrItemLinked = errors.New("authoring: the Register item serves another gap")

// ErrRunLive answers a second live run of a Deliverable (§7.3.17 step 6).
var ErrRunLive = errors.New("authoring: the Deliverable holds a live run")

// ErrReferenced answers the delete of a row another row still names.
var ErrReferenced = errors.New("authoring: the row is referenced")

type DeliverableState string

const (
	DeliverableNotStarted       DeliverableState = "not_started"
	DeliverableInPreparation    DeliverableState = "in_preparation"
	DeliverableInReview         DeliverableState = "in_review"
	DeliverableAwaitingApproval DeliverableState = "awaiting_approval"
	DeliverableApproved         DeliverableState = "approved"
	DeliverableAbandoned        DeliverableState = "abandoned"
)

type Eligibility string

const (
	Generatable          Eligibility = "generatable"
	PartiallyGeneratable Eligibility = "partially_generatable"
	NotGeneratable       Eligibility = "not_generatable"
)

func (e Eligibility) Valid() bool {
	return e == Generatable || e == PartiallyGeneratable || e == NotGeneratable
}

// Tier is one level of the review chain: 1 prepare, 2 review, 3 approve (§2.9.3).
type Tier int16

const (
	TierPrepare Tier = 1
	TierReview  Tier = 2
	TierApprove Tier = 3
)

// NodeKeys are the Workflow Engine nodes of a Deliverable's tiers in its owning department.
type NodeKeys struct {
	Prepare *string
	Review  *string
	Approve *string
}

func (n NodeKeys) Of(t Tier) *string {
	switch t {
	case TierPrepare:
		return n.Prepare
	case TierReview:
		return n.Review
	case TierApprove:
		return n.Approve
	}
	return nil
}

// TierOf names the tier whose node key is key, or 0 when key names none of them.
func (n NodeKeys) TierOf(key string) Tier {
	for _, t := range []Tier{TierPrepare, TierReview, TierApprove} {
		if k := n.Of(t); k != nil && *k == key {
			return t
		}
	}
	return 0
}

// HeldTier is the highest tier whose node is among the live nodes, or 0 when none is.
func (n NodeKeys) HeldTier(live []string) Tier {
	var held Tier
	for _, k := range live {
		if t := n.TierOf(k); t > held {
			held = t
		}
	}
	return held
}

// ArtifactSummary is a Deliverable's live artifact as the detail read shows it.
type ArtifactSummary struct {
	ID           uuid.UUID
	State        string
	RenderedHash string
	RenderedAt   time.Time
}

type Deliverable struct {
	ID                      uuid.UUID
	TenantID                uuid.UUID
	TenderID                uuid.UUID
	StageID                 uuid.UUID
	PackageID               *uuid.UUID
	Key                     string
	Title                   string
	SkeletonKey             *string
	ProfileVersion          string
	Eligibility             Eligibility
	NativeFile              bool
	OwningDepartmentID      uuid.UUID
	ContributingDepartments []uuid.UUID
	Nodes                   NodeKeys
	State                   DeliverableState
	// OwnerUserID is the person responsible for the whole document; the workflow step keeps its own assignees (§2.9.2).
	OwnerUserID   *uuid.UUID
	DueAt         *time.Time
	RecordVersion int64
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// Assignment is an edit of a Deliverable's owner and due date. A field that is not Set keeps its value; a Set field with
// no value clears it.
type Assignment struct {
	Owner         OptionalID
	Due           OptionalTime
	RecordVersion int64
}

type OptionalID struct {
	Set   bool
	Value *uuid.UUID
}

type OptionalTime struct {
	Set   bool
	Value *time.Time
}

// Apply is the Deliverable with the edit's owner and due date.
func (a Assignment) Apply(d Deliverable) Deliverable {
	if a.Owner.Set {
		d.OwnerUserID = a.Owner.Value
	}
	if a.Due.Set {
		d.DueAt = a.Due.Value
	}
	return d
}

// Overdue is true for an open Deliverable whose due date has passed.
func (d Deliverable) Overdue(now time.Time) bool {
	return d.DueAt != nil && d.Open() && d.DueAt.Before(now)
}

// Departments are the owning and contributing departments.
func (d Deliverable) Departments() []uuid.UUID {
	return append([]uuid.UUID{d.OwningDepartmentID}, d.ContributingDepartments...)
}

func (d Deliverable) HasDepartment(id uuid.UUID) bool {
	return slices.Contains(d.Departments(), id)
}

// Open is true while the Deliverable is neither Approved nor Abandoned (§7.3.31 step 1).
func (d Deliverable) Open() bool {
	return d.State != DeliverableApproved && d.State != DeliverableAbandoned
}
