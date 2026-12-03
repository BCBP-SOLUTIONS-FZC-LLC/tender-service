package postgres

import (
	"context"
	"fmt"
	"io/fs"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/inbox"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/outbox"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/migrate"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// MigrationLockTimeout bounds every lock a migration waits for (§17.4 rule 4).
const MigrationLockTimeout = 5 * time.Second

// Migrate applies the events library's outbox and inbox migrations, then the
// service's own (§3.12), each set with its own tracking table: the library's
// outbox_migrations and inbox_migrations (§17.1.3 rule 10) and the service's
// pgcommon_migrations (§17.1.2 rule 8). The library's tables exist before the
// service's grants run, so the roles' grants cover them. dsn is a direct
// connection, never the pooler.
func Migrate(ctx context.Context, dsn string, migrations fs.FS, log port.Logger) error {
	logger := NewLogger(log)
	if err := outbox.ApplySchema(ctx, &migrate.Runner{DSN: dsn, Logger: logger, LockTimeout: MigrationLockTimeout}); err != nil {
		return fmt.Errorf("outbox migrations: %w", err)
	}
	if err := inbox.ApplySchema(ctx, &migrate.Runner{DSN: dsn, Logger: logger, LockTimeout: MigrationLockTimeout}); err != nil {
		return fmt.Errorf("inbox migrations: %w", err)
	}
	service := &migrate.Runner{FS: migrations, DSN: dsn, Logger: logger, LockTimeout: MigrationLockTimeout}
	if err := service.Up(ctx); err != nil {
		return fmt.Errorf("service migrations: %w", err)
	}
	return nil
}

// SchemaVersion reads the version of the service's migrations and whether it
// is dirty. Readiness compares it with the versions the image supports
// (§17.2 rule 6).
func SchemaVersion(ctx context.Context, dsn string, migrations fs.FS) (uint, bool, error) {
	r := &migrate.Runner{FS: migrations, DSN: dsn}
	return r.Version(ctx)
}
