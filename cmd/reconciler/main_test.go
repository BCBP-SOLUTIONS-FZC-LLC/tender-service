package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/storage"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/metrics"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

func env() config.Source { return envWith(nil) }

func envWith(extra map[string]string) config.Source {
	m := map[string]string{
		"APP_ENV": "dev", "OTEL_EXPORTER_OTLP_ENDPOINT": "x", "VALKEY_ADDR": "x", "VALKEY_PASSWORD_FILE": "/x",
		"AWS_REGION": "x", "DOCUMENT_BUCKET": "x", "ARTIFACT_BUCKET": "x",
		"OBJECT_STORE_SIGNATURE_HOST": "x", "OPENBAO_ADDR": "x", "TRANSIT_MOUNT": "x",
		"TRANSIT_ERASURE_KEY_TEMPLATE": "erasure-{tenant_id}", "TRANSIT_DOCUMENT_KEY_TEMPLATE": "document-{tenant_id}",
		"CONVERTER_BASE_URL": "http://x", "RENDERER_BASE_URL": "http://x",
	}
	for k, v := range extra {
		m[k] = v
	}
	return config.MapSource(m)
}

func TestUnknownAndLaterPhaseJobsAreUsageErrors(t *testing.T) {
	jobs["later_phase"] = Job{Phase: config.DeployedPhase + 1}
	t.Cleanup(func() { delete(jobs, "later_phase") })

	var stderr bytes.Buffer
	assert.Equal(t, exitUsage, run([]string{"--job", "nope"}, env(), &stderr))
	assert.Contains(t, stderr.String(), "chain_verification")
	assert.Contains(t, stderr.String(), "packaging", "a phase 2 job is listed in a phase 2 build")
	assert.NotContains(t, stderr.String(), "later_phase", "a job of a later phase is absent from the build")

	assert.Equal(t, exitUsage, run([]string{"--job", "later_phase"}, env(), &bytes.Buffer{}))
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

// A job returns the items it finished, so the items it reported under another result are added beside them.
func TestRunItemsAddsTheReportedResultsToDone(t *testing.T) {
	ctx, results := port.WithItemResults(context.Background())
	port.ItemResult(ctx, port.ItemSkipped)
	port.ItemResult(ctx, port.ItemRetry)
	port.ItemResult(ctx, port.ItemRetry)

	assert.Equal(t, map[string]int{"done": 4, "skipped": 1, "retry": 2, "terminal": 0}, runItems(4, results))
}

func TestARunThatLeavesAnItemForTheNextRunRecordsNoSuccess(t *testing.T) {
	_ = gincommon.ObservabilityMiddlewares(gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"})
	// recorded gives the outcome of a run that reported one item as result, and whether it set the last-success time.
	recorded := func(result string) (outcome string, succeeded bool) {
		reg := prometheus.NewRegistry()
		m, err := metrics.New(reg, metrics.LabelCronJob)
		require.NoError(t, err)
		ctx, items := port.WithItemResults(context.Background())
		port.ItemResult(ctx, result)

		report(&config.Config{}, m, nopLog{}, "document_purge", time.Now(), 1, items, nil)

		families, err := reg.Gather()
		require.NoError(t, err)
		for _, f := range families {
			switch f.GetName() {
			case "tender_management_tender_service_job_last_success_timestamp_seconds":
				succeeded = true
			case "tender_management_tender_service_job_last_run_outcome":
				for _, series := range f.GetMetric() {
					for _, label := range series.GetLabel() {
						if label.GetName() == "outcome" && series.GetGauge().GetValue() == 1 {
							outcome = label.GetValue()
						}
					}
				}
			}
		}
		return outcome, succeeded
	}

	outcome, succeeded := recorded(port.ItemRetry)
	assert.Equal(t, port.JobFailure, outcome)
	assert.False(t, succeeded, "so the staleness alert sees items that keep failing (§15.5 rule 4)")

	outcome, succeeded = recorded(port.ItemSkipped)
	assert.Equal(t, port.JobSuccess, outcome)
	assert.True(t, succeeded)
}

// pushes counts the requests a Pushgateway stand-in receives.
type pushes struct {
	mu sync.Mutex
	n  int
}

func (p *pushes) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	p.mu.Lock()
	p.n++
	p.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

func (p *pushes) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.n
}

func TestRestoreHoldRunsOnlyTheRestoreReconciliation(t *testing.T) {
	gateway := &pushes{}
	server := httptest.NewServer(gateway)
	t.Cleanup(server.Close)
	held := envWith(map[string]string{"RESTORE_HOLD": "true", "PROMETHEUS_PUSHGATEWAY_URL": server.URL})
	ran := map[string]int{}
	for _, name := range []string{"deadline", "retention_purge", "restore_reconciliation"} {
		orig := jobs[name]
		t.Cleanup(func() { jobs[name] = orig })
		jobs[name] = Job{Phase: 1, Run: func(context.Context, *config.Config, port.Metrics, port.Logger) (int, error) {
			ran[name]++
			return 1, nil
		}}
	}

	assert.Equal(t, exitOK, run([]string{"--job", "deadline"}, held, &bytes.Buffer{}), "a held job exits with success")
	assert.Equal(t, exitOK, run([]string{"--job", "retention_purge"}, held, &bytes.Buffer{}))
	assert.Zero(t, ran["deadline"]+ran["retention_purge"], "no other job runs while the service is held")
	assert.Zero(t, gateway.count(), "and a held job pushes nothing")

	assert.Equal(t, exitOK, run([]string{"--job", "restore_reconciliation"}, held, &bytes.Buffer{}))
	assert.Equal(t, 1, ran["restore_reconciliation"], "the restore reconciliation runs under the hold")
	assert.Equal(t, 1, gateway.count(), "and pushes its run")

	free := envWith(map[string]string{"PROMETHEUS_PUSHGATEWAY_URL": server.URL})
	assert.Equal(t, exitOK, run([]string{"--job", "deadline"}, free, &bytes.Buffer{}))
	assert.Equal(t, 1, ran["deadline"], "without the hold the job runs")
}

func TestEveryJobOfTheInventoryIsListed(t *testing.T) {
	assert.Len(t, jobs, 26)
	assert.Len(t, deployedJobs(), 26, "every job of the inventory is phase 2 or earlier")
}

type nopLog struct{}

func (nopLog) Debug(string, map[string]any) {}
func (nopLog) Info(string, map[string]any)  {}
func (nopLog) Warn(string, map[string]any)  {}
func (nopLog) Error(string, map[string]any) {}

// unreachableSecrets is a configuration whose database secrets name files that do not exist, so a job fails at the
// first pool it opens, before any peer or object store, and the error names the pool and the file it read.
func unreachableSecrets(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	return &config.Config{Database: config.Database{
		LoopURLFile:   config.SecretFile(filepath.Join(dir, "loop-url")),
		PurgeURLFile:  config.SecretFile(filepath.Join(dir, "purge-url")),
		SystemURLFile: config.SecretFile(filepath.Join(dir, "system-url")),
		MaxConns:      1,
		// the default of RECONCILER_SHARD_COUNT
		ReconcilerShards: 24,
	}}
}

// sealingEnv sets the library's variables for loopback services, with a self-signed certificate as the timestamp trust
// roots, so that building the sealing clients succeeds and reaches no service.
func sealingEnv(t *testing.T) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	root := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test timestamp root"}, IsCA: true, BasicConstraintsValid: true,
		NotBefore: time.Unix(0, 0), NotAfter: time.Unix(1<<33, 0), KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, root, root, &key.PublicKey, key)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "tsa-roots.pem")
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	refused := "http://127.0.0.1:1"
	for name, value := range map[string]string{
		"OPENBAO_ADDR": refused, "TRANSIT_MOUNT": "transit", "OPENBAO_AUTH_ROLE": "tender-service",
		"TRANSIT_SEALING_KEY_TEMPLATE": "sealing-{tenant_id}", "TRANSIT_SEALING_CHAIN_PATH_TEMPLATE": "chain/{tenant_id}",
		"TSA_URL": refused, "TSA_POLICY_OID": "1.2.3.4", "TSA_TRUST_BUNDLE_ROOTS_FILE": path,
		"AUGMENTER_URL": refused, "SEALING_ALLOW_NO_SIGNING_BUNDLE": "true",
	} {
		t.Setenv(name, value)
	}
}

func TestJobsOfTheLifecycleSealingAndEvidenceAreRegisteredWithARunAndOpenTheirOwnPool(t *testing.T) {
	cases := []struct {
		job  string
		pool string
	}{
		{"deadline", "loop"},
		{"deadline_daily", "loop"},
		{"retention_purge", "purge"},
		{"decision_step", "loop"},
		{"approval_reconciler", "loop"},
		{"risk_reconciler", "loop"},
		{"durability_reconciler", "loop"},
		{"chain_verification", "loop"},
		{"chain_verification_full", "loop"},
		{"tenant_checkpoint", "loop"},
		{"partition_maintenance", "loop"},
		{"destruction_reconciler", "system"},
	}
	for _, tc := range cases {
		t.Run(tc.job, func(t *testing.T) {
			job, ok := jobs[tc.job]
			require.True(t, ok, "the job is in the inventory")
			require.NotNil(t, job.Run, "the job is built, not only listed")
			assert.LessOrEqual(t, job.Phase, config.DeployedPhase, "and deployed in this build")
			assert.Contains(t, deployedJobs(), tc.job)

			cfg := unreachableSecrets(t)
			sealingEnv(t) // the sealing clients of tenant_checkpoint are built before its pool
			n, err := job.Run(context.Background(), cfg, nil, nopLog{})
			require.Error(t, err, "a job whose database secret cannot be read fails and does not run")
			assert.Zero(t, n)
			files := map[string]string{
				"loop": string(cfg.Database.LoopURLFile), "purge": string(cfg.Database.PurgeURLFile), "system": string(cfg.Database.SystemURLFile),
			}
			assert.ErrorContains(t, err, tc.pool+" pool: read secret file "+files[tc.pool], "the job opens the %s pool from its own secret", tc.pool)
			for pool, file := range files {
				if pool != tc.pool {
					assert.NotContains(t, err.Error(), file)
				}
			}
		})
	}
}

func TestTenantCheckpointBuildsItsSealingClientsBeforeItOpensAPool(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T)
		// err is the error of the run, and pool whether it got as far as opening the pool.
		err  string
		pool bool
	}{
		{"no sealing variable is set", func(*testing.T) {}, "sealing configuration", false},
		{"the trust roots file is missing", func(t *testing.T) {
			sealingEnv(t)
			t.Setenv("TSA_TRUST_BUNDLE_ROOTS_FILE", filepath.Join(t.TempDir(), "absent.pem"))
		}, "TSA_TRUST_BUNDLE_ROOTS_FILE", false},
		{"the trust roots file holds no certificate", func(t *testing.T) {
			sealingEnv(t)
			path := filepath.Join(t.TempDir(), "empty.pem")
			require.NoError(t, os.WriteFile(path, []byte("not a certificate"), 0o600))
			t.Setenv("TSA_TRUST_BUNDLE_ROOTS_FILE", path)
		}, "TSA_TRUST_BUNDLE_ROOTS_FILE", false},
		{"the sealing settings are good", sealingEnv, "loop pool", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := unreachableSecrets(t)
			tc.setup(t)
			_, err := tenantCheckpoint(context.Background(), cfg, nil, nopLog{})
			require.ErrorContains(t, err, tc.err)
			if !tc.pool {
				assert.NotContains(t, err.Error(), "pool", "the pool is not opened for a job that cannot anchor")
			}
		})
	}
}

func TestDurabilityReconcilerRefusesAShardCountOtherThanTheClaimFunctionsOwn(t *testing.T) {
	for _, shards := range []int64{0, 1, 23, 25, 48} {
		t.Run(fmt.Sprintf("%d shards", shards), func(t *testing.T) {
			cfg := unreachableSecrets(t)
			cfg.Database.ReconcilerShards = shards
			n, err := durabilityReconciler(context.Background(), cfg, nil, nopLog{})
			require.ErrorIs(t, err, errShardCount, "the claim function is written for 24 shards")
			assert.Zero(t, n)
			assert.NotContains(t, err.Error(), "pool", "the job refuses before it opens a pool")
		})
	}
	t.Run("24 shards go on to open the pool", func(t *testing.T) {
		cfg := unreachableSecrets(t)
		cfg.Database.ReconcilerShards = 24
		_, err := durabilityReconciler(context.Background(), cfg, nil, nopLog{})
		require.Error(t, err)
		assert.NotErrorIs(t, err, errShardCount)
		assert.ErrorContains(t, err, "loop pool")
	})
}

func TestJobBatchAndLeaseDefaults(t *testing.T) {
	batchOf := func(n int64) *config.Config { return &config.Config{Database: config.Database{ReconcilerBatch: n}} }
	cases := []struct {
		name string
		got  int
		want int
	}{
		{"evidence jobs with no batch limit", evidenceBatchOf(batchOf(0)), 500},
		{"evidence jobs with a negative batch limit", evidenceBatchOf(batchOf(-1)), 500},
		{"evidence jobs with RECONCILER_BATCH_LIMIT set", evidenceBatchOf(batchOf(40)), 40},
		{"evidence jobs with a batch limit of one", evidenceBatchOf(batchOf(1)), 1},
		{"the risk reconciler with no batch limit", sealingBatch(batchOf(0), riskBatch), 200},
		{"the approval reconciler with no batch limit", sealingBatch(batchOf(0), approvalBatch), 100},
		{"the sealing jobs with RECONCILER_BATCH_LIMIT set", sealingBatch(batchOf(7), riskBatch), 7},
		{"the sealing jobs with a batch limit of one", sealingBatch(batchOf(1), approvalBatch), 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { assert.Equal(t, tc.want, tc.got) })
	}
	assert.Equal(t, 5*time.Minute, riskLease, "the risk reconciler holds a Tender for its run interval (§7.4.20 step 13)")
	assert.Equal(t, 50*time.Second, approvalLease, "the approval reconciler's run deadline (§15.2)")
	assert.Equal(t, 50*time.Second, stepsLease, "the decision step job's run deadline (§7.4.9 step 8)")
}

// bucketRequests answers every request of an object store client as an empty bucket and records the path of each.
type bucketRequests struct {
	mu      sync.Mutex
	paths   []string
	regions []string
}

func (b *bucketRequests) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	// The SDK writes a bucket-level path with or without its trailing slash, depending on its version.
	b.paths = append(b.paths, r.Method+" "+strings.TrimSuffix(r.URL.Path, "/"))
	b.regions = append(b.regions, signingRegion(r.Header.Get("Authorization")))
	b.mu.Unlock()
	w.Header().Set("Content-Type", "application/xml")
	_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><ListVersionsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">` +
		`<IsTruncated>false</IsTruncated></ListVersionsResult>`))
}

// signingRegion reads the region from the credential scope of a signature version 4 header:
// Credential=<key>/<date>/<region>/<service>/aws4_request.
func signingRegion(authorization string) string {
	_, scope, ok := strings.Cut(authorization, "Credential=")
	if !ok {
		return ""
	}
	parts := strings.Split(strings.SplitN(scope, ",", 2)[0], "/")
	if len(parts) < 3 {
		return ""
	}
	return parts[2]
}

func (b *bucketRequests) regionsSeen() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.regions...)
}

func (b *bucketRequests) last() string {
	seen := b.seen()
	return seen[len(seen)-1]
}

func (b *bucketRequests) seen() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.paths...)
}

func TestObjectStoreClientsOfTheJobsReachTheConfiguredBuckets(t *testing.T) {
	requests := &bucketRequests{}
	server := httptest.NewServer(requests)
	t.Cleanup(server.Close)
	t.Setenv("AWS_ENDPOINT_URL_S3", server.URL)
	t.Setenv("AWS_ACCESS_KEY_ID", "id")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_CONFIG_FILE", os.DevNull)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", os.DevNull)
	t.Setenv("AWS_PROFILE", "")
	cfg := &config.Config{
		Process: config.Process{AppEnv: config.EnvDev},
		Storage: config.Storage{AWSRegion: "ap-south-1", DocumentBucket: "document-bucket", ArtifactBucket: "artifact-bucket"},
		Rules:   config.Rules{ObjectPartTimeout: 30 * time.Second},
	}
	ctx := context.Background()

	t.Run("the retention purge reaches the document bucket for documents and the artifact bucket for sealed objects", func(t *testing.T) {
		retention, err := storage.Retention(ctx, cfg)
		require.NoError(t, err)
		require.NoError(t, retention.DeleteDocumentObject(ctx, "documents/d"))
		_, err = retention.DeleteSealedObject(ctx, "sealed/s")
		require.NoError(t, err)
		assert.Equal(t, []string{"GET /document-bucket", "GET /artifact-bucket"}, requests.seen())
	})
	t.Run("the replica retention client reaches the replica buckets in the replica region, and is absent when none is configured", func(t *testing.T) {
		none, err := storage.ReplicaRetention(ctx, cfg)
		require.NoError(t, err)
		assert.Nil(t, none)

		replicaCfg := *cfg
		replicaCfg.Storage.ReplicaRegion = "eu-central-1"
		replicaCfg.Storage.ReplicaDocumentBucket = "replica-document-bucket"
		replicaCfg.Storage.ReplicaArtifactBucket = "replica-artifact-bucket"
		replica, err := storage.ReplicaRetention(ctx, &replicaCfg)
		require.NoError(t, err)
		require.NotNil(t, replica)
		before := len(requests.seen())
		require.NoError(t, replica.DeleteDocumentObject(ctx, "documents/d"))
		_, err = replica.DeleteSealedObject(ctx, "sealed/s")
		require.NoError(t, err)
		assert.Equal(t, []string{"GET /replica-document-bucket", "GET /replica-artifact-bucket"}, requests.seen()[before:])
		assert.Equal(t, []string{"eu-central-1", "eu-central-1"}, requests.regionsSeen()[before:])
	})
	t.Run("the durability reconciler's client reads the artifact bucket", func(t *testing.T) {
		sealed, err := storage.SealedAudit(ctx, cfg)
		require.NoError(t, err)
		_, err = sealed.HeadSealed(ctx, "sealed/s")
		require.NoError(t, err)
		assert.Equal(t, "HEAD /artifact-bucket/sealed/s", requests.last())
	})
	t.Run("the approval reconciler's client reads the artifact bucket", func(t *testing.T) {
		sealed, err := storage.Sealed(ctx, cfg)
		require.NoError(t, err)
		_, err = sealed.HeadSealed(ctx, "sealed/t")
		require.NoError(t, err)
		assert.Equal(t, "HEAD /artifact-bucket/sealed/t", requests.last())
	})
}

func TestHelmValuesHaveOneCronJobPerJob(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "helm", "tender-service", "values.yaml"))
	require.NoError(t, err)
	var values struct {
		CronJobs map[string]struct {
			Enabled  bool   `yaml:"enabled"`
			Schedule string `yaml:"schedule"`
		} `yaml:"cronjobs"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &values))

	for name, job := range jobs {
		entry, ok := values.CronJobs[name]
		if !assert.True(t, ok, "job %s has no cronjobs entry (§15.1 rule 3)", name) || name == restoreJob {
			continue
		}
		assert.NotEmpty(t, entry.Schedule, "job %s has no schedule", name)
		if job.Phase > config.DeployedPhase {
			assert.False(t, entry.Enabled, "phase %d job %s is disabled by default", job.Phase, name)
		} else {
			assert.True(t, entry.Enabled, "deployed phase %d job %s is enabled", job.Phase, name)
		}
	}
	for name := range values.CronJobs {
		assert.Contains(t, jobs, name, "cronjobs entry %s names no job", name)
	}
	assert.Empty(t, values.CronJobs[restoreJob].Schedule, "the restore job is a one-off Job, not a CronJob")
}

func TestHelmPeerEgressCoversTheArchiveExpansionProfileRead(t *testing.T) {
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
		if peer.Name == "domain-profile" {
			assert.Contains(t, peer.Workloads, "archive_expansion", "the archive job reads the latest Domain Profile (§17.11)")
			return
		}
	}
	t.Fatal("no domain-profile peer")
}

func TestHelmPeerEgressCoversTheDecisionStepCalls(t *testing.T) {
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
	for _, peer := range []string{"workflow-execution", "token-service"} {
		assert.Contains(t, reaches[peer], "decision_step", "the decision step job calls %s (§7.4.9 step 8, §7.4.17)", peer)
	}
	assert.Contains(t, reaches["openbao"], "cronjobs", "the decision step job signs and encrypts through the key service (§7.4.17)")
}

func TestHelmAugmenterAddressIsTheExtendRoute(t *testing.T) {
	for _, overlay := range []string{"values-dev.yaml", "values-staging.yaml", "values-prod.yaml"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "helm", "tender-service", overlay))
		require.NoError(t, err)
		var values struct {
			Env map[string]string `yaml:"env"`
		}
		require.NoError(t, yaml.Unmarshal(raw, &values))
		// The sealing library posts the PDF to AUGMENTER_URL as given, so it names the route (LLD §16.17).
		assert.True(t, strings.HasSuffix(values.Env["AUGMENTER_URL"], "/v1/extend"), "%s: AUGMENTER_URL %q", overlay, values.Env["AUGMENTER_URL"])
	}
}

// The sealing library refuses a plain-http OPENBAO_ADDR outside loopback and then needs OPENBAO_CA_FILE (LLD §16.16).
func TestHelmOpenBaoIsHttpsWithItsCA(t *testing.T) {
	chart := filepath.Join("..", "..", "deploy", "helm", "tender-service")
	for _, overlay := range []string{"values-dev.yaml", "values-staging.yaml", "values-prod.yaml"} {
		raw, err := os.ReadFile(filepath.Join(chart, overlay))
		require.NoError(t, err)
		var values struct {
			Env     map[string]string `yaml:"env"`
			Secrets map[string]any    `yaml:"secrets"`
		}
		require.NoError(t, yaml.Unmarshal(raw, &values))
		ca, _ := values.Secrets["openbaoCa"].(map[string]any)
		assert.True(t, strings.HasPrefix(values.Env["OPENBAO_ADDR"], "https://"), "%s: OPENBAO_ADDR %q", overlay, values.Env["OPENBAO_ADDR"])
		assert.NotEmpty(t, ca["storePath"], "%s: secrets.openbaoCa.storePath", overlay)
	}
	raw, err := os.ReadFile(filepath.Join(chart, "values.yaml"))
	require.NoError(t, err)
	var base struct {
		Secrets map[string]any `yaml:"secrets"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &base))
	baseCA, _ := base.Secrets["openbaoCa"].(map[string]any)
	assert.Equal(t, "OPENBAO_CA_FILE", baseCA["envVar"])
}

func TestJobRunStartsARootSpanWithARunId(t *testing.T) {
	orig := jobs["deadline"]
	t.Cleanup(func() { jobs["deadline"] = orig })
	var runID, traceID string
	jobs["deadline"] = Job{Phase: 1, Run: func(ctx context.Context, _ *config.Config, _ port.Metrics, _ port.Logger) (int, error) {
		runID, traceID = identity.RunID(ctx), gincommon.SpanTraceID(ctx)
		return 0, nil
	}}

	require.Equal(t, exitOK, run([]string{"--job", "deadline"}, env(), &bytes.Buffer{}))
	assert.NotEmpty(t, runID, "the run has an id (§13.6 rule 5)")
	assert.NotEmpty(t, traceID, "the run is inside a root span")
}

type fieldsLog struct {
	port.Logger
	got map[string]any
}

func (l *fieldsLog) Info(_ string, f map[string]any) { l.got = f }

func TestRunLoggerAddsTheRunIdToEveryLine(t *testing.T) {
	inner := &fieldsLog{}
	in := map[string]any{"cronjob": "deadline"}
	runLogger{Logger: inner, runID: "run-3"}.Info("deadline finished", in)

	assert.Equal(t, map[string]any{"cronjob": "deadline", "request_id": "run-3", "correlation_id": "run-3"}, inner.got)
	assert.Equal(t, map[string]any{"cronjob": "deadline"}, in, "the caller's fields are not changed")
}
