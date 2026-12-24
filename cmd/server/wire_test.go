//go:build integration

package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/storage"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/db/migrations"
	httpadapter "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/metrics"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
)

const wireRolePassword = "test-only"

// engineStub is the workflow engine's task API with one open task. It records the completions it receives.
type engineStub struct {
	mu        sync.Mutex
	task      uuid.UUID
	instance  uuid.UUID
	node      string
	holder    uuid.UUID
	completed []uuid.UUID
	done      bool
}

func (e *engineStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	task := func() map[string]any {
		t := map[string]any{
			"id": e.task, "workflow_instance_id": e.instance, "node_key": e.node, "status": "READY", "record_version": 2,
			"assignments": []map[string]any{{"user_id": e.holder, "is_active": true}},
		}
		if e.done {
			t["status"] = "COMPLETED"
			t["assignments"] = []map[string]any{{"user_id": e.holder, "is_active": true, "completed_at": time.Unix(1_800_000_000, 0).UTC()}}
		}
		return t
	}
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/internal/instances/"+e.instance.String():
		open := []map[string]any{}
		if !e.done {
			open = append(open, task())
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": e.instance, "status": "RUNNING", "record_version": 1, "tasks": open})
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/internal/tasks/"+e.task.String() && r.Header.Get("x-user-id") == "iam-system":
		_ = json.NewEncoder(w).Encode(task())
	case r.Method == http.MethodGet && (r.URL.Path == "/api/v1/tasks" || r.URL.Path == "/api/v1/tasks/"+e.task.String()) && r.Header.Get("x-tenant-roles") == "":
		w.WriteHeader(http.StatusForbidden)
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/tasks":
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []map[string]any{task()}})
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/tasks/"+e.task.String():
		_ = json.NewEncoder(w).Encode(task())
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/internal/tasks/"+e.task.String()+"/complete":
		var body map[string]any
		if json.NewDecoder(r.Body).Decode(&body) != nil || body["completed_by_user_id"] != e.holder.String() || body["tenant_id"] == nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		e.completed = append(e.completed, e.task)
		e.done = true
		w.WriteHeader(http.StatusAccepted)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (e *engineStub) completions() []uuid.UUID {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]uuid.UUID(nil), e.completed...)
}

// memoryCache is a cache that holds nothing, which every reader of the cache treats as a miss.
type memoryCache struct{}

func (memoryCache) Get(context.Context, string) ([]byte, bool)                        { return nil, false }
func (memoryCache) Set(context.Context, string, []byte, time.Duration)                {}
func (memoryCache) Delete(context.Context, ...string)                                 {}
func (memoryCache) GetMany(context.Context, []string) map[string][]byte               { return nil }
func (memoryCache) HashGet(context.Context, string, []string) map[string][]byte       { return nil }
func (memoryCache) HashSet(context.Context, string, map[string][]byte, time.Duration) {}
func (memoryCache) Lock(context.Context, string, time.Duration) bool                  { return true }

func startPostgres(t *testing.T) (adminDSN, appDSN string) {
	t.Helper()
	ctx := context.Background()
	c, err := tcpostgres.Run(ctx, "postgres:19.0-alpine@sha256:cac45fb483caee3668946088a1c0532db89d5285c28dbfeac889b4068296e06f",
		tcpostgres.WithDatabase("tender"), tcpostgres.WithUsername("postgres"), tcpostgres.WithPassword("postgres"),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(3*time.Minute)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(c) })
	adminDSN, err = c.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	require.NoError(t, postgres.Migrate(ctx, adminDSN, migrations.FS, nopLog{}))
	require.NoError(t, adminTx(t, adminDSN, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, fmt.Sprintf("ALTER ROLE %s PASSWORD '%s'", postgres.RoleApp, wireRolePassword))
		return err
	}))
	u, err := url.Parse(adminDSN)
	require.NoError(t, err)
	return adminDSN, fmt.Sprintf("postgres://%s:%s@%s/tender?sslmode=disable", postgres.RoleApp, wireRolePassword, u.Host)
}

// adminTx runs fn in a transaction as the superuser, which no row-level security policy limits.
func adminTx(t *testing.T, adminDSN string, fn func(context.Context, pgx.Tx) error) error {
	t.Helper()
	pool, err := pgcommon.NewPool(context.Background(), pgcommon.Config{DSN: adminDSN, PoolName: "admin", MaxConns: 1})
	require.NoError(t, err)
	defer pool.Close()
	return pgcommon.RunInTx(context.Background(), pool, pgx.TxOptions{}, fn)
}

func wireConfig(t *testing.T, appDSN, engineURL string) (*config.Config, config.Source) {
	t.Helper()
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		return path
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	root := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test timestamp root"}, IsCA: true, BasicConstraintsValid: true,
		NotBefore: time.Unix(0, 0), NotAfter: time.Unix(1<<33, 0), KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, root, root, &key.PublicKey, key)
	require.NoError(t, err)

	refused := "http://127.0.0.1:1"
	rootFile := write("root.pem", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})))
	env := map[string]string{
		// platform-encryption outside a local environment takes only an HTTPS key store with a CA file (§16.16).
		"OPENBAO_CA_FILE": rootFile,
		"APP_ENV":         "dev", "OTEL_EXPORTER_OTLP_ENDPOINT": "x", "DATABASE_URL_FILE": write("db", appDSN),
		"VALKEY_ADDR": "x", "VALKEY_PASSWORD_FILE": write("valkey", "x"), "AWS_REGION": "us-east-1", "DOCUMENT_BUCKET": "documents",
		"ARTIFACT_BUCKET": "artifacts", "OBJECT_STORE_SIGNATURE_HOST": "signatures.invalid",
		"OPENBAO_ADDR": "https://127.0.0.1:1", "TRANSIT_MOUNT": "transit", "TRANSIT_ERASURE_KEY_TEMPLATE": "erasure-{tenant_id}",
		"TRANSIT_DOCUMENT_KEY_TEMPLATE": "document-{tenant_id}",
		"TRANSIT_SEALING_KEY_TEMPLATE":  "sealing-{tenant_id}", "TRANSIT_SEALING_CHAIN_PATH_TEMPLATE": "chain/{tenant_id}", "TSA_URL": refused,
		"TSA_POLICY_OID": "1.2.3.4", "AUGMENTER_URL": refused, "SEALING_ALLOW_NO_SIGNING_BUNDLE": "true",
		"TSA_TRUST_BUNDLE_ROOTS_FILE": rootFile,
		"CALLER_GATEWAY":              "gateway", "CALLER_DELEGATION": "delegation", "CALLER_NOTIFICATION_ROUTER": "notification-router", "CALLER_NOTIFICATION_DISPATCHER": "notification-dispatcher", "CALLER_OPERATOR": "operator",
		"CALLER_COMPANY_RECORDS": "company-records", "CALLER_TENDER_REPORTING": "tender-reporting", "CALLER_MAIL_INTAKE": "email-intake",
		"TENANT_EXPORT_LINK_BASE_URL": "https://app.example.test/tenant-export", "RENDERER_BASE_URL": refused,
		"WORKFLOW_EXECUTION_BASE_URL": engineURL, "WORKFLOW_EXECUTION_READ_TIMEOUT": "30s", "WORKFLOW_EXECUTION_WRITE_TIMEOUT": "30s",
	}
	for _, peer := range []string{"WORKFLOW_DEFINITION", "TENDER_ACL", "CATALOG", "ORG_MEMBERSHIP", "USER_PROFILE", "TOKEN_SERVICE", "ENTITLEMENTS",
		"LLM_GENERATION", "INGESTION", "DOMAIN_PROFILE", "AUDIT_LOG", "COMPANY_RECORDS", "TENDER_REPORTING"} {
		env[peer+"_BASE_URL"] = refused
	}
	cfg, err := config.Load(config.API, config.MapSource(env))
	require.NoError(t, err)
	return cfg, config.MapSource(env)
}

// decisionStepFailure leaves a sealed decision whose step completion failed for good, with the engine's task still open.
func decisionStepFailure(t *testing.T, adminDSN string, tenant, decider uuid.UUID, engine *engineStub) (tender, decision, failure uuid.UUID) {
	t.Helper()
	tender, decision, failure, stage := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO tender (id, tenant_id, title, received_at) VALUES ($1, $2, 'Bridge works', now())`, []any{tender, tenant}},
		{`INSERT INTO stage (id, tenant_id, tender_id, stage_type, workflow_id, workflow_version_id, started_by_subject_id, workflow_instance_id, engine_applied)
			VALUES ($1, $2, $3, 'bid_no_bid', $4, $5, $6, $7, 'running')`, []any{stage, tenant, tender, uuid.New(), uuid.New(), decider, engine.instance}},
		{`INSERT INTO decision_record (id, tenant_id, tender_id, kind, outcome, state, stage_id, step_key, accountable_subject_id, taken_at, auth_time,
			inputs, rationale_hash, canonical_hash, seal, seal_key_version, sealed_at, protected)
			VALUES ($1, $2, $3, 'bid', 'bid', 'sealed', $4, $5, $6, now(), now(), '{}', 'r', 'c', '\x00', 1, now(), 'p')`,
			[]any{decision, tenant, tender, stage, engine.node, decider}},
		{`INSERT INTO terminal_failure (id, tenant_id, tender_id, operation, subject_id, inputs, attempts, error_code, last_attempt_at)
			VALUES ($1, $2, $3, 'decision_step_completion', $4, '{}', 1, 'INVALID_TASK_STATE', now())`, []any{failure, tenant, tender, decision}},
	} {
		require.NoError(t, adminTx(t, adminDSN, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, q.sql, q.args...)
			return err
		}))
	}
	return tender, decision, failure
}

// TestRoutesWireTheDecisionStepReplay builds the server's real wiring over PostgreSQL and replays a decision step
// failure through its router: the replay reaches the decisions service, which completes the step at the engine (§7.4.9 step 10).
func TestRoutesWireTheDecisionStepReplay(t *testing.T) {
	adminDSN, appDSN := startPostgres(t)
	decider, tenant := uuid.New(), uuid.New()
	engine := &engineStub{task: uuid.New(), instance: uuid.New(), node: "BidDecision", holder: decider}
	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)
	cfg, src := wireConfig(t, appDSN, srv.URL)

	ctx := context.Background()
	pool, err := postgres.Open(ctx, postgres.PoolSpec{
		Name: "app", URLFile: cfg.Database.URLFile, MaxConns: 4, Role: postgres.RoleApp, TenantScoped: true,
	}, cfg.Database, nopLog{})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	ginCfg := gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"}
	_ = gincommon.ObservabilityMiddlewares(ginCfg) // the platform library must be initialised before the service's metrics
	m, err := metrics.New(prometheus.NewRegistry(), metrics.LabelWorkload)
	require.NoError(t, err)
	sealing, err := storage.Sealing(src, nopLog{})
	require.NoError(t, err)
	crypto, err := storage.Encryption(cfg, m, pglc.NewStore(pool))
	require.NoError(t, err)
	table, err := routes(ctx, cfg, pool, memoryCache{}, m, nopLog{}, sealing, crypto)
	require.NoError(t, err)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	router, err := httpadapter.NewRouter(httpadapter.Config{
		Gin:    ginCfg,
		AppEnv: "test", DeployedPhase: config.DeployedPhase, RequestDeadline: time.Minute, FreshAuthMaxAge: time.Hour,
		Now: func() time.Time { return now }, DB: httpadapter.PingFunc(func(context.Context) error { return nil }), Routes: table,
	})
	require.NoError(t, err)

	tender, decision, failure := decisionStepFailure(t, adminDSN, tenant, decider, engine)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/terminal-failures/"+failure.String()+"/replay", bytes.NewReader([]byte("{}")))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", uuid.NewString())
	req.Header.Set("x-tenant-id", tenant.String())
	req.Header.Set("x-user-id", uuid.NewString())
	req.Header.Set("x-tenant-roles", identity.RoleTenderAdmin)
	req.Header.Set("x-auth-time", now.Format(time.RFC3339))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	assert.Equal(t, []uuid.UUID{engine.task}, engine.completions(), "the replay completes the step at the engine once")
	var completed bool
	var resolution string
	require.NoError(t, adminTx(t, adminDSN, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT step_completed_at IS NOT NULL FROM decision_record WHERE id = $1`, decision).Scan(&completed); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT resolution::text FROM terminal_failure WHERE id = $1 AND tender_id = $2`, failure, tender).Scan(&resolution)
	}))
	assert.True(t, completed, "the decision records the confirmed completion")
	assert.Equal(t, "replayed", resolution)
}
