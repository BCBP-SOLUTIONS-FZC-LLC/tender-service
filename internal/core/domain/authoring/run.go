package authoring

import (
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
)

// Run states, computed from the run's columns (§2.11.5).
const (
	RunStarting        = "starting"
	RunStarted         = "started"
	RunOutlineReleased = "outline_released"
	RunEnded           = "ended"
)

// Run end reasons (§6.2.3.10). The nine a failure event may carry are the ones after start_failed.
const (
	EndCompleted   = "completed"
	EndCancelled   = "cancelled"
	EndStartFailed = "start_failed"
	EndInternal    = "internal"
)

var failureReasons = []string{
	"scope_revoked", "quota_exhausted", "inference_unavailable", "residency_capacity", "artefact_store_unwritable",
	"gate_expired", "schema_violation", "tenant_suspended", EndInternal,
}

// FailureReason is a failure event's reason when it is one of the nine known, else internal (§7.3.19 step 5).
func FailureReason(reason string) string {
	if slices.Contains(failureReasons, reason) {
		return reason
	}
	return EndInternal
}

type Recipient struct {
	Kind string    `json:"kind"`
	ID   uuid.UUID `json:"id"`
}

// Run is one Automation run of a Deliverable (§2.11.5). The starter's identity headers are stored so every call made
// for the run carries them (§7.3.17 step 7).
type Run struct {
	ID                 uuid.UUID
	TenantID           uuid.UUID
	DeliverableID      uuid.UUID
	GenerationID       *string
	ArtefactID         *string
	StartedBy          uuid.UUID
	StarterRoles       []string
	StarterDepartments map[uuid.UUID]identity.Level
	Plan               string
	FeatureFlags       []string
	Residency          string
	PrincipalID        uuid.UUID
	Recipients         []Recipient
	AutoRelease        bool
	OutlineVersion     *int
	OutlineReleasedBy  *uuid.UUID
	OutlineReleasedAt  *time.Time
	OutlineAutomatic   *bool
	EndedAt            *time.Time
	EndReason          *string
	RecordVersion      int64
	CreatedAt          time.Time
}

func (r Run) State() string {
	switch {
	case r.EndedAt != nil:
		return RunEnded
	case r.OutlineReleasedAt != nil:
		return RunOutlineReleased
	case r.GenerationID != nil:
		return RunStarted
	}
	return RunStarting
}

// RunFacts is the payload of AutomationRunStarted.
func RunFacts(r Run) map[string]any {
	return map[string]any{
		"run_id": r.ID, "deliverable_id": r.DeliverableID, "started_by": r.StartedBy, "principal_id": r.PrincipalID,
		"auto_release_outline": r.AutoRelease,
	}
}

// Citation is an Assistance draft's artefact version and cited document versions, kept for 24 hours (TND-D151).
type Citation struct {
	TenantID     uuid.UUID
	GenerationID string
	SectionID    uuid.UUID
	ArtefactID   string
	VersionNo    int
	Cited        []uuid.UUID
}
