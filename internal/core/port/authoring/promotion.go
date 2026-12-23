package authoring

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// LibraryPromotionCall is the body of the Company Records Service's library creation route (§7.6.9 step 7). The date
// fields hold a date as `2006-01-02`; exactly one is set.
type LibraryPromotionCall struct {
	Title                  string
	Text                   string
	OwningDepartmentID     uuid.UUID
	ValidUntil             *string
	ReviewBy               *string
	SourceContentVersionID uuid.UUID
	SourceTenderID         uuid.UUID
	RequestedByUserID      uuid.UUID
}

// LibraryItem is the library item version the Company Records Service created, or already held, for a content version.
type LibraryItem struct {
	ItemID    uuid.UUID
	VersionID uuid.UUID
	VersionNo int
}

// The refusals of a library creation, which the repair of a stale promotion reads (§7.4.14 step 8). An error that
// matches neither is no refusal: the call may be repeated.
var (
	// ErrLibraryRefused is an answer that refuses the creation.
	ErrLibraryRefused = errors.New("library creation refused")
	// ErrLibraryUnprocessable is a 422: the same request is refused for good. It matches ErrLibraryRefused too.
	ErrLibraryUnprocessable = fmt.Errorf("%w as unprocessable", ErrLibraryRefused)
)

// LibraryPromoter creates the approved answer. The key derives from the content version id, so one content version
// makes at most one item. The call is not made inside a transaction.
type LibraryPromoter interface {
	Promote(ctx context.Context, tenantID uuid.UUID, key string, call LibraryPromotionCall) (LibraryItem, error)
}

// PromotedItem is the library item version a content version was promoted to, read from the entry that recorded it.
type PromotedItem struct {
	LibraryItem
	PromotedAt time.Time
}

// PromotionStore reads the record of a promotion (§7.6.9 step 8).
type PromotionStore interface {
	// PromotedItem answers authoring.ErrNotFound for a content version with no LibraryPromotionRecorded entry.
	PromotedItem(ctx context.Context, tenantID, tenderID, contentVersionID uuid.UUID) (PromotedItem, error)
}
