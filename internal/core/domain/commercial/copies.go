package commercial

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// Company Records event types of the copy (§6.3.3).
const (
	EventClientChanged         = "CompanyClientChanged"
	EventVendorChanged         = "CompanyVendorChanged"
	EventLibraryItemVersioned  = "CompanyLibraryItemVersioned"
	OperationCompanyCopyResync = "company_copy_resync"
)

// ClientCopy is one client as the Company Records Service published it.
type ClientCopy struct {
	ID             uuid.UUID
	Name           string
	Kind           string
	Sector         *string
	Region         *string
	PackagingRules []byte
	ArchivedAt     *time.Time
	RecordVersion  int64
}

// VendorCopy is one vendor as the Company Records Service published it.
type VendorCopy struct {
	ID                          uuid.UUID
	Name                        string
	ClientApprovals             map[string]string
	PrequalifiedUntil           *time.Time
	PrequalificationDocumentIDs []uuid.UUID
	ArchivedAt                  *time.Time
	RecordVersion               int64
}

// LibraryVersionCopy is one library item version, which never changes once published.
type LibraryVersionCopy struct {
	ID                 uuid.UUID
	ItemID             uuid.UUID
	VersionNo          int
	Kind               string
	ClientID           *uuid.UUID
	ValidUntil         *time.Time
	ReviewBy           *time.Time
	DocumentVersionIDs []uuid.UUID
	Retired            bool
}

// CopyRecord is one Company Records record: exactly one of its three fields is set.
type CopyRecord struct {
	Client  *ClientCopy
	Vendor  *VendorCopy
	Library *LibraryVersionCopy
}

// DocumentVersionIDs are the tenant-level document versions the record names, which the copy marks cited.
func (r CopyRecord) DocumentVersionIDs() []uuid.UUID {
	switch {
	case r.Vendor != nil:
		return r.Vendor.PrequalificationDocumentIDs
	case r.Library != nil:
		return r.Library.DocumentVersionIDs
	}
	return nil
}

// ErrUnknownCopyType marks a record type the copy does not hold.
var ErrUnknownCopyType = errors.New("commercial: unknown company record type")

// ParseCopyRecord reads one Company Records payload of the given event type, as an event or a records-read item carries
// it, and returns the restore epoch it was written at (contract §3).
func ParseCopyRecord(eventType string, data []byte) (int, CopyRecord, error) {
	var p copyPayload
	switch eventType {
	case EventClientChanged, EventVendorChanged, EventLibraryItemVersioned:
	default:
		return 0, CopyRecord{}, fmt.Errorf("%w: %s", ErrUnknownCopyType, eventType)
	}
	if err := json.Unmarshal(data, &p); err != nil {
		return 0, CopyRecord{}, err
	}
	if p.RestoreEpoch < 1 {
		return 0, CopyRecord{}, errors.New("commercial: restore_epoch below 1")
	}
	var r CopyRecord
	var err error
	switch eventType {
	case EventClientChanged:
		if p.ClientID == nil {
			return 0, CopyRecord{}, errors.New("commercial: client_id missing")
		}
		r.Client = &ClientCopy{ID: *p.ClientID, Name: p.Name, Kind: p.Kind, Sector: p.Sector, Region: p.Region,
			ArchivedAt: p.ArchivedAt, RecordVersion: p.RecordVersion}
		if len(p.PackagingRules) > 0 && string(p.PackagingRules) != "null" {
			r.Client.PackagingRules = p.PackagingRules
		}
	case EventVendorChanged:
		v := &VendorCopy{ID: p.VendorID, Name: p.Name, ClientApprovals: p.ClientApprovals, ArchivedAt: p.ArchivedAt,
			PrequalificationDocumentIDs: p.PrequalificationDocumentIDs, RecordVersion: p.RecordVersion}
		v.PrequalifiedUntil, err = parseDate(p.PrequalifiedUntil)
		r.Vendor = v
	case EventLibraryItemVersioned:
		l := &LibraryVersionCopy{ID: p.VersionID, ItemID: p.ItemID, VersionNo: p.VersionNo, Kind: p.Kind, ClientID: p.ClientID,
			DocumentVersionIDs: p.DocumentVersionIDs, Retired: p.Retired}
		if l.ValidUntil, err = parseDate(p.ValidUntil); err == nil {
			l.ReviewBy, err = parseDate(p.ReviewBy)
		}
		r.Library = l
	}
	return p.RestoreEpoch, r, err
}

// copyPayload holds the fields of the three payloads (contract §3.2 to §3.4).
type copyPayload struct {
	ClientID                    *uuid.UUID        `json:"client_id"`
	VendorID                    uuid.UUID         `json:"vendor_id"`
	ItemID                      uuid.UUID         `json:"item_id"`
	VersionID                   uuid.UUID         `json:"version_id"`
	VersionNo                   int               `json:"version_no"`
	RecordVersion               int64             `json:"record_version"`
	RestoreEpoch                int               `json:"restore_epoch"`
	Name                        string            `json:"name"`
	Kind                        string            `json:"kind"`
	Sector                      *string           `json:"sector"`
	Region                      *string           `json:"region"`
	PackagingRules              json.RawMessage   `json:"packaging_rules"`
	ArchivedAt                  *time.Time        `json:"archived_at"`
	ClientApprovals             map[string]string `json:"client_approvals"`
	PrequalifiedUntil           *string           `json:"prequalified_until"`
	PrequalificationDocumentIDs []uuid.UUID       `json:"prequalification_document_ids"`
	ValidUntil                  *string           `json:"valid_until"`
	ReviewBy                    *string           `json:"review_by"`
	DocumentVersionIDs          []uuid.UUID       `json:"document_version_ids"`
	Retired                     bool              `json:"retired"`
}

func parseDate(s *string) (*time.Time, error) {
	if s == nil {
		return nil, nil
	}
	t, err := time.Parse(time.DateOnly, *s)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// CopyState is the tenant's copy state row: the epoch the copy is complete for and the highest epoch an event announced.
type CopyState struct {
	RestoreEpoch int
	WantedEpoch  int
}

// EpochStep is what one event does to the copy state before its record is written.
type EpochStep int

const (
	// EpochIgnore drops the event: its epoch is below the one the copy waits for.
	EpochIgnore EpochStep = iota
	// EpochFirst sets both epochs of an empty copy to the event's.
	EpochFirst
	// EpochCurrent writes the record under the epoch the copy waits for.
	EpochCurrent
	// EpochRaise raises the wanted epoch, makes the resynchronisation due and writes the record.
	EpochRaise
)

// Step decides an event of the given epoch against the state (§6.3.3 Handler).
func (s CopyState) Step(epoch int) EpochStep {
	switch {
	case s.RestoreEpoch == 0 && s.WantedEpoch == 0:
		return EpochFirst
	case epoch > s.WantedEpoch:
		return EpochRaise
	case epoch == s.WantedEpoch:
		return EpochCurrent
	}
	return EpochIgnore
}
