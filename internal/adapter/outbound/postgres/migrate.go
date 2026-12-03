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

const MigrationLockTimeout = 5 * time.Second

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

func SchemaVersion(ctx context.Context, dsn string, migrations fs.FS) (uint, bool, error) {
	r := &migrate.Runner{FS: migrations, DSN: dsn}
	return r.Version(ctx)
}
