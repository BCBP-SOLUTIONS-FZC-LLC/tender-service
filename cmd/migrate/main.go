// Command migrate is the Helm pre-install and pre-upgrade hook Job (LLD
// §17.4): it applies the service's migrations and then the events library's
// outbox and inbox migrations, over the direct connection of the migration
// role read from MIGRATION_DATABASE_URL_FILE.
package main

import (
	"context"
	"io"
	"io/fs"
	"os"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/boot"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/db/migrations"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
)

func main() {
	os.Exit(run(context.Background(), config.OSSource(), os.Stderr, migrations.FS))
}

func run(ctx context.Context, src config.Source, stderr io.Writer, files fs.FS) int {
	cfg, log, ok := boot.Start(config.Migrate, src, stderr)
	if !ok {
		return 1
	}
	dsn, err := cfg.Database.MigrationURLFile.Read()
	if err != nil {
		log.Error("migration failed", map[string]any{"error": err.Error()})
		return 1
	}
	if err := postgres.Migrate(ctx, dsn, files, log); err != nil {
		log.Error("migration failed", map[string]any{"error": err.Error()})
		return 1
	}
	log.Info("migrations applied", nil)
	return 0
}
