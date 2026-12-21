// Package sealing holds the domain of the Sealing and Decisions module (LLD §2.12, §2.13).
package sealing

import (
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

var ErrNotFound = errors.New("sealing: not found")

// ErrDecisionTaken is a second live bid or no-bid decision on a Tender (§7.4.2 step 10).
var ErrDecisionTaken = errors.New("sealing: a live bid or no-bid decision exists")

type ArtifactState string

const (
	ArtifactRendered   ArtifactState = "rendered"
	ArtifactSealed     ArtifactState = "sealed"
	ArtifactVoided     ArtifactState = "voided"
	ArtifactUnattached ArtifactState = "unattached"
)

// Template names of the artifacts the service renders: the built-in plain template, and a native file, which is its
// own artifact (§2.9.5, §7.4.10 step 4).
const (
	TemplatePlain      = "builtin:plain"
	TemplateNativeFile = "native_file"
)

// Artifact is the rendered and later sealed approval document of a Deliverable (§2.13).
type Artifact struct {
	ID                uuid.UUID
	TenantID          uuid.UUID
	DeliverableID     uuid.UUID
	RenderingTemplate string
	State             ArtifactState
	SourceVersions    []uuid.UUID
	RenderedObjectKey string
	RenderedHash      string
	RecordVersion     int64
	CreatedAt         time.Time

	// The columns a seal or an unattached attempt sets.
	SealedObjectKey      *string
	SealedHash           *string
	EmbeddedFileHash     *string
	ApproverID           *uuid.UUID
	ApproverDepartmentID *uuid.UUID
	SignatureImageHash   *string
	AuthTime             *time.Time
	SealingKeyVersion    *int
	// TSAProfile is the timestamp authority profile of the PDF's seal, set with the seal.
	TSAProfile *string
	SealedAt   *time.Time
	Protected  *string
	// TwoPersonRuleWaiverID is the waiver open at the approval, nil when the rule was on (§2.10.1).
	TwoPersonRuleWaiverID *uuid.UUID
	// TwoPersonRuleOffReason is that waiver's reason, set by the reads; nil after an erasure.
	TwoPersonRuleOffReason *string
}

// ArtifactSeal is what a sealed or unattached artifact records (§7.4.13 steps 22 and 28).
type ArtifactSeal struct {
	ObjectKey          string
	Hash               string
	EmbeddedFileHash   *string
	ApproverID         uuid.UUID
	DepartmentID       uuid.UUID
	SignatureImageHash string
	AuthTime           time.Time
	KeyVersion         int
	TSAProfile         string
	SealedAt           time.Time
	Protected          string
}

// PriceDecisionRef is a sealed price decision that satisfies the price rule of an approval (§7.4.12 step 4).
type PriceDecisionRef struct {
	ID       uuid.UUID
	SealedAt time.Time
}

// Live reports whether the artifact serves bytes: a voided artifact has none (§7.4.11 step 3).
func (a Artifact) Live() bool { return a.State != ArtifactVoided }

// ContentKey is the object the content route reads: the sealed object once sealed or unattached, else the rendered one.
func (a Artifact) ContentKey() string {
	if a.SealedObjectKey != nil {
		return *a.SealedObjectKey
	}
	return a.RenderedObjectKey
}

// SealedObjectKey is where a sealed artifact is stored (§7.4.13 step 14).
func SealedKey(tenantID, artifactID uuid.UUID) string {
	return "tenants/" + tenantID.String() + "/artifacts/" + artifactID.String() + "/sealed.pdf"
}

// EmbeddedObjectKey is where the native file of a sealed wrapper is locked beside it (§7.4.13 step 14).
func EmbeddedKey(tenantID, artifactID uuid.UUID) string {
	return "tenants/" + tenantID.String() + "/artifacts/" + artifactID.String() + "/native"
}

const (
	EntryArtifactSealed            = "ArtifactSealed"
	EntryApprovalAttemptUnattached = "ApprovalAttemptUnattached"
	EventDeliverableApproved       = "TenderDeliverableApproved"
)

const EntryArtifactVoided = "ArtifactVoided"

func init() {
	evidence.RegisterShape(EntryArtifactVoided, "artifact_id", "deliverable_id", "rendered_hash", "cause")
	evidence.RegisterShape(EntryDecisionRecorded, "decision_id", "kind", "outcome", "state", "rationale_hash", "risk_profile_id",
		"slot_count", "canonical_hash")
	evidence.RegisterShape(EntryArtifactSealed, "artifact_id", "deliverable_id", "approver_id", "rendered_hash", "sealed_hash",
		"embedded_file_hash", "signature_image_hash", "auth_time", "key_version")
	evidence.RegisterShape(EntryApprovalAttemptUnattached, "artifact_id", "deliverable_id", "approver_id", "rendered_hash", "sealed_hash",
		"signature_image_hash", "auth_time", "key_version")
	evidence.RegisterShape(EntryDecisionApprovalFilled, "decision_id", "slot_id", "approver_id", "approved_at", "auth_time", "warnings",
		"canonical_hash")
	evidence.RegisterShape(EntryDecisionCancelled, "decision_id", "reason")
}

// RenderedObjectKey is where a rendered artifact is stored (§7.4.10 step 5).
func RenderedObjectKey(tenantID, artifactID uuid.UUID) string {
	return "tenants/" + tenantID.String() + "/artifacts/" + artifactID.String() + "/rendered.pdf"
}
