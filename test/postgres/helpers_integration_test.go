//go:build integration

package postgres_test

import (
	"context"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/migrate"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/db/migrations"
)

const migrationCount = 1

func downRunner(dsn string) (func(context.Context) error, error) {
	r := &migrate.Runner{FS: migrations.FS, DSN: dsn}
	return func(ctx context.Context) error { return r.Down(ctx, migrationCount) }, nil
}
