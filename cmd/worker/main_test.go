package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
)

func TestRunRefusesMissingConfiguration(t *testing.T) {
	var stderr bytes.Buffer
	assert.Equal(t, 1, run(config.MapSource(map[string]string{}), &stderr, make(chan struct{})))
	assert.Contains(t, stderr.String(), "LOOP_DATABASE_URL_FILE")
}

func TestPoolSpecsFollowTheRoles(t *testing.T) {
	cfg := &config.Config{Database: config.Database{LoopMaxConns: 6, InboxMaxConns: 8, SystemMaxConns: 4}}
	roles := map[string]string{}
	scoped := map[string]bool{}
	for _, s := range poolSpecs(cfg) {
		roles[s.Name] = s.Role
		scoped[s.Name] = s.TenantScoped
	}
	assert.Equal(t, map[string]string{"loop": postgres.RoleLoop, "inbox": postgres.RoleLoop, "system": postgres.RoleSystem, "relay": postgres.RoleRelay}, roles)
	assert.Equal(t, map[string]bool{"loop": true, "inbox": true, "system": false, "relay": false}, scoped)
}

func TestBuildFailsWhenTheDatabaseIsUnreachable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	require.NoError(t, os.WriteFile(path, []byte("postgres://nobody@127.0.0.1:1/none?connect_timeout=1"), 0o600))
	cfg := &config.Config{
		Process:  config.Process{AppEnv: "dev", ServiceName: "tender-service", ObservabilityDomain: "tender_management"},
		Database: config.Database{LoopURLFile: config.SecretFile(path), LoopMaxConns: 1},
	}
	_, err := build(context.Background(), cfg, nopLog{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "loop pool")
}

type nopLog struct{}

func (nopLog) Debug(string, map[string]any) {}
func (nopLog) Info(string, map[string]any)  {}
func (nopLog) Warn(string, map[string]any)  {}
func (nopLog) Error(string, map[string]any) {}
