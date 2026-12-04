//go:build integration

package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/migrate"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/db/migrations"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

const migrationCount = 1

// dbNow reads the database's own clock. A time the database set (now(), a default, a lease) is compared with this
// clock and never with the test host's, which can differ from the container's.
func dbNow(t *testing.T) time.Time {
	t.Helper()
	var now time.Time
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT clock_timestamp()`).Scan(&now))
	return now
}

// assertDBTimeBetween checks that a time the database set from now() during a call lies between the database's clock
// read before the call and read after it, each moved by the offset the code adds.
func assertDBTimeBetween(t *testing.T, before, after time.Time, offset time.Duration, got time.Time, msg string) {
	t.Helper()
	assert.False(t, got.Before(before.Add(offset)), "%s: %v is before %v", msg, got, before.Add(offset))
	assert.False(t, got.After(after.Add(offset)), "%s: %v is after %v", msg, got, after.Add(offset))
}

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
