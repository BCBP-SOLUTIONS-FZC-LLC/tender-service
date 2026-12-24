package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

func TestRunRefusesMissingConfiguration(t *testing.T) {
	var stderr bytes.Buffer
	assert.Equal(t, 1, run(config.MapSource(map[string]string{}), &stderr, make(chan struct{})))
	assert.Contains(t, stderr.String(), "LOOP_DATABASE_URL_FILE")
}

// startSource is the configuration of a worker whose loop pool cannot connect: every required variable is set, and the
// database files name an address that refuses.
func startSource(t *testing.T) config.Source {
	t.Helper()
	db := filepath.Join(t.TempDir(), "db")
	require.NoError(t, os.WriteFile(db, []byte("postgres://nobody@127.0.0.1:1/none?connect_timeout=1"), 0o600))
	fixed := map[string]string{
		"APP_ENV": "dev", "OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:1",
		"LOOP_DATABASE_URL_FILE": db, "SYSTEM_DATABASE_URL_FILE": db, "OUTBOX_RELAY_DATABASE_URL_FILE": db,
		"VALKEY_ADDR": "127.0.0.1:1", "VALKEY_PASSWORD_FILE": db,
		"TENDER_EVENTS_TOPIC_ARN": "arn:aws:sns:ap-south-1:123456789012:tender-events",
		"AWS_REGION":              "ap-south-1", "DOCUMENT_BUCKET": "docs", "ARTIFACT_BUCKET": "artifacts", "OBJECT_STORE_SIGNATURE_HOST": "sig.example",
		"OPENBAO_ADDR": "http://127.0.0.1:1", "TRANSIT_MOUNT": "transit",
		"TRANSIT_ERASURE_KEY_TEMPLATE": "erasure-{tenant_id}", "TRANSIT_DOCUMENT_KEY_TEMPLATE": "document-{tenant_id}",
		"TENANT_EXPORT_LINK_BASE_URL": "https://app.example/tenant-export",
	}
	return func(name string) (string, bool) {
		switch {
		case fixed[name] != "":
			return fixed[name], true
		case strings.HasPrefix(name, "QUEUE_URL_"):
			return "https://sqs.ap-south-1.amazonaws.com/123456789012/" + name, true
		case strings.HasPrefix(name, "CALLER_"):
			return "namespace/account", true
		case strings.HasSuffix(name, "_BASE_URL"):
			return "http://127.0.0.1:1", true
		}
		return "", false
	}
}

func TestRunLogsAFailedBuildAndReturnsOne(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "worker.log")
	t.Setenv("LOG_FILE", logFile)
	var stderr bytes.Buffer

	code := run(startSource(t), &stderr, make(chan struct{}))

	assert.Equal(t, 1, code, "a worker that cannot be built exits 1")
	assert.Empty(t, stderr.String(), "the configuration loaded; the failure is a log line")
	logged, err := os.ReadFile(logFile)
	require.NoError(t, err)
	assert.Contains(t, string(logged), `"msg":"start failed"`)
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

// jobRuns counts the passes a loop records.
type jobRuns struct {
	port.NopMetrics
	n atomic.Int32
}

func (j *jobRuns) JobRun(string, port.JobRun) { j.n.Add(1) }

func TestLoopsClaimNothingUnderTheRestoreHold(t *testing.T) {
	cfg := &config.Config{
		Process: config.Process{AppEnv: "dev", RestoreHold: true},
		Storage: config.Storage{AWSRegion: "ap-south-1"},
		Rules:   config.Rules{LoopInterval: time.Hour, LoopPassBudget: time.Hour},
	}
	m := &jobRuns{}
	built, err := loops(context.Background(), cfg, nil, nil, nil, m, nopLog{})
	require.NoError(t, err)
	require.Len(t, built, 5, "stage_retry, document_encryption, extraction, document_scan and document_byte_sweep")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, l := range built {
		// A pass that ran would claim through the nil pool and fail, and the loop would record the run.
		require.NoError(t, l.Run(ctx), l.Name())
	}
	assert.Zero(t, m.n.Load(), "no loop ran a pass while the service is held")
}

func TestConsumersDoNotStartUnderTheRestoreHold(t *testing.T) {
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	cfg := &config.Config{
		Storage: config.Storage{AWSRegion: "ap-south-1"},
		Events: config.Events{Queues: map[string]string{
			"QUEUE_URL_WF_WORKFLOW": "https://sqs.ap-south-1.amazonaws.com/1/wf", "QUEUE_URL_MEMBERSHIP": "https://sqs.ap-south-1.amazonaws.com/1/m",
		}},
	}
	free, err := consumers(cfg, nil, nil, handlers(moduleHandlers{}), port.NopMetrics{}, nopLog{})
	require.NoError(t, err)
	assert.Len(t, free, 2, "a consumer per queue")

	cfg.Process.RestoreHold = true
	log := &infoLog{}
	held, err := consumers(cfg, nil, nil, handlers(moduleHandlers{}), port.NopMetrics{}, log)
	require.NoError(t, err)
	assert.Empty(t, held, "no consumer starts under the hold")
	assert.Equal(t, []string{"inbound consumers stopped under the restore hold"}, log.infos, "a log line says so")
}

// infoLog keeps the messages logged at info level.
type infoLog struct {
	nopLog
	infos []string
}

func (l *infoLog) Info(msg string, _ map[string]any) { l.infos = append(l.infos, msg) }

func TestHelmPeerEgressCoversTheWorkersProfileAndKeyReads(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "helm", "tender-service", "values.yaml"))
	require.NoError(t, err)
	var values struct {
		Mesh struct {
			Peers []struct {
				Name      string   `yaml:"name"`
				Workloads []string `yaml:"workloads"`
			} `yaml:"peers"`
		} `yaml:"mesh"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &values))

	reaches := map[string][]string{}
	for _, peer := range values.Mesh.Peers {
		reaches[peer.Name] = peer.Workloads
	}
	assert.Contains(t, reaches["domain-profile"], "worker", "the workflow consumer reads the Domain Profile (§7.4.17)")
	assert.Contains(t, reaches["openbao"], "worker", "the workflow consumer encrypts through the key service (§7.4.17)")
}

type nopLog struct{}

func (nopLog) Debug(string, map[string]any) {}
func (nopLog) Info(string, map[string]any)  {}
func (nopLog) Warn(string, map[string]any)  {}
func (nopLog) Error(string, map[string]any) {}

func TestHelmPeerEgressCoversTheWorkersGrantReads(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "helm", "tender-service", "values.yaml"))
	require.NoError(t, err)
	var values struct {
		Mesh struct {
			Peers []struct {
				Name      string   `yaml:"name"`
				Workloads []string `yaml:"workloads"`
			} `yaml:"peers"`
		} `yaml:"mesh"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &values))

	for _, peer := range values.Mesh.Peers {
		if peer.Name == "tender-acl" {
			assert.Contains(t, peer.Workloads, "worker", "the worker reads the Tender ACL grant after the commit (§6.2.1.30)")
			return
		}
	}
	t.Fatal("no tender-acl peer")
}
