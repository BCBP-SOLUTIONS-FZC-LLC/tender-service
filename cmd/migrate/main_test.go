package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/db/migrations"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
)

func TestRunNeedsTheMigrationCredential(t *testing.T) {
	var stderr bytes.Buffer
	code := run(context.Background(), config.MapSource(map[string]string{"APP_ENV": "dev"}), &stderr, migrations.FS)
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr.String(), "MIGRATION_DATABASE_URL_FILE")
}

func TestRunFailsOnUnreadableSecretAndUnreachableDatabase(t *testing.T) {
	src := config.MapSource(map[string]string{"APP_ENV": "dev", "MIGRATION_DATABASE_URL_FILE": "/nonexistent/secret"})
	assert.Equal(t, 1, run(context.Background(), src, &bytes.Buffer{}, migrations.FS))

	path := filepath.Join(t.TempDir(), "m")
	require.NoError(t, os.WriteFile(path, []byte("postgres://nobody@127.0.0.1:1/none?connect_timeout=1"), 0o600))
	src = config.MapSource(map[string]string{"APP_ENV": "dev", "MIGRATION_DATABASE_URL_FILE": path})
	assert.Equal(t, 1, run(context.Background(), src, &bytes.Buffer{}, migrations.FS))
}
