// Package documents holds the Documents module's domain (LLD §2.7).
package documents

import (
	"errors"
	"path"
	"regexp"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
)

var ErrNotFound = errors.New("not found")

// ErrOriginalExists answers an insert that lost to a concurrent recording of the same bytes in the Tender (§7.2.2 step 6).
var ErrOriginalExists = errors.New("a live original of these bytes exists")

type IngestState string

const (
	IngestReceived    IngestState = "received"
	IngestClassified  IngestState = "classified"
	IngestIndexed     IngestState = "indexed"
	IngestQuarantined IngestState = "quarantined"
)

type RoleSource string

const (
	RoleClaim    RoleSource = "claim"
	RoleProposal RoleSource = "proposal"
	RolePerson   RoleSource = "person"
)

const (
	RoleUnknown  = "unknown"
	RoleAddendum = "addendum"
)

// MaxBatch is the number of files of one upload or recording call (§7.2.1 step 3).
const MaxBatch = 20

var (
	sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)
	mediaType = regexp.MustCompile(`^[a-z0-9!#$&^_.+-]+/[a-z0-9!#$&^_.+-]+$`)
)

func ValidHash(s string) bool      { return sha256Hex.MatchString(s) }
func ValidMediaType(s string) bool { return len(s) <= 255 && mediaType.MatchString(s) }

func StagingKey(tenantID, versionID uuid.UUID) string {
	return "staging/tenants/" + tenantID.String() + "/" + versionID.String()
}

// Tenant-level purposes (§2.7).
const (
	PurposeLibraryItem            = "library_item"
	PurposeVendorPrequalification = "vendor_prequalification"
)

func ValidPurpose(s string) bool {
	return s == PurposeLibraryItem || s == PurposeVendorPrequalification
}

// TenantObjectKey is the final object of a tenant-level version.
func TenantObjectKey(tenantID, versionID uuid.UUID) string {
	return "tenants/" + tenantID.String() + "/documents/" + versionID.String()
}

func ObjectKey(tenantID, tenderID, versionID uuid.UUID) string {
	return "tenants/" + tenantID.String() + "/tenders/" + tenderID.String() + "/documents/" + versionID.String()
}

// Source is how a version's file arrived (§2.7).
type Source string

const (
	SourceUpload         Source = "upload"
	SourceMailAttachment Source = "mail_attachment"
	SourceMailLink       Source = "mail_link"
)

// HandoverObjectKey is the key of a version recorded on a handover that has no Tender (§3.4).
func HandoverObjectKey(tenantID, handoverID, versionID uuid.UUID) string {
	return "tenants/" + tenantID.String() + "/handovers/" + handoverID.String() + "/documents/" + versionID.String()
}

type Version struct {
	ID         uuid.UUID
	TenantID   uuid.UUID
	TenderID   *uuid.UUID
	HandoverID *uuid.UUID
	// Source says how the file arrived; empty records as an upload (§2.7).
	Source           Source
	MailLinkNo       *int
	UploadedBy       *uuid.UUID
	TenantLevel      bool
	TenantPurpose    *string
	DocumentID       uuid.UUID
	VersionNo        int
	ArchiveVersionID *uuid.UUID
	PackageID        *uuid.UUID
	PartnerID        *uuid.UUID
	VendorID         *uuid.UUID
	ObjectKey        string
	ObjectVersionID  *string
	WrappedDataKey   *string
	DataKeyVersion   *int
	EncryptedAt      *time.Time
	// AnnouncedAt is when TenderDocumentVersionReceived was enqueued for the version; nil until it is.
	AnnouncedAt      *time.Time
	UploadID         *string
	NextPart         *int
	PendingKey       *string
	StagingVersion   *string
	Attempts         int
	ArchiveAttempts  int
	ContentHash      string
	SizeBytes        int64
	MediaType        string
	ReceivedAt       time.Time
	IngestState      IngestState
	IngestStage      *string
	IngestFailures   int
	QuarantineReason *string
	Role             string
	RoleSource       RoleSource
	RoleConfidence   float64
	RoleVersion      int
	// RoleReindexedVersion is the role number ingestion last indexed.
	RoleReindexedVersion int
	AddendumReasons      []string
	AddendumMaterial     *bool
	DeletedAt            *time.Time
	DeletedReason        *string
	PurgeDueAt           *time.Time
	PurgedAt             *time.Time
	Name                 *string
	FolderPath           *string
	ArchiveExpansion     *string
	DuplicateOfID        *uuid.UUID
	RecordVersion        int64
	Cited                bool
	// The scan columns of §3.4. ScanRequestedAt is nil while no attempt is open.
	ScanState           ScanState
	ScanRequestID       *uuid.UUID
	ScanRequestedAt     *time.Time
	ScanAcceptedAt      *time.Time
	ScanObjectVersionID *string
	ScanAttempts        int
	ScanCompletedAt     *time.Time
	ScanEngine          *string
	// File marks a Deliverable file version as the scan and encryption jobs see it; ScanClearedAt is when its scan
	// answered clean, which leaves it pending until its object is stored (§7.3.7 step 12).
	File          bool
	ScanClearedAt *time.Time
}

// Table is the table of the row, which the data key is bound to (§3.10).
func (v Version) Table() string {
	if v.File {
		return TargetContentVersion
	}
	return TargetDocumentVersion
}

// Readable is nil when the version's bytes may be opened: clean and stored encrypted, so nothing is read from the
// staging area (LLD §7.2.22 steps 1 and 11).
func (v Version) Readable() ScanGate {
	switch {
	case v.ScanState.Blocked() || (v.QuarantineReason != nil && *v.QuarantineReason == ReasonStagingMismatch):
		return ScanGateBlocked
	case v.ScanState != ScanClean || !v.Encrypted():
		return ScanGatePending
	}
	return ScanGateOpen
}

// Citable refuses a record that names a version the scan has not cleared; blocked wins over pending. Every record that
// takes a version as evidence or attachment passes through it (§7.2.22 step 18).
func Citable(versions ...Version) error {
	pending := false
	for _, v := range versions {
		if v.Readable() == ScanGateBlocked {
			return errcode.New(errcode.DocumentBlocked, "")
		}
		pending = pending || v.ScanState != ScanClean
	}
	if pending {
		return errcode.New(errcode.DocumentScanPending, "")
	}
	return nil
}

// ScanGate is whether the scan lets a version be read.
type ScanGate int

const (
	ScanGateOpen ScanGate = iota
	ScanGatePending
	ScanGateBlocked
)

func (v Version) Searchable() bool { return v.IngestState == IngestIndexed && v.DeletedAt == nil }

// RoleReindexPending is true while ingestion has not indexed the version's latest role.
func (v Version) RoleReindexPending() bool { return v.RoleReindexedVersion < v.RoleVersion }

func (v Version) AddendumPending() bool {
	return len(v.AddendumReasons) > 0 && v.AddendumMaterial == nil
}

func (v Version) Encrypted() bool { return v.WrappedDataKey != nil }

// KeyRowID is the row the version's stored object and data key belong to: the one the last segment of its object key
// names (LLD §7.2.19 step 10). The recorded original can be another row, after a restore or a filed handover.
func (v Version) KeyRowID() uuid.UUID {
	if id, err := uuid.Parse(path.Base(v.ObjectKey)); err == nil {
		return id
	}
	return v.ID
}

// IsLibraryItem is true for a tenant-level version uploaded for a library item.
func (v Version) IsLibraryItem() bool {
	return v.TenantLevel && v.TenantPurpose != nil && *v.TenantPurpose == PurposeLibraryItem
}

// Announceable is true for a live version that the encryption job announces to ingestion: a version of a Tender, or a
// library_item version of the tenant, and never an archive (§7.2.19 step 6).
func (v Version) Announceable() bool {
	return v.ArchiveExpansion == nil && v.DeletedAt == nil && (v.TenderID != nil || v.IsLibraryItem())
}

// HandedToIngestion is true for a library_item version that was announced, so its purge is announced too (§7.2.8 step 5).
func (v Version) HandedToIngestion() bool { return v.IsLibraryItem() && v.AnnouncedAt != nil }

// TenantView is the tenant document version read of §5.2.2.3.3.
type TenantView struct {
	ID          uuid.UUID
	Purpose     string
	Name        *string
	MediaType   string
	SizeBytes   int64
	ContentHash string
	IngestState IngestState
	Deleted     bool
	ReceivedAt  time.Time
	ScanState   ScanState
}

// Upload is one file of an upload-URL request, or of a recording.
type Upload struct {
	ClientFileID string
	Name         string
	SizeBytes    int64
	MediaType    string
	SHA256       string
}

type Slot struct {
	ClientFileID  string
	UploadID      uuid.UUID
	URL           string
	Headers       map[string]string
	ExpiresAt     time.Time
	DuplicateOfID *uuid.UUID
}

// Recording is one item of a recording request (§7.2.2).
type Recording struct {
	UploadID uuid.UUID
	// Purpose is the tenant_purpose of a tenant-level recording; empty for a Tender's.
	Purpose            string
	Archive            bool
	Upload             Upload
	Role               *string
	ReplacesDocumentID *uuid.UUID
	PackageID          *uuid.UUID
	VendorID           *uuid.UUID
	PartnerID          *uuid.UUID
}

type ListView string

const (
	ViewCurrent     ListView = "current"
	ViewDeleted     ListView = "deleted"
	ViewQuarantined ListView = "quarantined"
)
