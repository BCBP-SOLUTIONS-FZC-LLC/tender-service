// Package documents holds the Documents module's domain (LLD §2.7).
package documents

import (
	"errors"
	"regexp"
	"time"

	"github.com/google/uuid"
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

func ObjectKey(tenantID, tenderID, versionID uuid.UUID) string {
	return "tenants/" + tenantID.String() + "/tenders/" + tenderID.String() + "/documents/" + versionID.String()
}

type Version struct {
	ID               uuid.UUID
	TenantID         uuid.UUID
	TenderID         *uuid.UUID
	HandoverID       *uuid.UUID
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
}

func (v Version) Searchable() bool { return v.IngestState == IngestIndexed && v.DeletedAt == nil }

// RoleReindexPending is true while ingestion has not indexed the version's latest role.
func (v Version) RoleReindexPending() bool { return v.RoleReindexedVersion < v.RoleVersion }

func (v Version) AddendumPending() bool {
	return len(v.AddendumReasons) > 0 && v.AddendumMaterial == nil
}

func (v Version) Encrypted() bool { return v.WrappedDataKey != nil }

// KeyRowID is the row the version's data key is wrapped for. A duplicate shares its original's object and key, so its
// key is the original's. A restored duplicate keeps the object built from its own row id and a key wrapped for itself.
func (v Version) KeyRowID() uuid.UUID {
	if v.DuplicateOfID == nil || (v.TenderID != nil && v.ObjectKey == ObjectKey(v.TenantID, *v.TenderID, v.ID)) {
		return v.ID
	}
	return *v.DuplicateOfID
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
	UploadID           uuid.UUID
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
