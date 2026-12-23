package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
)

func TestRunRefusesMissingConfiguration(t *testing.T) {
	var stderr bytes.Buffer
	code := run(config.MapSource(map[string]string{}), &stderr, make(chan struct{}))
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr.String(), "DATABASE_URL_FILE")
}

func TestBuildFailsWhenTheDatabaseIsUnreachable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	require.NoError(t, os.WriteFile(path, []byte("postgres://nobody@127.0.0.1:1/none?connect_timeout=1"), 0o600))
	cfg := &config.Config{
		Process:  config.Process{AppEnv: "dev", ServiceName: "tender-service", ObservabilityDomain: "tender_management"},
		Database: config.Database{URLFile: config.SecretFile(path), MaxConns: 2},
	}
	_, err := build(context.Background(), cfg, config.MapSource(nil), nopLog{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "app pool")
}

type keyProbe struct{ err error }

func (p keyProbe) Probe(context.Context) error { return p.err }

func TestReadinessReportsTheCacheSealingAndKeyAccess(t *testing.T) {
	ok := func(context.Context) error { return nil }
	info := readinessInfo(ok, ok, keyProbe{err: assert.AnError})

	got := map[string]error{}
	for _, d := range info {
		got[d.Name] = d.Ping.Ping(context.Background())
	}
	assert.Equal(t, map[string]error{"cache": nil, "sealing": nil, "encryption": assert.AnError}, got)
}

type nopLog struct{}

func (nopLog) Debug(string, map[string]any) {}
func (nopLog) Info(string, map[string]any)  {}
func (nopLog) Warn(string, map[string]any)  {}
func (nopLog) Error(string, map[string]any) {}
