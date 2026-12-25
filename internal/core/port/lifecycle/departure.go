package lifecycle

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

// DepartureStore holds the departure record (§3.9, §19.6). The membership consumer calls it in the inbox transaction, the
// routes under the application role and the departure job under the retention purge role. A tenant with no record answers
// lifecycle.ErrNotFound.
type DepartureStore interface {
	Departure(ctx context.Context, tenantID uuid.UUID) (lifecycle.Departure, error)
	// LockDeparture reads the row and keeps it locked until the caller's transaction ends, so a move or a run of another
	// transaction waits for it.
	LockDeparture(ctx context.Context, tenantID uuid.UUID) (lifecycle.Departure, error)
	// DepartureByExport finds the record by its export id, for the public download that carries no tenant.
	DepartureByExport(ctx context.Context, exportID uuid.UUID) (lifecycle.Departure, error)
	// InsertDeparture adds the first row of a tenant; an existing row stays as it is.
	InsertDeparture(ctx context.Context, tenantID uuid.UUID, state string, move DepartureTimes) error
	// MoveDeparture moves the row from a state to another and sets the given times; false when the row was not in from.
	MoveDeparture(ctx context.Context, tenantID uuid.UUID, from, to string, move DepartureTimes) (bool, error)
	// NoteStateChange records the time of a TenantStateChanged that moved nothing.
	NoteStateChange(ctx context.Context, tenantID uuid.UUID, changedAt time.Time) error
	// SetContact stores the owner's address ciphertext when none is stored; false when one is.
	SetContact(ctx context.Context, tenantID uuid.UUID, protected string) (bool, error)
	// StartExport names the export of a window that has none; false when it has one or is no longer open.
	StartExport(ctx context.Context, tenantID, exportID uuid.UUID) (bool, error)
	// MarkExportReady moves an open window with that export to export_ready; false when it is no longer that.
	MarkExportReady(ctx context.Context, tenantID, exportID uuid.UUID, readyAt time.Time, parts []lifecycle.ExportPart, manifestSHA256 string) (bool, error)
	// SetExportToken replaces the stored token hash of a ready export, with the token's ciphertext when the request that minted
	// it can be replayed (empty for none).
	SetExportToken(ctx context.Context, tenantID, exportID uuid.UUID, sha256, protected string) (bool, error)
	// ClearExport forgets the export of a closed window.
	ClearExport(ctx context.Context, tenantID uuid.UUID) (bool, error)
	// WithWork lists the departures a run has work for: destructions first, each group by its last attempt, never attempted
	// first.
	WithWork(ctx context.Context, limit int) ([]lifecycle.Departure, error)
	// NoteAttempt records the time a run began on the departure, which orders the next run's work.
	NoteAttempt(ctx context.Context, tenantID uuid.UUID, at time.Time) error
	// SetDestructionStep records a completed step; false when the row is not destroying at the step before it.
	SetDestructionStep(ctx context.Context, tenantID uuid.UUID, step int) (bool, error)
	// MarkDestroyed sets the row destroyed after step 7.
	MarkDestroyed(ctx context.Context, tenantID uuid.UUID, at time.Time) (bool, error)
	// WorkAges reports the age of the oldest departure with work, by step (export, destruction or cleanup).
	WorkAges(ctx context.Context) (map[string]time.Duration, error)
}

// DepartureTimes are the times a move sets; a nil time leaves its column as it is.
type DepartureTimes struct {
	ChangedAt            *time.Time
	WindowOpenedAt       *time.Time
	DestructionStartedAt *time.Time
	// PurgedEventID is the envelope id of the TenantMembershipsPurged that starts the destruction (§19.6 step 1).
	PurgedEventID *uuid.UUID
}

// DestructionStore holds the destruction register and the tenant's deletions (§19.6 destruction, §20.4). The job calls it
// under the retention purge role and the reconciler reads the register under the system role.
type DestructionStore interface {
	// KeyDestruction reads a register row; found is false when the key has none.
	KeyDestruction(ctx context.Context, tenantID uuid.UUID, keyName string) (row lifecycle.KeyDestruction, found bool, err error)
	// InsertKeyDestruction adds the row; false when the key already has one.
	InsertKeyDestruction(ctx context.Context, row lifecycle.KeyDestruction) (bool, error)
	// SetKeyDestructionAudit sets the envelope id of the event the row's registration enqueued.
	SetKeyDestructionAudit(ctx context.Context, id, auditEventID uuid.UUID) error
	// TenantKeyDestructions reads both register rows of a departing tenant, the erasure key first.
	TenantKeyDestructions(ctx context.Context, tenantID uuid.UUID) ([]lifecycle.KeyDestruction, error)
	// RecordKeyAttempt records one attempt on a row and sets destroyed_at once the key is confirmed absent.
	RecordKeyAttempt(ctx context.Context, id uuid.UUID, at time.Time, result, errClass string) error
	// SetKeyDestroyedEvent names the TenderTenantKeyDestroyed envelope on the row; false when it already has one.
	SetKeyDestroyedEvent(ctx context.Context, id, eventID uuid.UUID) (bool, error)
	// KeyDestructions lists register rows in id order after a cursor.
	KeyDestructions(ctx context.Context, after uuid.UUID, limit int) ([]lifecycle.KeyDestruction, error)
	// LastOutboxEvent is the envelope id of the newest outbox row of the type for the tenant, read in the transaction that
	// enqueued it.
	LastOutboxEvent(ctx context.Context, tenantID uuid.UUID, eventType string) (uuid.UUID, error)
	// TendersWithoutPurgeEvent lists up to limit Tenders of the tenant that have no TenderPurged event in the outbox.
	TendersWithoutPurgeEvent(ctx context.Context, tenantID uuid.UUID, limit int) ([]uuid.UUID, error)
	// UnpublishedPurgeEvents counts the tenant's TenderPurged events the relay has not published.
	UnpublishedPurgeEvents(ctx context.Context, tenantID uuid.UUID) (int, error)
	// TenderIDs lists the tenant's Tenders in id order after a cursor.
	TenderIDs(ctx context.Context, tenantID, after uuid.UUID, limit int) ([]uuid.UUID, error)
	// PurgeTender deletes a Tender's rows, children first, in the caller's transaction; false when it is gone.
	PurgeTender(ctx context.Context, tenantID, tenderID uuid.UUID) (counts map[string]int64, found bool, err error)
	// PurgeTenantRows deletes every row the tenant still holds, in the caller's transaction, and keeps tenant_departure and
	// key_destruction.
	PurgeTenantRows(ctx context.Context, tenantID uuid.UUID) (map[string]int64, error)
}

// OwnerContacts reads the Tenant Owner's contact address (§16.4).
type OwnerContacts interface {
	// OwnerEmail is the address of an active Tenant Owner of the tenant.
	OwnerEmail(ctx context.Context, tenantID uuid.UUID) (string, error)
}

// TenantDeleter asks a peer to delete everything it holds for a tenant. The call is idempotent, and an absent tenant counts
// as done (§19.6 destruction step 2).
type TenantDeleter interface {
	DeleteTenantData(ctx context.Context, tenantID uuid.UUID) error
}

// KeyDestroyer destroys a departing tenant's erasure and document keys through platform-encryption (§16.16, §19.6, §20.4).
type KeyDestroyer interface {
	// KeyNames answers the key name of each purpose (records, documents) for the tenant.
	KeyNames(tenantID uuid.UUID) map[string]string
	// Destroy deletes the tenant's keys in purpose order, records first, confirming each absent before the next; an absent
	// key counts as deleted. It refuses the whole call and deletes nothing when the rows are not one valid row per purpose.
	// It answers one outcome per row; a key not reached has a zero ConfirmedAt and a nil Err.
	Destroy(ctx context.Context, tenantID uuid.UUID, rows []lifecycle.KeyDestruction) ([]lifecycle.KeyOutcome, error)
	// Reapply deletes again every confirmed key that the key store holds, as after a restore of the key store.
	Reapply(ctx context.Context, rows []lifecycle.KeyDestruction) ([]lifecycle.KeyOutcome, error)
}

// DepartureMetrics exports what the departure jobs observe (§13.4).
type DepartureMetrics interface {
	// DepartureStepAge sets the age of the oldest departure with work in a step.
	DepartureStepAge(step string, age time.Duration)
	// DestroyedKeyFound counts a destroyed erasure key the reconciler found present.
	DestroyedKeyFound()
}

// ExportChainHead is the head of one evidence chain.
type ExportChainHead struct {
	ChainKey uuid.UUID
	LastSeq  int64
	LastHash string
}

// ExportEntry is one evidence entry with its entry-text row, when it has one. TextProtected is the ciphertext.
type ExportEntry struct {
	ID             uuid.UUID
	OccurredAt     time.Time
	Seq            int64
	EntryType      string
	ActorKind      string
	ActorSubjectID uuid.UUID
	ActorSubAtTime *string
	TraceID        *string
	Payload        []byte
	CausedByEntry  *uuid.UUID
	PrevHash       string
	Hash           string
	TextProtected  *string
	TextSHA256     *string
	TextAuthor     *uuid.UUID
	TextErasedAt   *time.Time
}

// ExportCheck is one integrity check or tenant checkpoint with its anchor.
type ExportCheck struct {
	ID          uuid.UUID
	Kind        string
	ChainKey    *uuid.UUID
	StartedAt   time.Time
	FinishedAt  time.Time
	Result      *string
	FirstBadSeq *int64
	HeadsHash   *string
	ChainCount  *int32
	AnchorRef   *string
	AnchorToken []byte
}

// ExportRow is one row of a record table as JSON, with its protected column's ciphertext when the table has one.
type ExportRow struct {
	ID        uuid.UUID
	Body      []byte
	Protected string
}

// ExportDocument is a document version or Deliverable file version. KeyRowID is the row its data key is wrapped for.
type ExportDocument struct {
	// ScanState is the file's scan state; only a clean file's bytes are exported.
	ScanState       string
	ID              uuid.UUID
	TenderID        *uuid.UUID
	ObjectKey       string
	ObjectVersionID string
	WrappedDataKey  string
	KeyRowID        uuid.UUID
	SizeBytes       int64
	// ContentHash is the hex SHA-256 of the plain bytes, kept by the row (LLD §7.2.19).
	ContentHash string
}

// ExportSealed is a sealed artifact or Submission record of the artifact bucket.
type ExportSealed struct {
	ID        uuid.UUID
	ObjectKey string
	// SealedHash is the SHA-256 of the plain bytes, kept by the row (LLD §7.2.19).
	SealedHash string
	// FileState is the scan state of a file the sealed copy carries that is not clean, empty otherwise.
	FileState string
}

// ExportReader reads the tenant's data for its export in keyset pages, under the retention purge role (§19.6 export).
type ExportReader interface {
	ChainHeads(ctx context.Context, tenantID uuid.UUID) ([]ExportChainHead, error)
	EvidencePage(ctx context.Context, tenantID, chainKey uuid.UUID, afterSeq int64, limit int) ([]ExportEntry, error)
	ChecksPage(ctx context.Context, tenantID, after uuid.UUID, limit int) ([]ExportCheck, error)
	// RowsPage reads one table of lifecycle.ExportTables.
	RowsPage(ctx context.Context, table string, tenantID, after uuid.UUID, limit int) ([]ExportRow, error)
	DocumentsPage(ctx context.Context, tenantID, after uuid.UUID, limit int) ([]ExportDocument, error)
	// FilesPage reads the Deliverable file versions.
	FilesPage(ctx context.Context, tenantID, after uuid.UUID, limit int) ([]ExportDocument, error)
	// SealedPage reads the sealed artifacts (kind lifecycle.SealedArtifact) or Submission records (lifecycle.SealedSubmission).
	SealedPage(ctx context.Context, kind string, tenantID, after uuid.UUID, limit int) ([]ExportSealed, error)
}

// RegisterRow is one row of the destruction register read, without its key name, reason or attempts (§5.2.1.12.8).
type RegisterRow struct {
	ID          uuid.UUID
	TenantID    uuid.UUID
	Purpose     string
	ApprovedAt  time.Time
	DestroyedAt *time.Time
}

// KeyDestructionRegister reads the destruction register across tenants under the application role (§5.2.1.12.8).
type KeyDestructionRegister interface {
	// SnapshotTime is the database's start time of the current transaction.
	SnapshotTime(ctx context.Context) (time.Time, error)
	// RegisterPage is the rows approved or destroyed after changedAfter, ordered by id, after the id when given.
	RegisterPage(ctx context.Context, changedAfter time.Time, after *uuid.UUID, limit int) ([]RegisterRow, error)
}
