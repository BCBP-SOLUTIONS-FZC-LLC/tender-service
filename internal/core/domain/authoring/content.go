package authoring

import (
	"errors"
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
	SizeBytes                *int64
	CitedDocumentVersions    []uuid.UUID
	CreatedAt                time.Time
}

// Causes of a removed source, the values of the TenderSectionSourceRemoved event (§6.2.3.17).
const (
	SourceDeleted = "deleted"
	SourceMoved   = "moved"
)

// RemovedSource is a document version a content version cites that is no longer live (§5.2.3.2.2).
type RemovedSource struct {
	DocumentVersionID uuid.UUID
	Cause             string
	RemovedAt         time.Time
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
	// TwoPersonRuleWaiverID is the waiver open when the outcome was made, nil when the rule was on (§7.3.24 step 2).
	TwoPersonRuleWaiverID *uuid.UUID
	// TwoPersonRuleOffReason is that waiver's reason, set by the reads; nil after an erasure (§7.3.24 step 9).
	TwoPersonRuleOffReason *string
	CreatedAt              time.Time
}

// Comment attaches to a passage of one content version; its body, quoted passage and position are one protected
// value (§2.10.4).
type Comment struct {
	ID               uuid.UUID
	TenantID         uuid.UUID
	SectionID        uuid.UUID
	ContentVersionID uuid.UUID
	ParentID         *uuid.UUID
	OutcomeID        *uuid.UUID
	AuthorID         uuid.UUID
	SystemAuthored   bool
	ResolvedBy       *uuid.UUID
	ResolvedAt       *time.Time
	Protected        string
	RecordVersion    int64
	CreatedAt        time.Time
}

// ErrTwoPersonRule is the database's refusal of an outcome that breaks the two-person rule (§7.3.24 rule 4).
var ErrTwoPersonRule = errors.New("authoring: two-person rule")

// FileObjectKey is where an uploaded file version is stored, under the tenant prefix (§7.3.7 step 4).
func FileObjectKey(tenantID, sectionID, uploadID uuid.UUID) string {
	return "tenants/" + tenantID.String() + "/sections/" + sectionID.String() + "/files/" + uploadID.String()
}

// ContentObjectKey is where the text of a content version is stored, under the tenant prefix (§7.3.6 step 9).
func ContentObjectKey(tenantID, sectionID, versionID uuid.UUID) string {
	return "tenants/" + tenantID.String() + "/sections/" + sectionID.String() + "/versions/" + versionID.String()
}
