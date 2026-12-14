package procurement

import (
	"time"

	"github.com/google/uuid"
)

const (
	// KindProposedIssue and KindClosingPackage are the kinds of item on the Procurement work list (§7.5.6).
	KindProposedIssue  = "proposed_issue"
	KindClosingPackage = "closing_package"
)

// WorkItem is a proposed vendor issue or a closing Package (§7.5.6). The fields of the other kind stay zero.
type WorkItem struct {
	Kind        string
	TenderID    uuid.UUID
	TenderTitle string
	Restricted  bool
	PackageID   uuid.UUID
	PackageName string
	Round       int
	// OfferDueAt is the Package's offer due date; a drafting Package may have none.
	OfferDueAt *time.Time
	// Flagged is set when the offer due date is inside the flag window.
	Flagged bool

	// A proposed issue names the client document.
	DocumentVersionID uuid.UUID
	DocumentName      string
	ReceivedAt        time.Time
	PackageState      PackageState

	// A closing Package counts its outstanding invitations.
	Outstanding int
}

// Cursor is the keyset position after an item. A proposed issue is keyed by (At = received time, DocumentID,
// PackageID), a closing Package by (At = offer due date, PackageID).
type Cursor struct {
	Kind       string
	At         time.Time
	DocumentID uuid.UUID
	PackageID  uuid.UUID
}

// Valid reports whether the cursor carries the keys of its kind.
func (c Cursor) Valid() bool {
	if c.At.IsZero() || c.PackageID == uuid.Nil {
		return false
	}
	switch c.Kind {
	case KindProposedIssue:
		return c.DocumentID != uuid.Nil
	case KindClosingPackage:
		return c.DocumentID == uuid.Nil
	}
	return false
}

// CursorOf is the position after the item.
func (w WorkItem) CursorOf() Cursor {
	if w.Kind == KindClosingPackage {
		return Cursor{Kind: w.Kind, At: *w.OfferDueAt, PackageID: w.PackageID}
	}
	return Cursor{Kind: w.Kind, At: w.ReceivedAt, DocumentID: w.DocumentVersionID, PackageID: w.PackageID}
}

// WorkQuery selects a page of the Procurement work list.
type WorkQuery struct {
	Issues, Closing bool
	// Horizon is how far ahead a closing Package counts; zero takes the configured default.
	Horizon time.Duration
	After   *Cursor
	Limit   int
}
