package config

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func apiEnv() map[string]string {
	env := map[string]string{
		"APP_ENV":                        "dev",
		"OTEL_EXPORTER_OTLP_ENDPOINT":    "otel:4317",
		"DATABASE_URL_FILE":              "/secrets/db",
		"VALKEY_ADDR":                    "valkey:6379",
		"VALKEY_PASSWORD_FILE":           "/secrets/valkey",
		"AWS_REGION":                     "eu-west-1",
		"DOCUMENT_BUCKET":                "docs",
		"ARTIFACT_BUCKET":                "artifacts",
		"OBJECT_STORE_SIGNATURE_HOST":    "sig.example",
		"OPENBAO_ADDR":                   "http://openbao:8200",
		"TRANSIT_MOUNT":                  "transit",
		"TRANSIT_ERASURE_KEY_TEMPLATE":   "tender-erasure-{tenant_id}",
		"TRANSIT_DOCUMENT_KEY_TEMPLATE":  "tender-document-{tenant_id}",
		"CALLER_GATEWAY":                 "gateway/gw",
		"CALLER_DELEGATION":              "iam/delegation",
		"CALLER_NOTIFICATION_ROUTER":     "notify/router",
		"CALLER_NOTIFICATION_DISPATCHER": "notify/dispatcher",
		"CALLER_OPERATOR":                "ops/operator",
		"CALLER_COMPANY_RECORDS":         "tender-app/company-records",
		"CALLER_TENDER_REPORTING":        "tender-app/tender-reporting",
		"CALLER_MAIL_INTAKE":             "tender-app/email-ingestion-service",
		"CONVERTER_BASE_URL":             "http://tender-converter:3000",
		"RENDERER_BASE_URL":              "http://tender-renderer:3000",
		"TENANT_EXPORT_LINK_BASE_URL":    "https://app.example/tenant-export",
	}
	for name, classes := range peerTimeouts {
		_ = classes
		if peerPhase[name] <= DeployedPhase {
			env[name+"_BASE_URL"] = "http://" + name
		}
	}
	return env
}

func workerEnv() map[string]string {
	env := apiEnv()
	delete(env, "DATABASE_URL_FILE")
	env["LOOP_DATABASE_URL_FILE"] = "/secrets/loop"
	env["SYSTEM_DATABASE_URL_FILE"] = "/secrets/system"
	env["OUTBOX_RELAY_DATABASE_URL_FILE"] = "/secrets/relay"
	env["TENDER_EVENTS_TOPIC_ARN"] = "arn:aws:sns:eu-west-1:1:tender-events"
	for q, phase := range inboundQueues {
		if phase <= DeployedPhase {
			env[q] = "https://sqs/" + q
		}
	}
	return env
}

func TestLoadAPIDefaults(t *testing.T) {
	cfg, err := Load(API, MapSource(apiEnv()))
	require.NoError(t, err)

	assert.Equal(t, "tender-service", cfg.Process.ServiceName)
	assert.Equal(t, "tender_management", cfg.Process.ObservabilityDomain)
	assert.Equal(t, 8080, cfg.Process.HTTPPort)
	assert.Equal(t, 9090, cfg.Process.MetricsPort)
	assert.Equal(t, 30*time.Second, cfg.Process.RequestDeadline)
	assert.Equal(t, 10*time.Second, cfg.Process.SealingRequestDeadline)
	assert.Equal(t, 25*time.Second, cfg.Process.ShutdownGrace)
	assert.InDelta(t, 1.0, cfg.Process.TraceSampleRatio, 0, "development samples every root")
	assert.True(t, cfg.Process.IsDev())
	assert.Equal(t, int32(20), cfg.Database.MaxConns)
	assert.True(t, cfg.Database.PGBouncerMode)
	assert.Equal(t, 50*time.Millisecond, cfg.Cache.Timeout)
	assert.Equal(t, 250*time.Millisecond, cfg.Peers["TENDER_ACL"].Timeout("CHECK"))
	assert.Equal(t, 3*time.Second, cfg.Peers["ENTITLEMENTS"].Timeout(""))
	assert.Equal(t, 3*time.Second, cfg.Peers["ENTITLEMENTS"].Timeout("ANY"), "a single-class peer answers every class")
	assert.Equal(t, Limit{PerUser: 10, PerTenant: 120}, cfg.Limits.Generation)
	assert.Equal(t, int64(10), cfg.Limits.ExportDownloadPerExport)
	assert.Equal(t, 15*time.Minute, cfg.Rules.FreshAuthMaxAge)
	assert.Equal(t, int64(24), cfg.Rules.EngineRetryMaxAttempts)
	assert.Empty(t, cfg.Warnings)
}

func TestLoadNamesEveryMissingVariable(t *testing.T) {
	_, err := Load(API, MapSource(map[string]string{}))
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrInvalid))
	for _, name := range []string{"APP_ENV", "DATABASE_URL_FILE", "VALKEY_ADDR", "TRANSIT_ERASURE_KEY_TEMPLATE", "CALLER_GATEWAY", "WORKFLOW_EXECUTION_BASE_URL"} {
		assert.Contains(t, err.Error(), name)
	}
}

func TestLoadReadsTheEncryptionSettings(t *testing.T) {
	cfg, err := Load(API, MapSource(apiEnv()))
	require.NoError(t, err)
	assert.Equal(t, "tender-document-{tenant_id}", cfg.Storage.DocumentKeyTemplate)
	assert.Equal(t, time.Second, cfg.Storage.EncryptionTimeout, "LLD §17.7 default")
	assert.Equal(t, 1, cfg.Storage.EncryptionRetries, "LLD §17.7 default")
	assert.Empty(t, cfg.Storage.OpenBaoCAFile)

	env := apiEnv()
	env["ENCRYPTION_TRANSIT_TIMEOUT"] = "2s"
	env["ENCRYPTION_TRANSIT_RETRIES"] = "3"
	cfg, err = Load(API, MapSource(env))
	require.NoError(t, err)
	assert.Equal(t, 2*time.Second, cfg.Storage.EncryptionTimeout)
	assert.Equal(t, 3, cfg.Storage.EncryptionRetries)
}

func TestLoadReadsTheDepartureRole(t *testing.T) {
	cfg, err := Load(Reconciler, MapSource(apiEnv()))
	require.NoError(t, err)
	assert.Equal(t, "tender-departure", cfg.Storage.OpenBaoDepartureAuthRole, "LLD §17.7 default")

	env := apiEnv()
	env["OPENBAO_DEPARTURE_AUTH_ROLE"] = "tender-departure-eu"
	cfg, err = Load(Reconciler, MapSource(env))
	require.NoError(t, err)
	assert.Equal(t, "tender-departure-eu", cfg.Storage.OpenBaoDepartureAuthRole)
	assert.Equal(t, "tender-service", cfg.Storage.OpenBaoAuthRole, "the encryption clients keep their own role")
}

func TestLoadReadsTheProbeTenant(t *testing.T) {
	const id = "00000000-0000-4000-8000-0000000000b0"
	for w, env := range map[Workload]map[string]string{API: apiEnv(), Worker: workerEnv(), Reconciler: apiEnv()} {
		cfg, err := Load(w, MapSource(env))
		require.NoError(t, err, w)
		assert.Equal(t, uuid.Nil, cfg.Storage.ProbeTenant, "%s: unset skips the probe checks", w)

		env["ENCRYPTION_PROBE_TENANT_ID"] = id
		cfg, err = Load(w, MapSource(env))
		require.NoError(t, err, w)
		assert.Equal(t, uuid.MustParse(id), cfg.Storage.ProbeTenant, w)
	}
	for name, value := range map[string]string{"malformed": "probe", "the nil id": uuid.Nil.String()} {
		env := apiEnv()
		env["ENCRYPTION_PROBE_TENANT_ID"] = value
		_, err := Load(API, MapSource(env))
		require.ErrorContains(t, err, "ENCRYPTION_PROBE_TENANT_ID", name)
	}
}

func TestLoadRefusesAKeyTemplateThatDoesNotNameTheTenantOnceOrNamesTheOtherKey(t *testing.T) {
	for name, set := range map[string]map[string]string{
		"no tenant":         {"TRANSIT_DOCUMENT_KEY_TEMPLATE": "tender-document"},
		"the tenant twice":  {"TRANSIT_ERASURE_KEY_TEMPLATE": "{tenant_id}-{tenant_id}"},
		"the old spelling":  {"TRANSIT_ERASURE_KEY_TEMPLATE": "tender-erasure-{tenant}"},
		"one key for both":  {"TRANSIT_DOCUMENT_KEY_TEMPLATE": "tender-erasure-{tenant_id}"},
		"a missing doc key": {"TRANSIT_DOCUMENT_KEY_TEMPLATE": ""},
	} {
		env := apiEnv()
		for k, v := range set {
			if v == "" {
				delete(env, k)
			} else {
				env[k] = v
			}
		}
		_, err := Load(API, MapSource(env))
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "_KEY_TEMPLATE", name)
	}
}

func TestLoadAPIRequiresBothNotificationCallers(t *testing.T) {
	cfg, err := Load(API, MapSource(apiEnv()))
	require.NoError(t, err)
	assert.Equal(t, "notify/router", cfg.Callers.NotificationRouter)
	assert.Equal(t, "notify/dispatcher", cfg.Callers.NotificationDispatcher)

	for _, name := range []string{"CALLER_NOTIFICATION_ROUTER", "CALLER_NOTIFICATION_DISPATCHER"} {
		env := apiEnv()
		delete(env, name)
		_, err := Load(API, MapSource(env))
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), name)
	}

	env := workerEnv()
	delete(env, "CALLER_NOTIFICATION_ROUTER")
	delete(env, "CALLER_NOTIFICATION_DISPATCHER")
	_, err = Load(Worker, MapSource(env))
	assert.NoError(t, err, "only the API workload takes callers")
}

func TestLoadRequiresPerWorkload(t *testing.T) {
	_, err := Load(Worker, MapSource(apiEnv()))
	require.Error(t, err)
	for _, name := range []string{"LOOP_DATABASE_URL_FILE", "SYSTEM_DATABASE_URL_FILE", "OUTBOX_RELAY_DATABASE_URL_FILE", "TENDER_EVENTS_TOPIC_ARN", "QUEUE_URL_WF_WORKFLOW"} {
		assert.Contains(t, err.Error(), name)
	}
	assert.NotRegexp(t, `[ :]DATABASE_URL_FILE(,|$)`, err.Error(), "the worker holds no application-role credential")

	cfg, err := Load(Worker, MapSource(workerEnv()))
	require.NoError(t, err)
	assert.Len(t, cfg.Events.Queues, 9)

	_, err = Load(Migrate, MapSource(map[string]string{"APP_ENV": "dev"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "MIGRATION_DATABASE_URL_FILE")
	assert.NotContains(t, err.Error(), "OTEL_EXPORTER_OTLP_ENDPOINT")

	cfg, err = Load(Migrate, MapSource(map[string]string{"APP_ENV": "dev", "MIGRATION_DATABASE_URL_FILE": "/m"}))
	require.NoError(t, err)
	assert.Equal(t, SecretFile("/m"), cfg.Database.MigrationURLFile)
}

// A local stack runs as local: the dev allowances hold, and platform-encryption takes its plain-HTTP key store and
// token file (LLD §16.16).
func TestLocalEnvironmentIsALocalStack(t *testing.T) {
	cfg, err := Load(Migrate, MapSource(map[string]string{"APP_ENV": "local", "MIGRATION_DATABASE_URL_FILE": "/m"}))
	require.NoError(t, err)
	assert.Equal(t, EnvLocal, cfg.Process.AppEnv)
	assert.True(t, cfg.Process.IsDev())
	assert.Equal(t, 1.0, cfg.Process.TraceSampleRatio)
}

func TestPhase2And3SettingsAreRequired(t *testing.T) {
	cfg, err := Load(Worker, MapSource(workerEnv()))
	require.NoError(t, err)
	assert.Equal(t, "http://COMPANY_RECORDS", cfg.Peers["COMPANY_RECORDS"].BaseURL)
	assert.Equal(t, "http://TENDER_REPORTING", cfg.Peers["TENDER_REPORTING"].BaseURL)
	assert.Contains(t, cfg.Events.Queues, "QUEUE_URL_COMPANYRECORDS")

	for _, name := range []string{"COMPANY_RECORDS_BASE_URL", "TENDER_REPORTING_BASE_URL"} {
		env := apiEnv()
		delete(env, name)
		_, err := Load(API, MapSource(env))
		require.ErrorContains(t, err, name)
	}
	env := workerEnv()
	delete(env, "QUEUE_URL_COMPANYRECORDS")
	_, err = Load(Worker, MapSource(env))
	require.ErrorContains(t, err, "QUEUE_URL_COMPANYRECORDS")

	for _, name := range []string{"CALLER_COMPANY_RECORDS", "CALLER_TENDER_REPORTING", "CALLER_MAIL_INTAKE"} {
		env := apiEnv()
		delete(env, name)
		_, err := Load(API, MapSource(env))
		require.ErrorContains(t, err, name)
	}
}

// §17.7, §19.6: the departure delete at the Email Intake Service is made only where its address is set.
func TestTheEmailIntakeServiceAddressIsOptional(t *testing.T) {
	env := apiEnv()
	delete(env, "EMAIL_INGESTION_BASE_URL")
	cfg, err := Load(API, MapSource(env))
	require.NoError(t, err, "a deployment without the service starts")
	assert.Empty(t, cfg.Peers["EMAIL_INGESTION"].BaseURL)
	assert.Equal(t, 10*time.Second, cfg.Peers["EMAIL_INGESTION"].Timeout(""))

	env = apiEnv()
	env["EMAIL_INGESTION_BASE_URL"], env["EMAIL_INGESTION_TIMEOUT"] = "http://email-ingestion", "3s"
	cfg, err = Load(Reconciler, MapSource(env))
	require.NoError(t, err)
	assert.Equal(t, "http://email-ingestion", cfg.Peers["EMAIL_INGESTION"].BaseURL)
	assert.Equal(t, 3*time.Second, cfg.Peers["EMAIL_INGESTION"].Timeout(""))
}

func TestOnlyTheWorkerNeedsTheDocumentScanService(t *testing.T) {
	env := apiEnv()
	delete(env, "DOCUMENT_SCAN_BASE_URL")
	_, err := Load(API, MapSource(env))
	require.NoError(t, err, "the API makes no scan call")

	for _, name := range []string{"DOCUMENT_SCAN_BASE_URL", "QUEUE_URL_DOCUMENTSCAN"} {
		env := workerEnv()
		delete(env, name)
		_, err := Load(Worker, MapSource(env))
		require.ErrorContains(t, err, name)
	}

	cfg, err := Load(Worker, MapSource(workerEnv()))
	require.NoError(t, err)
	assert.Equal(t, "http://DOCUMENT_SCAN", cfg.Peers["DOCUMENT_SCAN"].BaseURL)
	assert.Equal(t, 2*time.Second, cfg.Peers["DOCUMENT_SCAN"].Timeout(""), "LLD §17.7 default")
	assert.Equal(t, 5*time.Minute, cfg.Rules.ScanStatusAfter, "LLD §17.7 default")
	assert.Equal(t, time.Hour, cfg.Rules.ScanAttemptTimeout, "LLD §17.7 default")
	assert.Equal(t, int64(5), cfg.Rules.ScanMaxAttempts, "LLD §17.7 default")

	env = workerEnv()
	env["SCAN_STATUS_AFTER"], env["SCAN_ATTEMPT_TIMEOUT"], env["SCAN_MAX_ATTEMPTS"] = "1s", "2s", "3"
	cfg, err = Load(Worker, MapSource(env))
	require.NoError(t, err)
	assert.Equal(t, time.Second, cfg.Rules.ScanStatusAfter)
	assert.Equal(t, 2*time.Second, cfg.Rules.ScanAttemptTimeout)
	assert.Equal(t, int64(3), cfg.Rules.ScanMaxAttempts)

	for _, name := range []string{"SCAN_STATUS_AFTER", "SCAN_ATTEMPT_TIMEOUT", "SCAN_MAX_ATTEMPTS", "DOCUMENT_SCAN_TIMEOUT"} {
		env := workerEnv()
		env[name] = "0"
		_, err := Load(Worker, MapSource(env))
		require.ErrorContains(t, err, name)
	}
}

func TestAuditLogAddressIsOptional(t *testing.T) {
	for _, tc := range []struct {
		w   Workload
		env map[string]string
	}{{API, apiEnv()}, {Worker, workerEnv()}} {
		delete(tc.env, "AUDIT_LOG_BASE_URL")
		cfg, err := Load(tc.w, MapSource(tc.env))
		require.NoError(t, err, "no phase 1 call reads the Audit Log, so its address is not required")
		assert.Empty(t, cfg.Peers["AUDIT_LOG"].BaseURL)
	}
}

func TestLoadRefusals(t *testing.T) {
	cases := map[string]struct {
		set  map[string]string
		want string
	}{
		"debug in production": {map[string]string{"APP_ENV": "prod", "LOG_LEVEL": "debug"}, "debug is refused"},
		"unknown env":         {map[string]string{"APP_ENV": "production"}, "APP_ENV (local, dev, staging or prod)"},
		"bad level":           {map[string]string{"LOG_LEVEL": "trace"}, "LOG_LEVEL (debug"},
		"bad duration":        {map[string]string{"REQUEST_DEADLINE": "soon"}, "REQUEST_DEADLINE"},
		"negative duration":   {map[string]string{"CACHE_TIMEOUT": "-1s"}, "CACHE_TIMEOUT"},
		"bad integer":         {map[string]string{"DB_MAX_CONNS": "many"}, "DB_MAX_CONNS"},
		"negative integer":    {map[string]string{"OUTBOX_MAX_ATTEMPTS": "-1"}, "OUTBOX_MAX_ATTEMPTS"},
		"bad bool":            {map[string]string{"RESTORE_HOLD": "maybe"}, "RESTORE_HOLD"},
		"bad float":           {map[string]string{"ENGINE_RETRY_JITTER": "x"}, "ENGINE_RETRY_JITTER"},
		"ratio above one":     {map[string]string{"OTEL_TRACES_SAMPLER_ARG": "2"}, "OTEL_TRACES_SAMPLER_ARG"},
		"ratio not a number":  {map[string]string{"OTEL_TRACES_SAMPLER_ARG": "NaN"}, "OTEL_TRACES_SAMPLER_ARG"},
		"endless jitter":      {map[string]string{"ENGINE_RETRY_JITTER": "Inf"}, "ENGINE_RETRY_JITTER"},
		"pool beyond a pool":  {map[string]string{"DB_MAX_CONNS": "4294967297"}, "DB_MAX_CONNS (from 1 to 2147483647)"},
		"bad port":            {map[string]string{"HTTP_PORT": "70000"}, "HTTP_PORT"},
		"grace too short":     {map[string]string{"SHUTDOWN_GRACE": "5s"}, "SHUTDOWN_GRACE"},
		"grace one second below the sealing deadline": {map[string]string{"SHUTDOWN_GRACE": "9s"}, "SHUTDOWN_GRACE"},
		"a level in capitals":                         {map[string]string{"LOG_LEVEL": "INFO"}, "LOG_LEVEL (debug"},
		"debug in staging":                            {map[string]string{"APP_ENV": "staging", "LOG_LEVEL": "debug"}, "debug is refused"},
		"ratio just above one":                        {map[string]string{"OTEL_TRACES_SAMPLER_ARG": "1.0001"}, "OTEL_TRACES_SAMPLER_ARG"},
		"negative ratio":                              {map[string]string{"OTEL_TRACES_SAMPLER_ARG": "-0.1"}, "OTEL_TRACES_SAMPLER_ARG"},
		"ratio that is text":                          {map[string]string{"OTEL_TRACES_SAMPLER_ARG": "abc"}, "OTEL_TRACES_SAMPLER_ARG"},
		"port 0":                                      {map[string]string{"HTTP_PORT": "0"}, "HTTP_PORT (a port"},
		"port 65536":                                  {map[string]string{"METRICS_PORT": "65536"}, "METRICS_PORT (a port"},
		"negative port":                               {map[string]string{"HTTP_PORT": "-1"}, "HTTP_PORT (a non-negative integer)"},
		"port that is text":                           {map[string]string{"HTTP_PORT": "web"}, "HTTP_PORT (a non-negative integer)"},
		"a yes that is no boolean":                    {map[string]string{"RESTORE_HOLD": "yes"}, "RESTORE_HOLD (true or false)"},
		"a negative rate limit":                       {map[string]string{"RATE_LIMIT_GENERATION_PER_USER": "-1"}, "RATE_LIMIT_GENERATION_PER_USER"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			env := apiEnv()
			for k, v := range tc.set {
				env[k] = v
			}
			_, err := Load(API, MapSource(env))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// A zero here would spin a loop, end every pass at once, or take a limit away without a word (LLD §17.7).
func TestLoadRefusesAZeroThatStopsTheWorkOrLiftsALimit(t *testing.T) {
	zeros := map[string]string{
		"DB_MAX_CONNS": "0", "LOOP_DB_MAX_CONNS": "0", "SYSTEM_DB_MAX_CONNS": "0", "INBOX_DB_MAX_CONNS": "0",
		"OUTBOX_MAX_ATTEMPTS": "0", "INBOX_MAX_RECEIVE_COUNT": "0",
		"STAGE_RETRY_BATCH": "0", "ENCRYPTION_BATCH": "0", "EXTRACTION_BATCH": "0",
		"REQUEST_DEADLINE": "0s", "SEALING_REQUEST_DEADLINE": "0s",
		"PG_STATEMENT_TIMEOUT": "0s", "RECONCILER_STATEMENT_TIMEOUT": "0s", "PG_LOCK_TIMEOUT": "0s",
		"CACHE_TIMEOUT": "0s", "INBOX_VISIBILITY_TIMEOUT": "0s", "OUTBOX_POLL_INTERVAL": "0s",
		"INBOX_RETENTION": "0s", "OUTBOX_PRUNE_AFTER": "0s",
		"LOOP_INTERVAL": "0s", "LOOP_PASS_BUDGET": "0s", "OBJECT_PART_TIMEOUT": "0s", "PACKAGE_CONVERSION_TIMEOUT": "0s", "RENDER_CONVERSION_TIMEOUT": "0s",
		"ENCRYPTION_LEASE": "0s", "EXTRACTION_LEASE": "0s", "STAGE_RETRY_LEASE": "0s",
		"PRESIGN_PUT_TTL":             "0s",
		"WORKFLOW_DEFINITION_TIMEOUT": "0s", "TENDER_ACL_CHECK_TIMEOUT": "0s",
	}
	for name, zero := range zeros {
		t.Run(name, func(t *testing.T) {
			env := apiEnv()
			env[name] = zero
			_, err := Load(API, MapSource(env))
			require.ErrorIs(t, err, ErrInvalid)
			assert.Contains(t, err.Error(), "invalid variables: "+name+" (")
		})
	}
}

func TestLoadAcceptsAZeroThatMeansNone(t *testing.T) {
	env := apiEnv()
	env["EXTRACTION_COALESCE_WINDOW"], env["RECONCILER_BATCH_LIMIT"], env["ENGINE_RETRY_JITTER"] = "0s", "0", "0"
	env["OTEL_TRACES_SAMPLER_ARG"] = "0"
	cfg, err := Load(API, MapSource(env))
	require.NoError(t, err)
	assert.Zero(t, cfg.Rules.ExtractionCoalesceWindow)
	assert.Zero(t, cfg.Database.ReconcilerBatch)
	assert.Zero(t, cfg.Rules.EngineRetryJitter)
	assert.Zero(t, cfg.Process.TraceSampleRatio)
}

func TestLoadListsABlankRequiredVariableAsMissing(t *testing.T) {
	for name, blank := range map[string]string{"empty": "", "spaces": "  \t"} {
		t.Run(name, func(t *testing.T) {
			env := apiEnv()
			env["DATABASE_URL_FILE"] = blank
			_, err := Load(API, MapSource(env))
			require.ErrorIs(t, err, ErrInvalid)
			assert.Contains(t, err.Error(), "missing required variables: DATABASE_URL_FILE")
		})
	}
}

func TestReplicaBucketsAreAllSetOrNone(t *testing.T) {
	replica := map[string]string{
		"REPLICA_REGION": "eu-central-1", "REPLICA_DOCUMENT_BUCKET": "docs-replica", "REPLICA_ARTIFACT_BUCKET": "artifacts-replica",
	}
	t.Run("none set leaves the replica unconfigured", func(t *testing.T) {
		cfg, err := Load(Reconciler, MapSource(apiEnv()))
		require.NoError(t, err)
		assert.Empty(t, cfg.Storage.ReplicaRegion)
		assert.Empty(t, cfg.Storage.ReplicaDocumentBucket)
		assert.Empty(t, cfg.Storage.ReplicaArtifactBucket)
	})
	t.Run("all three set are read", func(t *testing.T) {
		env := apiEnv()
		for k, v := range replica {
			env[k] = v
		}
		cfg, err := Load(Reconciler, MapSource(env))
		require.NoError(t, err)
		assert.Equal(t, "eu-central-1", cfg.Storage.ReplicaRegion)
		assert.Equal(t, "docs-replica", cfg.Storage.ReplicaDocumentBucket)
		assert.Equal(t, "artifacts-replica", cfg.Storage.ReplicaArtifactBucket)
	})
	for omitted := range replica {
		t.Run("without "+omitted, func(t *testing.T) {
			env := apiEnv()
			for k, v := range replica {
				if k != omitted {
					env[k] = v
				}
			}
			_, err := Load(Reconciler, MapSource(env))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "REPLICA_REGION, REPLICA_DOCUMENT_BUCKET and REPLICA_ARTIFACT_BUCKET")
		})
	}
}

func selfSignedPEM(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "openbao test ca"},
		NotBefore: time.Unix(0, 0), NotAfter: time.Unix(1<<32, 0), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestOpenBaoCAFile(t *testing.T) {
	t.Run("unset leaves the system roots", func(t *testing.T) {
		cfg, err := Load(API, MapSource(apiEnv()))
		require.NoError(t, err)
		assert.Nil(t, cfg.Storage.OpenBaoRootCAs)
	})
	t.Run("a PEM file becomes the root pool", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "ca.pem")
		require.NoError(t, os.WriteFile(path, selfSignedPEM(t), 0o600))
		env := apiEnv()
		env["OPENBAO_CA_FILE"] = path
		cfg, err := Load(API, MapSource(env))
		require.NoError(t, err)
		require.NotNil(t, cfg.Storage.OpenBaoRootCAs)
	})
	for name, content := range map[string][]byte{"empty": {}, "not PEM": []byte("plain text")} {
		t.Run(name+" file is refused", func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "ca.pem")
			require.NoError(t, os.WriteFile(path, content, 0o600))
			env := apiEnv()
			env["OPENBAO_CA_FILE"] = path
			_, err := Load(API, MapSource(env))
			require.ErrorIs(t, err, ErrInvalid)
			assert.Contains(t, err.Error(), "OPENBAO_CA_FILE")
		})
	}
	t.Run("an unreadable file is refused", func(t *testing.T) {
		env := apiEnv()
		env["OPENBAO_CA_FILE"] = filepath.Join(t.TempDir(), "missing.pem")
		_, err := Load(API, MapSource(env))
		require.ErrorIs(t, err, ErrInvalid)
		assert.Contains(t, err.Error(), "OPENBAO_CA_FILE")
	})
}

func TestLoadUnknownWorkload(t *testing.T) {
	_, err := Load(Workload("cron"), MapSource(apiEnv()))
	require.ErrorIs(t, err, ErrInvalid)
}

func TestProductionSamplingAndOverrides(t *testing.T) {
	env := apiEnv()
	env["APP_ENV"] = "prod"
	env["TENDER_ACL_CHECK_TIMEOUT"] = "400ms"
	env["WORKFLOW_DEFINITION_TIMEOUT"] = "3s"
	env["RATE_LIMIT_RENDER_PER_USER"] = "3"
	env["APP_ENV"] = " prod "
	cfg, err := Load(API, MapSource(env))
	require.NoError(t, err)
	assert.InDelta(t, 0.1, cfg.Process.TraceSampleRatio, 0)
	assert.False(t, cfg.Process.IsDev())
	assert.Equal(t, 400*time.Millisecond, cfg.Peers["TENDER_ACL"].Timeout("CHECK"))
	assert.Equal(t, 3*time.Second, cfg.Peers["WORKFLOW_DEFINITION"].Timeout(""))
	assert.Equal(t, int64(3), cfg.Limits.Render.PerUser)
}

func TestConverterBaseURLIsRequiredByTheReconcilerFromPhase2(t *testing.T) {
	env := apiEnv()
	delete(env, "CONVERTER_BASE_URL")
	_, err := Load(Reconciler, MapSource(env))
	require.ErrorContains(t, err, "CONVERTER_BASE_URL")

	env["CONVERTER_BASE_URL"] = "http://tender-converter:3000"
	cfg, err := Load(Reconciler, MapSource(env))

	require.NoError(t, err)
	assert.Equal(t, "http://tender-converter:3000", cfg.Rules.ConverterBaseURL)
}

func TestRendererBaseURLIsRequiredByTheProgramsThatRender(t *testing.T) {
	for _, w := range []Workload{API, Reconciler} {
		env := apiEnv()
		delete(env, "RENDERER_BASE_URL")
		_, err := Load(w, MapSource(env))
		require.ErrorContains(t, err, "RENDERER_BASE_URL")
	}

	cfg, err := Load(API, MapSource(apiEnv()))

	require.NoError(t, err)
	assert.Equal(t, "http://tender-renderer:3000", cfg.Rules.RendererBaseURL)
	assert.Equal(t, 6*time.Second, cfg.Rules.RenderConversionTimeout)
}

func TestReconcilerWarnsWithoutPushgateway(t *testing.T) {
	env := apiEnv()
	env["APP_ENV"] = "staging"
	cfg, err := Load(Reconciler, MapSource(env))
	require.NoError(t, err)
	assert.Equal(t, int32(10), cfg.Database.MaxConns)
	require.Len(t, cfg.Warnings, 1)
	assert.Contains(t, cfg.Warnings[0], "PROMETHEUS_PUSHGATEWAY_URL")
}

func TestSecretFileReadsCurrentContent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "db")
	require.NoError(t, os.WriteFile(path, []byte("postgres://a\n"), 0o600))
	s := SecretFile(path)
	assert.True(t, s.Set())
	v, err := s.Read()
	require.NoError(t, err)
	assert.Equal(t, "postgres://a", v)

	require.NoError(t, os.WriteFile(path, []byte("postgres://b"), 0o600))
	v, err = s.Read()
	require.NoError(t, err)
	assert.Equal(t, "postgres://b", v, "a rotated secret is read without a restart")

	require.NoError(t, os.WriteFile(path, []byte("  \n"), 0o600))
	_, err = s.Read()
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "postgres")

	_, err = SecretFile(filepath.Join(dir, "absent")).Read()
	require.Error(t, err)

	var unset SecretFile
	assert.False(t, unset.Set())
	_, err = unset.Read()
	require.ErrorIs(t, err, ErrSecretUnset)
}

func TestOSSource(t *testing.T) {
	t.Setenv("TENDER_CONFIG_PROBE", "x")
	v, ok := OSSource()("TENDER_CONFIG_PROBE")
	assert.True(t, ok)
	assert.Equal(t, "x", v)
}

func TestExportRulesFromPhase2RefuseAWeakLinkPageAndAZeroWindow(t *testing.T) {
	read := func(w Workload, phase int, env map[string]string) (string, time.Duration, error) {
		r := &reader{src: MapSource(env)}
		base, window := exportRules(r, w, phase)
		return base, window, r.err()
	}
	good := map[string]string{"TENANT_EXPORT_LINK_BASE_URL": "https://app.example/export", "TENANT_EXPORT_WINDOW": "720h"}

	base, window, err := read(API, 2, good)
	require.NoError(t, err)
	assert.Equal(t, "https://app.example/export", base)
	assert.Equal(t, 720*time.Hour, window)

	for name, url := range map[string]string{"absent": "", "http": "http://app.example/export", "relative": "/export", "no host": "https://", "not a URL": "https://%zz"} {
		env := map[string]string{"TENANT_EXPORT_LINK_BASE_URL": url}
		_, _, err := read(API, 2, env)
		require.ErrorContains(t, err, "TENANT_EXPORT_LINK_BASE_URL", name)
		_, _, err = read(API, 1, env)
		require.NoError(t, err, "%s: a phase 1 deployment has no export", name)
		_, _, err = read(Worker, 2, env)
		require.NoError(t, err, "%s: the worker reads no link page", name)
		_, _, err = read(Reconciler, 2, env)
		require.NoError(t, err, "%s: the departure job reads no link page", name)
	}

	zero := map[string]string{"TENANT_EXPORT_LINK_BASE_URL": "https://app.example/export", "TENANT_EXPORT_WINDOW": "0s"}
	for _, w := range []Workload{API, Reconciler} {
		_, _, err = read(w, 2, zero)
		require.ErrorContains(t, err, "TENANT_EXPORT_WINDOW", string(w))
	}
	_, _, err = read(Worker, 2, zero)
	require.NoError(t, err, "the worker reads no window")
	_, _, err = read(API, 1, zero)
	require.NoError(t, err)

	_, window, err = read(Reconciler, 2, map[string]string{})
	require.NoError(t, err, "the departure job needs no link page")
	assert.Equal(t, 30*24*time.Hour, window, "the default window")
}

func TestLoadAcceptsTheValuesAtTheLimits(t *testing.T) {
	restoreHeld := func(t *testing.T, cfg *Config) { assert.True(t, cfg.Process.RestoreHold) }
	accepted := map[string]struct {
		set   map[string]string
		check func(t *testing.T, cfg *Config)
	}{
		"nothing set": {nil, func(t *testing.T, cfg *Config) {
			assert.Equal(t, "info", cfg.Process.LogLevel)
			assert.Equal(t, int64(2000), cfg.Rules.PackageMaxFiles)
			assert.Equal(t, int64(4294967296), cfg.Rules.PackageMaxBytes)
			assert.Equal(t, int64(524288000), cfg.Rules.PackageConversionMaxBytes)
			assert.Equal(t, 120*time.Second, cfg.Rules.PackageConversionTimeout)
			assert.Equal(t, RateLimits{
				Generation: Limit{10, 120}, Extraction: Limit{6, 60}, UploadURL: Limit{60, 600}, Render: Limit{10, 60}, ExportDownloadPerExport: 10,
			}, cfg.Limits)
			assert.Equal(t, 10*time.Second, cfg.Peers["DOMAIN_PROFILE"].Timeout("DELETE"), "a peer the departure job deletes at")
			assert.Equal(t, 10*time.Second, cfg.Peers["COMPANY_RECORDS"].Timeout("DELETE"))
			assert.Equal(t, 10*time.Second, cfg.Peers["TENDER_REPORTING"].Timeout(""))
			assert.Zero(t, cfg.Peers["TENDER_ACL"].Timeout("UNDECLARED"), "a peer of several classes has no fallback")
		}},
		"debug in dev": {map[string]string{"LOG_LEVEL": "debug"}, func(t *testing.T, cfg *Config) {
			assert.Equal(t, "debug", cfg.Process.LogLevel)
		}},
		"a sampling ratio of one": {map[string]string{"APP_ENV": "prod", "OTEL_TRACES_SAMPLER_ARG": "1"}, func(t *testing.T, cfg *Config) {
			assert.Equal(t, 1.0, cfg.Process.TraceSampleRatio)
		}},
		"the lowest and highest ports": {map[string]string{"HTTP_PORT": "1", "METRICS_PORT": "65535"}, func(t *testing.T, cfg *Config) {
			assert.Equal(t, 1, cfg.Process.HTTPPort)
			assert.Equal(t, 65535, cfg.Process.MetricsPort)
		}},
		"a grace equal to the sealing deadline": {map[string]string{"SHUTDOWN_GRACE": "10s"}, func(t *testing.T, cfg *Config) {
			assert.Equal(t, 10*time.Second, cfg.Process.ShutdownGrace)
		}},
		"1 as a boolean":    {map[string]string{"RESTORE_HOLD": "1"}, restoreHeld},
		"t as a boolean":    {map[string]string{"RESTORE_HOLD": "t"}, restoreHeld},
		"TRUE as a boolean": {map[string]string{"RESTORE_HOLD": "TRUE"}, restoreHeld},
	}
	for name, tc := range accepted {
		t.Run(name, func(t *testing.T) {
			env := apiEnv()
			for k, v := range tc.set {
				env[k] = v
			}
			cfg, err := Load(API, MapSource(env))
			require.NoError(t, err)
			tc.check(t, cfg)
		})
	}
}

func TestLoadAsksEachWorkloadOnlyForWhatItUses(t *testing.T) {
	load := func(w Workload, env map[string]string, without ...string) (*Config, error) {
		for _, name := range without {
			delete(env, name)
		}
		return Load(w, MapSource(env))
	}

	cfg, err := load(API, apiEnv(), "CONVERTER_BASE_URL")
	require.NoError(t, err, "only the reconciler calls the converter")
	assert.Empty(t, cfg.Events.Queues, "the API reads no queue")
	_, err = load(Worker, workerEnv(), "CONVERTER_BASE_URL", "RENDERER_BASE_URL")
	require.NoError(t, err, "the worker neither converts nor renders")
	_, err = load(Worker, workerEnv(), "COMPANY_RECORDS_BASE_URL")
	require.ErrorContains(t, err, "COMPANY_RECORDS_BASE_URL")

	env := apiEnv()
	for name := range peerTimeouts {
		delete(env, name+"_BASE_URL")
	}
	cfg, err = load(Reconciler, env)
	require.NoError(t, err, "the reconciler requires no peer address")
	assert.Equal(t, int32(10), cfg.Database.MaxConns)

	env = apiEnv()
	env["DB_MAX_CONNS"] = "33"
	cfg, err = load(Reconciler, env)
	require.NoError(t, err)
	assert.Equal(t, int32(33), cfg.Database.MaxConns, "a stated pool size wins over the reconciler's default")

	storage := []string{"AWS_REGION", "DOCUMENT_BUCKET", "ARTIFACT_BUCKET", "OBJECT_STORE_SIGNATURE_HOST", "OPENBAO_ADDR",
		"TRANSIT_MOUNT", "TRANSIT_ERASURE_KEY_TEMPLATE", "TRANSIT_DOCUMENT_KEY_TEMPLATE"}
	for w, env := range map[Workload]map[string]string{API: apiEnv(), Worker: workerEnv(), Reconciler: apiEnv()} {
		_, err := load(w, env, storage...)
		require.Error(t, err, w)
		for _, name := range storage {
			assert.Contains(t, err.Error(), name, w)
		}
	}
	_, err = Load(Migrate, MapSource(map[string]string{"APP_ENV": "dev", "MIGRATION_DATABASE_URL_FILE": "/m"}))
	require.NoError(t, err, "the migrate program uses no storage")

	for _, name := range []string{"REPLICA_REGION", "REPLICA_DOCUMENT_BUCKET", "REPLICA_ARTIFACT_BUCKET"} {
		env := apiEnv()
		env[name] = "one"
		_, err := load(Reconciler, env)
		require.ErrorContains(t, err, "all three or none", name)
	}

	for w, env := range map[Workload]map[string]string{Reconciler: apiEnv(), Worker: workerEnv()} {
		cfg, err := load(w, env)
		require.NoError(t, err)
		assert.Empty(t, cfg.Warnings, "%s in dev warns of no missing Pushgateway", w)
	}
	env = workerEnv()
	env["APP_ENV"] = "prod"
	cfg, err = load(Worker, env)
	require.NoError(t, err)
	assert.Empty(t, cfg.Warnings, "only the reconciler pushes run metrics")
}
