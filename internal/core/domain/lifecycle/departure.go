package lifecycle

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/textproto"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

// States of a tenant's departure record (§3.9, §19.6).
const (
	DepartureWindowOpen  = "window_open"
	DepartureExportReady = "export_ready"
	DepartureClosed      = "closed"
	DepartureDestroying  = "destroying"
	DepartureDestroyed   = "destroyed"
)

// Statuses of TenantStateChanged that move a departure (§19.6).
const (
	TenantCancelled = "cancelled"
	TenantActive    = "active"
	TenantTrial     = "trial"
)

// Evidence entry, events and the reason of the destruction register (§6.2.1.19, §6.2.1.20, §6.2.1.28, §19.6).
const (
	EntryTenantDepartureMoved = "TenantDepartureMoved"

	EventTenantExportReady      = "TenderTenantExportReady"
	EventTenantExportDownloaded = "TenderTenantExportDownloaded"
	EventTenantKeyDestroyed     = "TenderTenantKeyDestroyed"

	ReasonTenantDeparture = "tenant_departure"

	ChannelInterface   = "interface"
	ChannelEmailedLink = "emailed_link"
)

// The files of an export beside its parts (§19.6 export step 5).
const (
	ManifestName     = "manifest.json"
	ManifestSealName = "manifest-seal.json"
	// ExportPartSize is the most plain bytes a part holds (§19.6 export step 6).
	ExportPartSize int64 = 5 << 30
)

// DestructionSteps is the number of destruction steps of §19.6.
const DestructionSteps = 8

// Kinds of sealed object the export carries, named by their table, which is also the table of their data key's context.
const (
	SealedArtifact   = "artifact"
	SealedSubmission = "submission_record"
	// DepartureTable is the table of the context an export's data keys and the owner's address are wrapped under; the row id is
	// the export id for a data key and the tenant id for the address.
	DepartureTable = "tenant_departure"
	// DocumentTable is the table of a document version's data key context.
	DocumentTable = "document_version"
)

// ExportTable is a record table the export carries as one JSON line per row. A protected table's `protected` column is
// decrypted into the line (§19.6 export steps 1 and 3).
type ExportTable struct {
	Name      string
	Protected bool
}

// ExportTables are the record tables of the export: the Tenders, decision records with their approvals, counterparty
// responses, award records (the outcome), Submission records, artifacts and document versions.
var ExportTables = []ExportTable{
	{"tender", true}, {"decision_record", true}, {"decision_approval", false}, {"counterparty_response", true},
	{"tender_outcome", false}, {"submission_record", false}, {"artifact", true}, {"document_version", false},
}

func init() {
	evidence.RegisterShape(EntryTenantDepartureMoved, "from_state", "to_state", "cause")
}

// Departure is the departure record of one tenant (§3.9 tenant_departure).
type Departure struct {
	TenantID           uuid.UUID
	State              string
	LastStateChangedAt *time.Time
	WindowOpenedAt     *time.Time
	ExportID           *uuid.UUID
	ExportReadyAt      *time.Time
	ExportParts        []ExportPart
	ExportManifestHash string
	ExportTokenSHA256  string
	DestructionStep    int
	DestructionStarted *time.Time
	// PurgedEventID is the envelope id of the TenantMembershipsPurged that started the destruction, the authorising
	// event of the destruction register rows (§19.6 step 1).
	PurgedEventID *uuid.UUID
	DestroyedAt   *time.Time
	Protected     string
	// ExportLinkProtected is the emailed link's token under the tenant's key, kept only for a replayed link request.
	ExportLinkProtected string
}

// LinkExpiresAt is when the emailed link ends: the window's length after it opened, or after the export was ready when the
// open time is unknown. ok is false when the record has neither time.
func (d Departure) LinkExpiresAt(window time.Duration) (time.Time, bool) {
	opened := d.WindowOpenedAt
	if opened == nil {
		opened = d.ExportReadyAt
	}
	if opened == nil {
		return time.Time{}, false
	}
	return opened.Add(window), true
}

// ExportPart is one downloadable file of an export: a data part, the manifest or its seal. SizeBytes is the plain size.
type ExportPart struct {
	PartName  string `json:"part_name"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
}

// OfferedInInterface is true while the interface lists the export: the window is open or the export ready (§5.2.1.14.1).
func (d Departure) OfferedInInterface() bool {
	return d.State == DepartureWindowOpen || d.State == DepartureExportReady
}

// Part finds a part of the export by name; the parts are the closed set a request's part name is checked against.
func (d Departure) Part(name string) (ExportPart, bool) {
	for _, p := range d.ExportParts {
		if p.PartName == name {
			return p, true
		}
	}
	return ExportPart{}, false
}

var partName = regexp.MustCompile(`^part-[0-9]{4}\.zip$`)

// PartNameOf is the name of the n-th data part, counted from 1.
func PartNameOf(n int) string { return fmt.Sprintf("part-%04d.zip", n) }

// IsExportFile reports whether name is a name the builder gives a file: a data part, the manifest or its seal.
func IsExportFile(name string) bool {
	return name == ManifestName || name == ManifestSealName || partName.MatchString(name)
}

// ExportObjectKey is the key of an export file (§19.6 export step 6).
func ExportObjectKey(tenantID uuid.UUID, name string) string {
	return ExportPrefix(tenantID) + name
}

// ExportPrefix is the prefix every export object of the tenant lies under.
func ExportPrefix(tenantID uuid.UUID) string { return "tenants/" + tenantID.String() + "/export/" }

// TenantPrefix is the prefix of everything the tenant's objects lie under (§19.6 destruction step 5).
func TenantPrefix(tenantID uuid.UUID) string { return "tenants/" + tenantID.String() + "/" }

// StagingPrefix is the prefix of the tenant's uploads that are not yet encrypted (§19.6 destruction step 5).
func StagingPrefix(tenantID uuid.UUID) string { return "staging/" + TenantPrefix(tenantID) }

// NewLinkToken mints the 256-bit token of an emailed link from 32 random bytes and returns it with the SHA-256 the record
// keeps (§19.6 export step 8).
func NewLinkToken(random []byte) (token, sha string, err error) {
	if len(random) != 32 {
		return "", "", errors.New("a link token holds 256 bits")
	}
	token = base64.RawURLEncoding.EncodeToString(random)
	return token, TokenSHA256(token), nil
}

// TokenSHA256 is the lower-case hex SHA-256 of a token as posted.
func TokenSHA256(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// ValidToken reports whether a posted token is 256 bits of base64url.
func ValidToken(token string) bool {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	return err == nil && len(raw) == 32
}

// TokenMatches compares a posted token with the stored hash in constant time. No stored hash matches nothing.
func (d Departure) TokenMatches(token string) bool {
	if d.ExportTokenSHA256 == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(TokenSHA256(token)), []byte(d.ExportTokenSHA256)) == 1
}

// maxServedRanges is the number of ranges past which net/http ignores the header and serves the whole body.
const maxServedRanges = 200

// ServedRange is the first and last byte that a Range header (empty for none) makes a response of size bytes carry, which
// the download event records (§19.6 export step 9). A header that asks for several ranges is covered by one span from the
// first byte served to the last. ok is false when the call serves no byte. The header is read as http.ServeContent reads
// it, which refuses the whole header for one spec it cannot read.
func ServedRange(header string, size int64) (start, end int64, ok bool) {
	if size <= 0 {
		return 0, 0, false
	}
	whole := func() (int64, int64, bool) { return 0, size - 1, true }
	if header == "" {
		return whole()
	}
	specs, found := strings.CutPrefix(header, "bytes=")
	if !found {
		return 0, 0, false
	}
	list := strings.Split(specs, ",")
	if len(list) > maxServedRanges {
		return whole()
	}
	var total int64
	var named, outside bool
	start, end = size, -1
	for _, spec := range list {
		if spec = textproto.TrimString(spec); spec == "" {
			continue
		}
		from, length, valid := byteRange(spec, size)
		if !valid {
			return 0, 0, false
		}
		if length == 0 && spec[0] != '-' {
			outside = true
			continue
		}
		named = true
		if length > 0 {
			total += length
			start, end = min(start, from), max(end, from+length-1)
		}
	}
	if (!named && !outside) || total > size {
		return whole()
	}
	if end < 0 {
		return 0, 0, false
	}
	return start, end, true
}

// byteRange resolves one range spec against a body of size bytes; valid is false for a spec that cannot be read. A spec
// that starts past the body has no length.
func byteRange(spec string, size int64) (from, length int64, valid bool) {
	first, last, found := strings.Cut(spec, "-")
	if !found {
		return 0, 0, false
	}
	first, last = textproto.TrimString(first), textproto.TrimString(last)
	if first == "" {
		n, err := strconv.ParseInt(last, 10, 64)
		if err != nil || n < 0 || last[0] == '-' {
			return 0, 0, false
		}
		n = min(n, size)
		return size - n, n, true
	}
	from, err := strconv.ParseInt(first, 10, 64)
	if err != nil || from < 0 {
		return 0, 0, false
	}
	if from >= size {
		return from, 0, true
	}
	to := size - 1
	if last != "" {
		if to, err = strconv.ParseInt(last, 10, 64); err != nil || to < from {
			return 0, 0, false
		}
	}
	return from, min(to, size-1) - from + 1, true
}

// DepartureMovedFacts is the TenantDepartureMoved entry of the tenant chain: the move and what caused it (§3.9).
func DepartureMovedFacts(from, to, cause string) map[string]any {
	return map[string]any{"from_state": from, "to_state": to, "cause": cause}
}

// Causes of a departure move, the `cause` of TenantDepartureMoved.
const (
	CauseTenantCancelled  = "tenant_cancelled"
	CauseTenantReactivate = "tenant_reactivated"
	CauseMembershipsPurge = "memberships_purged"
	CauseExportBuilt      = "export_built"
	CauseDestroyed        = "destroyed"
)

// ExportReadyEvent is the TenderTenantExportReady payload; it carries no link and no token (§6.2.1.28).
func ExportReadyEvent(exportID uuid.UUID, expiresAt time.Time, parts int) map[string]any {
	return map[string]any{"export_id": exportID, "expires_at": expiresAt.UTC(), "part_count": parts}
}

// ExportDownloadedEvent is the TenderTenantExportDownloaded payload (§6.2.1.20): the part and the bytes the call served.
func ExportDownloadedEvent(exportID uuid.UUID, part, channel string, rangeStart, rangeEnd int64) map[string]any {
	return map[string]any{"export_id": exportID, "part_name": part, "channel": channel, "range_start": rangeStart, "range_end": rangeEnd}
}

// KeyDestruction is a row of the destruction register (§3.9 key_destruction).
type KeyDestruction struct {
	ID       uuid.UUID
	TenantID uuid.UUID
	// Purpose is KeyPurposeRecords for the erasure key or KeyPurposeDocuments for the document key.
	Purpose string
	KeyName string
	Reason  string
	// AuthorizedBy is the envelope id of the TenantMembershipsPurged that authorised the destruction.
	AuthorizedBy uuid.UUID
	ApprovedAt   time.Time
	RecordedAt   time.Time
	DestroyedAt  *time.Time
	AuditEvent   uuid.UUID
	// DestroyedEvent is the envelope id of the TenderTenantKeyDestroyed enqueued once both keys are confirmed absent.
	DestroyedEvent *uuid.UUID
}

// KeyOutcome is one key's result of a destruction or a re-application (§19.6 step 4, §20.4 rule 6). ConfirmedAt is zero
// when the attempt failed or did not reach the key; ErrClass names the failure.
type KeyOutcome struct {
	RowID         uuid.UUID
	FoundPresent  bool
	AlreadyAbsent bool
	ConfirmedAt   time.Time
	ErrClass      string
	Err           error
}

// Reached reports whether the attempt touched the key.
func (o KeyOutcome) Reached() bool { return !o.ConfirmedAt.IsZero() || o.Err != nil }

// Result is the register's last_result for the attempt.
func (o KeyOutcome) Result() string {
	switch {
	case o.Err != nil:
		return KeyResultFailed
	case o.AlreadyAbsent:
		return KeyResultAlreadyAbsent
	}
	return KeyResultConfirmed
}

// The results of a destruction attempt in the register (§3.9 key_destruction).
const (
	KeyResultConfirmed     = "confirmed"
	KeyResultAlreadyAbsent = "already_absent"
	KeyResultFailed        = "failed"
)

// EventTenantKeyDestructionAuthorized precedes either key's destruction, one per register row (§6.2.1.28).
const EventTenantKeyDestructionAuthorized = "TenderTenantKeyDestructionAuthorized"

// KeyDestructionAuthorizedEvent is the TenderTenantKeyDestructionAuthorized payload.
func KeyDestructionAuthorizedEvent(r KeyDestruction) map[string]any {
	return map[string]any{
		"key_destruction_id": r.ID, "key_purpose": r.Purpose, "key_name": r.KeyName, "reason": r.Reason,
		"authorized_by_event_id": r.AuthorizedBy, "approved_at": r.ApprovedAt.UTC(),
	}
}

// KeyDestroyedRowEvent is the TenderTenantKeyDestroyed payload for one confirmed row (§6.2.1.19).
func KeyDestroyedRowEvent(r KeyDestruction, destroyedAt time.Time) map[string]any {
	return map[string]any{
		"key_destruction_id": r.ID, "key_purpose": r.Purpose, "key_name": r.KeyName, "reason": r.Reason,
		"authorized_by_event_id": r.AuthorizedBy, "destroyed_at": destroyedAt.UTC(),
	}
}

// The purposes of a tenant's two keys in the destruction register (§3.9 key_destruction, §16.16 rule 1).
const (
	KeyPurposeRecords   = "records"
	KeyPurposeDocuments = "documents"
)

// NextState is the state a TenantStateChanged moves a departure to, with the cause, and whether it moves at all. A row
// of state "" is a tenant with no record. Statuses other than the three the machine names move nothing (§19.6).
func NextState(current, status string) (to, cause string, moves bool) {
	switch status {
	case TenantCancelled:
		if current == "" || current == DepartureClosed {
			return DepartureWindowOpen, CauseTenantCancelled, true
		}
	case TenantActive, TenantTrial:
		if current == DepartureWindowOpen || current == DepartureExportReady {
			return DepartureClosed, CauseTenantReactivate, true
		}
	}
	return "", "", false
}

// StateAfterPurge is the state TenantMembershipsPurged moves a departure to, and whether it moves. A tenant already
// destroying or destroyed moves nowhere, so a repeated purge event finds the departure finished (§3.9).
func StateAfterPurge(current string) (string, bool) {
	switch current {
	case "", DepartureWindowOpen, DepartureExportReady, DepartureClosed:
		return DepartureDestroying, true
	}
	return "", false
}
