package lifecycle

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// Register is the destruction register read of the Company Records Service, which repeats its deletions of departed
// tenants after a restore of its own database (§5.2.1.12.8).
type Register struct {
	tx    port.SnapshotRunner
	store portlc.KeyDestructionRegister
}

func NewRegister(tx port.SnapshotRunner, store portlc.KeyDestructionRegister) *Register {
	return &Register{tx: tx, store: store}
}

// RegisterPage is one page of the register; Next names its last row and is nil on the last page.
type RegisterPage struct {
	AsOf time.Time
	Rows []portlc.RegisterRow
	Next *uuid.UUID
}

// Page reads the rows approved or destroyed after changedAfter, after the cursor row when given.
func (s *Register) Page(ctx context.Context, changedAfter time.Time, after *uuid.UUID, limit int) (RegisterPage, error) {
	var page RegisterPage
	err := s.tx.RunSnapshot(ctx, func(ctx context.Context) error {
		// as_of is the start time of the page's read-only transaction on the database's clock (§5.2.1.12.8).
		var err error
		if page.AsOf, err = s.store.SnapshotTime(ctx); err != nil {
			return err
		}
		rows, err := s.store.RegisterPage(ctx, changedAfter, after, limit+1)
		if err != nil {
			return err
		}
		page.Rows, page.Next = cut(rows, limit, func(r portlc.RegisterRow) uuid.UUID { return r.ID })
		return nil
	})
	return page, err
}
