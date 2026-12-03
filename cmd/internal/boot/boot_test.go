package boot

import (
	"bytes"
	"errors"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

func TestStartNamesMissingVariables(t *testing.T) {
	var stderr bytes.Buffer
	_, _, ok := Start(config.API, config.MapSource(map[string]string{}), &stderr)
	assert.False(t, ok)
	assert.Contains(t, stderr.String(), "tender-service api")
	assert.Contains(t, stderr.String(), "APP_ENV")
}

func TestStartLoadsAndWarns(t *testing.T) {
	src := config.MapSource(map[string]string{"APP_ENV": "dev", "MIGRATION_DATABASE_URL_FILE": "/m"})
	cfg, log, ok := Start(config.Migrate, src, &bytes.Buffer{})
	require.True(t, ok)
	assert.NotNil(t, log)
	assert.Equal(t, "dev", cfg.Process.AppEnv)
}

func TestStartReportsLoggerFailure(t *testing.T) {
	orig := newLogger
	t.Cleanup(func() { newLogger = orig })
	newLogger = func(string) (port.Logger, error) { return nil, errors.New("no sink") }
	var stderr bytes.Buffer
	src := config.MapSource(map[string]string{"APP_ENV": "dev", "MIGRATION_DATABASE_URL_FILE": "/m"})
	_, _, ok := Start(config.Migrate, src, &stderr)
	assert.False(t, ok)
	assert.Contains(t, stderr.String(), "no sink")
}

func TestGinConfigCarriesIdentity(t *testing.T) {
	cfg := &config.Config{Process: config.Process{
		AppEnv: "staging", ServiceName: "tender-service", ObservabilityDomain: "tender_management",
		OTLPEndpoint: "otel:4317", TraceSampleRatio: 0.1,
	}}
	g := GinConfig(cfg, nil)
	assert.Equal(t, "tender-service", g.ServiceName)
	assert.Equal(t, "tender_management", g.Domain)
	assert.Equal(t, "staging", g.Environment)
	assert.Equal(t, "otel:4317", g.Tracing.Endpoint)
	assert.InDelta(t, 0.1, *g.Tracing.SampleRatio, 0)
	assert.Equal(t, ":8080", NewServer(8080, nil).Addr)
}

func TestSignalStop(t *testing.T) {
	stop := SignalStop()
	require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGTERM))
	select {
	case <-stop:
	case <-time.After(2 * time.Second):
		t.Fatal("SIGTERM did not close the stop channel")
	}
}
