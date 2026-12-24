package lifecycle

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

// HandoverCursor is the last row of a page of the held or expired list: its receipt or decision time, and its id.
type HandoverCursor struct {
	At time.Time
	ID uuid.UUID
}

// NewTenderLink is the decision that filed a handover: the Tender and, for a person's decision, the person.
type NewTenderLink struct {
	TenderID uuid.UUID
	By       uuid.UUID
}

// HandoverStore holds the handovers and their file links (LLD §3.3).
type HandoverStore interface {
	MailLinks
	ByMessageRef(ctx context.Context, tenantID uuid.UUID, messageRef string) (lifecycle.Handover, error)
	GetHandover(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Handover, error)
	LockHandover(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Handover, error)
	// InsertHandover records a handover whose hold time runs holdDays from the database's now. A recorded message reference
	// inserts nothing and reports false.
	InsertHandover(ctx context.Context, h lifecycle.Handover, holdDays int) (lifecycle.Handover, bool, error)
	// HoldDays is the tenant's handover_hold_days, 14 without a settings row.
	HoldDays(ctx context.Context, tenantID uuid.UUID) (int, error)
	InsertLink(ctx context.Context, tenantID uuid.UUID, l lifecycle.FileLink) error
	Links(ctx context.Context, tenantID uuid.UUID, handoverIDs []uuid.UUID) (map[uuid.UUID][]lifecycle.FileLink, error)
	LinkForUpdate(ctx context.Context, tenantID, handoverID uuid.UUID, linkNo int) (lifecycle.FileLink, error)
	MoveLink(ctx context.Context, tenantID, handoverID uuid.UUID, linkNo int, to lifecycle.LinkState, by uuid.UUID) (lifecycle.FileLink, error)

	// ThreadMatches are the live Tenders with a filed handover whose Message-ID is one of refs.
	ThreadMatches(ctx context.Context, tenantID uuid.UUID, refs []string) ([]lifecycle.MatchCandidate, error)
	// ReferenceCandidates are the live Tenders with a client reference.
	ReferenceCandidates(ctx context.Context, tenantID uuid.UUID) ([]lifecycle.ReferenceCandidate, error)

	Held(ctx context.Context, tenantID uuid.UUID, after *HandoverCursor, limit int) ([]lifecycle.Handover, error)
	// Reopenable are the handovers closed by expiry whose text is not cleared.
	Reopenable(ctx context.Context, tenantID uuid.UUID, after *HandoverCursor, limit int) ([]lifecycle.Handover, error)

	Attach(ctx context.Context, tenantID, id uuid.UUID, to NewTenderLink) (lifecycle.Handover, error)
	RecordNewTender(ctx context.Context, tenantID, id uuid.UUID, to NewTenderLink) (lifecycle.Handover, error)
	Reject(ctx context.Context, tenantID, id, by uuid.UUID) (lifecycle.Handover, error)
	// Expire rejects a held handover whose hold time has passed; any other answers ErrNotFound.
	Expire(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Handover, error)
	// Reopen holds an expired handover again and restores its expired versions in one statement. It reports how many it
	// restored; a refusal of the handover or document trigger answers ErrReopenRefused.
	Reopen(ctx context.Context, tenantID, id uuid.UUID, holdDays int) (restored int, err error)
	// Protected replaces the encrypted content.
	Protected(ctx context.Context, tenantID, id uuid.UUID, ciphertext string) error
}

// MailLinks reads the handovers of a Tender that have file links, oldest first (LLD §7.2.23 step 10).
type MailLinks interface {
	TenderMailLinks(ctx context.Context, tenantID, tenderID uuid.UUID) ([]lifecycle.MailLinkCount, error)
}

// HandoverTextPurger clears the text of decided handovers in the document purge job (LLD §7.2.9 step 7).
type HandoverTextPurger interface {
	ReadyToClear(ctx context.Context, limit int) ([]lifecycle.Handover, error)
	ClearText(ctx context.Context, id uuid.UUID) error
}

// HandoverClaimer claims the held handovers past their hold time, across tenants (LLD §7.1.19).
type HandoverClaimer interface {
	ClaimExpired(ctx context.Context, limit int) ([]lifecycle.Handover, error)
}

// HandoverExpiry closes held handovers past their hold time; the deadline job runs it.
type HandoverExpiry interface {
	ExpireDue(ctx context.Context) (int, error)
}

// ReceivedTender is a Tender a handover records, in the caller's transaction.
type ReceivedTender struct {
	TenantID    uuid.UUID
	Input       lifecycle.NewTender
	ReceivedAt  time.Time
	TraceID     string
	Departments []uuid.UUID
	// By is the person who decided; nil for the system.
	By *uuid.UUID
}

// TenderIntake is how a handover records a Tender and reads what it matches against (LLD §7.1.15, §7.1.17).
type TenderIntake interface {
	// CheckClient answers the client of a new Tender, refusing an unknown or archived one.
	CheckClient(ctx context.Context, tenantID uuid.UUID, clientID *uuid.UUID) (Client, error)
	// RecordReceived inserts the Tender in received with its evidence chain, TenderRecorded and TenderReceived with origin
	// handover, and answers the Tender and the sequence of TenderRecorded.
	RecordReceived(ctx context.Context, r ReceivedTender) (lifecycle.Tender, int64, error)
	// TenderBDDepartments is the Tender/BD system department, empty when the Catalog cannot be read (§6.2.1.38).
	TenderBDDepartments(ctx context.Context, tenantID uuid.UUID) []uuid.UUID
	// Tender reads a Tender without a caller, for the match a handover carries.
	Tender(ctx context.Context, tenantID, tenderID uuid.UUID) (lifecycle.Tender, error)
}
