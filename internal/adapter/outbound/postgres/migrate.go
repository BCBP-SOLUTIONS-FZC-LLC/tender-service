package postgres

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/inbox"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/outbox"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/migrate"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"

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

// SchemaRange is the schema versions an image supports (§17.2 rule 6).
type SchemaRange struct{ Min, Max uint }

// ErrSchemaOutsideRange marks a database schema the image does not support.
var ErrSchemaOutsideRange = errors.New("database schema version is outside the image's supported versions")

// SchemaGate is the readiness check of the applied schema version against the versions the image declares.
type SchemaGate struct {
	read      func(ctx context.Context) (version uint, dirty bool, err error)
	supported SchemaRange
	log       port.Logger

	mu     sync.Mutex
	logged string
}

const schemaVersionSQL = `SELECT version, dirty FROM schema_version()`

// NewSchemaGate reads the applied version through the schema_version function, which the roles of the pool may call.
func NewSchemaGate(pool *pgcommon.Pool, supported SchemaRange, log port.Logger) *SchemaGate {
	read := func(ctx context.Context) (uint, bool, error) {
		var version int64
		var dirty bool
		err := pool.WithConn(ctx, func(ctx context.Context, conn *pgxpool.Conn) error {
			return conn.QueryRow(ctx, schemaVersionSQL).Scan(&version, &dirty)
		})
		return uint(max(version, 0)), dirty, err //nolint:gosec // a migration version is positive
	}
	return &SchemaGate{read: read, supported: supported, log: log}
}

// Ping fails when the applied version is dirty or outside the supported range, and logs the versions once per state.
func (g *SchemaGate) Ping(ctx context.Context) error {
	version, dirty, err := g.read(ctx)
	if err != nil {
		return fmt.Errorf("read the schema version: %w", err)
	}
	if !dirty && version >= g.supported.Min && version <= g.supported.Max {
		g.mu.Lock()
		g.logged = ""
		g.mu.Unlock()
		return nil
	}
	state := fmt.Sprintf("%d/%t", version, dirty)
	g.mu.Lock()
	first := g.logged != state
	g.logged = state
	g.mu.Unlock()
	if first {
		g.log.Error("database schema is not one this image supports", map[string]any{
			"schema_version": version, "dirty": dirty, "supported_min": g.supported.Min, "supported_max": g.supported.Max,
		})
	}
	return fmt.Errorf("%w: applied %d (dirty %t), supported %d to %d", ErrSchemaOutsideRange, version, dirty, g.supported.Min, g.supported.Max)
}
