//go:build integration

package postgres_test

import (
	"context"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/migrate"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/db/migrations"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

const migrationCount = 1

func downRunner(dsn string) (func(context.Context) error, error) {
	r := &migrate.Runner{FS: migrations.FS, DSN: dsn}
	return func(ctx context.Context) error { return r.Down(ctx, migrationCount) }, nil
}

// lockHook runs a function once just before a transaction takes the Tender row lock, which is the point where a
// concurrent writer can slip in between a service's reads and its locked checks (LLD §10.2). locks counts the lock calls.
type lockHook struct {
	portlc.TenderAccess
	before func()
	locks  int
}

func (h *lockHook) Lock(ctx context.Context, tenantID, tenderID uuid.UUID) (lifecycle.Tender, error) {
	h.locks++
	if f := h.before; f != nil {
		h.before = nil
		f()
	}
	return h.TenderAccess.Lock(ctx, tenantID, tenderID)
}
