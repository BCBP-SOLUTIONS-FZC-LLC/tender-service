//go:build integration

// Package postgres_test is the database suite of LLD §18.4 and §18.5: the
// migrations, forced row-level security, the move table, triggers, role
// privileges and the pools' role check, against PostgreSQL 18.
package postgres_test

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/db/migrations"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
)

// Image is the PostgreSQL major version the service runs on (LLD §17.1 rule 4).
const image = "postgres:18-alpine"

const rolePassword = "test-only"

// suite holds the container shared by every test of the package.
var suite struct {
	container *tcpostgres.PostgresContainer
	adminDSN  string
	host      string
	port      string
}

func TestMain(m *testing.M) {
	os.Exit(runMain(m))
}

func runMain(m *testing.M) int {
	ctx := context.Background()
	c, err := tcpostgres.Run(ctx, image,
		tcpostgres.WithDatabase("tender"),
		tcpostgres.WithUsername("postgres"),
		tcpostgres.WithPassword("postgres"),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(90*time.Second)),
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "start postgres: %v\n", err)
		return 1
	}
	defer func() { _ = testcontainers.TerminateContainer(c) }()
	suite.container = c
	suite.adminDSN, err = c.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		fmt.Fprintf(os.Stderr, "dsn: %v\n", err)
		return 1
	}
	u, _ := url.Parse(suite.adminDSN)
	suite.host, suite.port = u.Hostname(), u.Port()

	if err := postgres.Migrate(ctx, suite.adminDSN, migrations.FS, nopLog{}); err != nil {
		fmt.Fprintf(os.Stderr, "migrate: %v\n", err)
		return 1
	}
	if err := setPasswords(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "role passwords: %v\n", err)
		return 1
	}
	return m.Run()
}

// setPasswords lets the tests log in as each service role, and adds a relay
// login that bypasses row-level security, as the platform provisions it.
func setPasswords(ctx context.Context) error {
	conn, err := pgx.Connect(ctx, suite.adminDSN)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(ctx) }()
	for _, r := range []string{postgres.RoleApp, postgres.RoleLoop, postgres.RoleSystem, postgres.RolePurge} {
		if _, err := conn.Exec(ctx, fmt.Sprintf("ALTER ROLE %s PASSWORD '%s'", r, rolePassword)); err != nil {
			return err
		}
	}
	_, err = conn.Exec(ctx, "CREATE ROLE tender_relay LOGIN BYPASSRLS PASSWORD '"+rolePassword+"'")
	return err
}

// roleDSN is a direct connection string for role on database db.
func roleDSN(role, db string) string {
	return fmt.Sprintf("postgres://%s:%s@%s:%s/%s?sslmode=disable", role, rolePassword, suite.host, suite.port, db)
}

// admin opens a superuser connection to the suite database.
func admin(t *testing.T) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), suite.adminDSN)
	if err != nil {
		t.Fatalf("admin connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

type nopLog struct{}

func (nopLog) Debug(string, map[string]any) {}
func (nopLog) Info(string, map[string]any)  {}
func (nopLog) Warn(string, map[string]any)  {}
func (nopLog) Error(string, map[string]any) {}
