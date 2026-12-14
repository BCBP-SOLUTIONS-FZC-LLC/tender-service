// Package authoring holds the ports of the Authoring and Review module.
package authoring

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

// StageStart is a Stage being inserted with the Deliverable set its start resolved.
type StageStart struct {
	TenantID       uuid.UUID
	TenderID       uuid.UUID
	StageID        uuid.UUID
	PackageID      *uuid.UUID
	ProfileVersion string
	Set            authoring.Set
	// Reopen names the Approved Deliverables a revised offer takes into the new Stage as a new round, in place of
	// creating the set's Deliverables (§7.1.22 step 7, §7.3.30).
	Reopen  []Reopened
	Actor   evidence.Actor
	TraceID string
}

// Reopened is a Deliverable a revised offer reopens, with its key, which finds its plan in the Stage's set.
type Reopened struct {
	DeliverableID uuid.UUID
	Key           string
}

// StageEnd is a Stage that reached a final state for a cause other than a closing Tender (§7.3.31).
type StageEnd struct {
	TenantID uuid.UUID
	TenderID uuid.UUID
	StageID  uuid.UUID
	Cause    string
	Actor    evidence.Actor
	TraceID  string
}

// StageDeliverables is how a Stage start and a Stage end reach the module. Both run inside the
// caller's transaction, after its Tender and Stage locks, and make no peer call.
// OwnedNodes reports whether a node of a Stage's workflow is the prepare, review or approve node of a Deliverable or
// the participation node of a question, whose step the generic step routes refuse (§7.1.24 step 3).
type OwnedNodes interface {
	NodeOwned(ctx context.Context, tenantID, tenderID, stageID uuid.UUID, nodeKey string) (bool, error)
}

type StageDeliverables interface {
	// Created creates the Stage's Deliverables and Sections and its participation questions (§7.3.2, §7.3.29 step 1).
	Created(ctx context.Context, s StageStart) error
	// Ended abandons the Stage's Deliverables that are neither Approved nor Abandoned (§7.3.31).
	Ended(ctx context.Context, s StageEnd) error
}

// DeliverableRole is a Deliverable with the role the deliverable_roles map of its pinned profile version names for it
// under its Stage type: compiled_offer, contract_review, package_list, or empty (§16.12).
type DeliverableRole struct {
	ID        uuid.UUID
	Key       string
	StageID   uuid.UUID
	StageType string
	Role      string
	State     authoring.DeliverableState
}

// RoledDeliverables reads a Deliverable of the Tender with its role; another Tender's Deliverable answers
// authoring.ErrNotFound (§7.4.2 step 11, §7.4.12 step 2).
type RoledDeliverables interface {
	DeliverableRole(ctx context.Context, tenantID, tenderID, deliverableID uuid.UUID) (DeliverableRole, error)
}
