package authoring

import (
	"errors"
	"path"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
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
	// The scan and encryption columns of a file version (§3.5). They are job state, so no entry holds them.
	ScanState       ScanState
	ScanEngine      *string
	ScanClearedAt   *time.Time
	ScanCompletedAt *time.Time
	ObjectVersionID *string
	WrappedDataKey  *string
	DataKeyVersion  *int
	EncryptedAt     *time.Time
	// BoundVersionID is the version row the data key is bound to (§3.10).
	BoundVersionID *uuid.UUID
	ScanReason     *string
}

// ScanState is the scan state of a file version. A text version has none.
type ScanState string

const (
	ScanPending     ScanState = "pending"
	ScanClean       ScanState = "clean"
	ScanInfected    ScanState = "infected"
	ScanUnscannable ScanState = "unscannable"
	ScanFailed      ScanState = "failed"
)

// FileRefusal refuses a step that relies on a file version that is not clean (§7.3.7 step 16). A text version passes.
func (v ContentVersion) FileRefusal() error {
	switch {
	case !v.IsFile() || v.ScanState == ScanClean:
		return nil
	case v.ScanState == ScanPending:
		return errcode.New(errcode.DocumentScanPending, "")
	}
	return errcode.New(errcode.DocumentBlocked, "")
}

// Stored is where a clean file version's encrypted bytes are and what checks them. Call it only past FileRefusal.
func (v ContentVersion) Stored() envelope.StoredFile {
	f := envelope.StoredFile{TenantID: v.TenantID, ObjectKey: v.ObjectKey, SHA256: v.ContentHash, BoundRowID: v.ID}
	if v.BoundVersionID != nil {
		f.BoundRowID = *v.BoundVersionID
	}
	if v.ObjectVersionID != nil {
		f.ObjectVersionID = *v.ObjectVersionID
	}
	if v.WrappedDataKey != nil {
		f.WrappedKey = *v.WrappedDataKey
	}
	if v.SizeBytes != nil {
		f.Size = *v.SizeBytes
	}
	return f
}

// Pending is true for a file version whose bytes may not be relied on yet.
func (v ContentVersion) Pending() bool { return v.IsFile() && v.ScanState == ScanPending }

// UploadStagingKey is where the plain bytes of a file upload wait for their scan: the upload is the last part of the
// object key (§7.3.7 step 4).
func UploadStagingKey(tenantID uuid.UUID, objectKey string) string {
	return "staging/tenants/" + tenantID.String() + "/" + path.Base(objectKey)
}

// FileNotice is what the scan of a file version reads before its transaction: who is told, and whose artifact is being
// sealed (§7.3.7 steps 12 and 13).
type FileNotice struct {
	// Users maps a content version to the users its notice names. Holders are the step holders of its Deliverable.
	Users   map[uuid.UUID][]uuid.UUID
	Holders map[uuid.UUID][]uuid.UUID
	// SealStored names the Deliverables whose artifact has a sealed object already.
	SealStored map[uuid.UUID]bool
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
