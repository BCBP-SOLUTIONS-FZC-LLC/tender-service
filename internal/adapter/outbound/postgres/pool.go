// Package postgres opens the service's database pools through the platform
// database library and holds each module's repositories (LLD §17.1.2).
package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	pgdomain "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// Database roles of LLD §3.2 and §12.13.
const (
	RoleApp    = "tender_app"
	RoleLoop   = "tender_loop"
	RoleSystem = "tender_system"
	RolePurge  = "tender_purge"
	// RoleRelay is the outbox relay's login. It bypasses row-level security
	// and holds the platform's outbox grants (TS-Q5).
	RoleRelay = "tender_relay"
)

// PoolSpec describes one pool of a workload (§17.6).
type PoolSpec struct {
	// Name is the pool label on the library's metrics.
	Name string
	// URLFile holds the connection URL as a mounted secret.
	URLFile  config.SecretFile
	MaxConns int32
	// Role is the login the pool must connect as.
	Role string
	// Tenant scoped pools set app.tenant_id and the other identity settings
	// in every transaction from the context (§17.1.2 rule 2).
	TenantScoped bool
	// StatementTimeout overrides the configured statement timeout when set.
	StatementTimeout time.Duration
}

// Open opens the pool of spec through the platform library and refuses it
// when its connected role is not the one it expects (§17.2 rule 3).
func Open(ctx context.Context, spec PoolSpec, db config.Database, log port.Logger) (*pgcommon.Pool, error) {
	dsn, err := spec.URLFile.Read()
	if err != nil {
		return nil, fmt.Errorf("%s pool: %w", spec.Name, err)
	}
	pool, err := pgcommon.NewPool(ctx, poolConfig(spec, db, dsn, log))
	if err != nil {
		return nil, fmt.Errorf("%s pool: %w", spec.Name, err)
	}
	if err := CheckRole(ctx, roleReader(pool), spec); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

func poolConfig(spec PoolSpec, db config.Database, dsn string, log port.Logger) pgcommon.Config {
	timeout := db.StatementTimeout
	if spec.StatementTimeout > 0 {
		timeout = spec.StatementTimeout
	}
	cfg := pgcommon.Config{
		DSN:              dsn,
		PoolName:         spec.Name,
		MaxConns:         spec.MaxConns,
		MinConns:         0,
		StatementTimeout: timeout,
		LockTimeout:      db.LockTimeout,
		PGBouncerMode:    db.PGBouncerMode,
		Logger:           NewLogger(log),
	}
	if spec.TenantScoped {
		cfg.GUCProvider = pgcommon.GUCSetFromContext
	}
	return cfg
}

// RoleInfo is the connected role and whether it bypasses row-level security.
type RoleInfo struct {
	Name        string
	BypassesRLS bool
}

// RoleReader reads the role of a pool's connection.
type RoleReader func(ctx context.Context) (RoleInfo, error)

const roleSQL = `SELECT current_user, rolsuper OR rolbypassrls FROM pg_roles WHERE rolname = current_user`

func roleReader(pool *pgcommon.Pool) RoleReader {
	return func(ctx context.Context) (RoleInfo, error) {
		var info RoleInfo
		err := pool.WithConn(ctx, func(ctx context.Context, conn *pgxpool.Conn) error {
			return conn.QueryRow(ctx, roleSQL).Scan(&info.Name, &info.BypassesRLS)
		})
		return info, err
	}
}

// ErrWrongRole is returned when a pool connects as a role it does not expect.
var ErrWrongRole = errors.New("pool connected as an unexpected role")

// CheckRole compares the connected role with the role spec expects. A pool
// with a named role must connect as exactly that role, and a tenant-scoped
// pool's role must not bypass row-level security. A pool without a named
// role must bypass it.
func CheckRole(ctx context.Context, read RoleReader, spec PoolSpec) error {
	info, err := read(ctx)
	if err != nil {
		return fmt.Errorf("%s pool: read the connected role: %w", spec.Name, err)
	}
	switch {
	case info.Name != spec.Role:
		return fmt.Errorf("%w: %s pool connected as %s, expected %s", ErrWrongRole, spec.Name, info.Name, spec.Role)
	case spec.Role == RoleRelay && !info.BypassesRLS:
		return fmt.Errorf("%w: %s pool role %s does not bypass row-level security", ErrWrongRole, spec.Name, info.Name)
	case spec.TenantScoped && info.BypassesRLS:
		return fmt.Errorf("%w: %s pool role %s bypasses row-level security", ErrWrongRole, spec.Name, info.Name)
	}
	return nil
}

type logAdapter struct{ log port.Logger }

// NewLogger adapts the service logger to the database library's logger.
func NewLogger(log port.Logger) pgdomain.Logger { return logAdapter{log: log} }

func (a logAdapter) Debug(msg string, f ...pgdomain.Field) { a.log.Debug(msg, fields(f)) }
func (a logAdapter) Info(msg string, f ...pgdomain.Field)  { a.log.Info(msg, fields(f)) }
func (a logAdapter) Warn(msg string, f ...pgdomain.Field)  { a.log.Warn(msg, fields(f)) }
func (a logAdapter) Error(msg string, f ...pgdomain.Field) { a.log.Error(msg, fields(f)) }

func fields(f []pgdomain.Field) map[string]any {
	if len(f) == 0 {
		return nil
	}
	m := make(map[string]any, len(f))
	for _, x := range f {
		m[x.Key] = x.Value
	}
	return m
}
