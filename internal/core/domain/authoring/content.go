package authoring

import (
	"time"

	"github.com/google/uuid"
)

// ContentVersion is one recorded version of a Section, never changed (§2.9.4).
type ContentVersion struct {
	ID                       uuid.UUID
	TenantID                 uuid.UUID
	SectionID                uuid.UUID
	VersionNo                int
	ObjectKey                string
	ContentHash              string
	AuthorID                 uuid.UUID
	GenerationID             *string
	GenerationSectionVersion *string
	KTIVersionID             *uuid.UUID
	CausedByCommentID        *uuid.UUID
	FileName                 *string
	MediaType                *string
	CitedDocumentVersions    []uuid.UUID
	CreatedAt                time.Time
}

func (v ContentVersion) IsFile() bool { return v.FileName != nil }

// SupersededTerms is true when the version was drafted against an extraction older than the latest (§7.3.5 step 4).
func (v ContentVersion) SupersededTerms(latestKTI *uuid.UUID) bool {
	return v.KTIVersionID != nil && latestKTI != nil && *v.KTIVersionID != *latestKTI
}

// ReviewOutcome is an approve or a return recorded against one Section and content version (§2.10.2).
type ReviewOutcome struct {
	ID                  uuid.UUID
	TenantID            uuid.UUID
	SectionID           uuid.UUID
	ContentVersionID    uuid.UUID
	Tier                Tier
	Approved            bool
	ActorID             uuid.UUID
	ReturnTargetNodeKey *string
	CreatedAt           time.Time
}

// FileObjectKey is where an uploaded file version is stored, under the tenant prefix (§7.3.7 step 4).
func FileObjectKey(tenantID, sectionID, uploadID uuid.UUID) string {
	return "tenants/" + tenantID.String() + "/sections/" + sectionID.String() + "/files/" + uploadID.String()
}

// ContentObjectKey is where the text of a content version is stored, under the tenant prefix (§7.3.6 step 9).
func ContentObjectKey(tenantID, sectionID, versionID uuid.UUID) string {
	return "tenants/" + tenantID.String() + "/sections/" + sectionID.String() + "/versions/" + versionID.String()
}
