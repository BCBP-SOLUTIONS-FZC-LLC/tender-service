package main

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

func env() config.Source {
	m := map[string]string{
		"APP_ENV": "dev", "OTEL_EXPORTER_OTLP_ENDPOINT": "x", "VALKEY_ADDR": "x", "VALKEY_PASSWORD_FILE": "/x",
		"AWS_REGION": "x", "DOCUMENT_BUCKET": "x", "ARTIFACT_BUCKET": "x", "INTAKE_STAGING_BUCKET": "x",
		"OBJECT_STORE_SIGNATURE_HOST": "x", "OPENBAO_ADDR": "x", "TRANSIT_MOUNT": "x",
		"TRANSIT_ERASURE_KEY_TEMPLATE": "x", "TRANSIT_SEALING_KEY_TEMPLATE": "x", "TSA_URL": "x", "SEALING_CHAIN_PATH_TEMPLATE": "x", "TSA_TRUST_BUNDLE_FILE": "/x",
	}
	return config.MapSource(m)
}

func TestUnknownAndLaterPhaseJobsAreUsageErrors(t *testing.T) {
	var stderr bytes.Buffer
	assert.Equal(t, exitUsage, run([]string{"--job", "nope"}, env(), &stderr))
	assert.Contains(t, stderr.String(), "chain_verification")
	assert.NotContains(t, stderr.String(), "packaging", "a phase 2 job is absent from a phase 1 build")

	assert.Equal(t, exitUsage, run([]string{"--job", "packaging"}, env(), &bytes.Buffer{}))
	assert.Equal(t, exitUsage, run([]string{"--bogus"}, env(), &bytes.Buffer{}))
}

func TestNotBuiltJobFails(t *testing.T) {
	jobs["not_built"] = Job{Phase: 1}
	t.Cleanup(func() { delete(jobs, "not_built") })
	assert.Equal(t, exitFailed, run([]string{"--job", "not_built"}, env(), &bytes.Buffer{}))
}

func TestBadConfigurationFails(t *testing.T) {
	var stderr bytes.Buffer
	assert.Equal(t, exitFailed, run([]string{"--job", "deadline"}, config.MapSource(map[string]string{}), &stderr))
	assert.Contains(t, stderr.String(), "APP_ENV")
}

func TestJobRunResult(t *testing.T) {
	orig := jobs["deadline"]
	t.Cleanup(func() { jobs["deadline"] = orig })

	jobs["deadline"] = Job{Phase: 1, Run: func(context.Context, *config.Config, port.Metrics, port.Logger) (int, error) { return 1, nil }}
	assert.Equal(t, exitOK, run([]string{"--job", "deadline"}, env(), &bytes.Buffer{}))

	jobs["deadline"] = Job{Phase: 1, Run: func(context.Context, *config.Config, port.Metrics, port.Logger) (int, error) {
		return 0, errors.New("x")
	}}
	assert.Equal(t, exitFailed, run([]string{"--job", "deadline"}, env(), &bytes.Buffer{}))
}

func TestEveryJobOfTheInventoryIsListed(t *testing.T) {
	assert.Len(t, jobs, 26)
	assert.Len(t, deployedJobs(), 20)
}
