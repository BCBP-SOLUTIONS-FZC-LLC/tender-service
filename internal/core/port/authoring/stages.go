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
	Actor          evidence.Actor
	TraceID        string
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
