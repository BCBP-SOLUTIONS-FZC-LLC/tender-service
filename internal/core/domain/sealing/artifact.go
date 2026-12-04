// Package sealing holds the domain of the Sealing and Decisions module (LLD §2.12, §2.13).
package sealing

import (
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

var ErrNotFound = errors.New("sealing: not found")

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
}

const EntryArtifactVoided = "ArtifactVoided"

func init() {
	evidence.RegisterShape(EntryArtifactVoided, "artifact_id", "deliverable_id", "rendered_hash", "cause")
}

// RenderedObjectKey is where a rendered artifact is stored (§7.4.10 step 5).
func RenderedObjectKey(tenantID, artifactID uuid.UUID) string {
	return "tenants/" + tenantID.String() + "/artifacts/" + artifactID.String() + "/rendered.pdf"
}
